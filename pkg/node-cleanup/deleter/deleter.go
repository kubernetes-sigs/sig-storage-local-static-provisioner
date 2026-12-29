/*
Copyright 2023 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package deleter

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/component-helpers/storage/volume"
	"k8s.io/klog/v2"

	"sigs.k8s.io/sig-storage-local-static-provisioner/pkg/common"
	cleanupmetrics "sigs.k8s.io/sig-storage-local-static-provisioner/pkg/metrics/node-cleanup"
)

// Deleter handles cleanup of local PVs with an affinity to a deleted Node.
// Only PVs with a StorageClass listed in the storageClassNames will be considered for cleanup.
// Besides local PVs, CSI PVs of a driver listed in csiDrivers are considered.
// For drivers in removeProvisionerFinalizer, it also removes the provisioner
// deletion protection finalizer from PVs it already deleted,
// so they do not stay Terminating.
type Deleter struct {
	client                     kubernetes.Interface
	pvLister                   corelisters.PersistentVolumeLister
	nodeLister                 corelisters.NodeLister
	eventRecorder              record.EventRecorder
	storageClassNames          []string
	removeProvisionerFinalizer []string
	finalizerRemovalDelay      time.Duration
	csiDrivers                 common.CSIDrivers
}

type patchOperation struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value string `json:"value,omitempty"`
}

// NewDeleter creates a Deleter object to handle the deletion of local PVs
// that have an affinity to a deleted Node and have a StorageClass listed in storageClassNames.
// CSI PVs are only handled if their driver is listed in csiDrivers.
// PVs of drivers in removeProvisionerFinalizer also lose the provisioner deletion protection
// finalizer once they have been deleted for longer than finalizerRemovalDelay.
func NewDeleter(
	client kubernetes.Interface,
	pvLister corelisters.PersistentVolumeLister,
	nodeLister corelisters.NodeLister,
	eventRecorder record.EventRecorder,
	storageClassNames []string,
	removeProvisionerFinalizer []string,
	finalizerRemovalDelay time.Duration,
	csiDrivers common.CSIDrivers,
) *Deleter {
	return &Deleter{
		client:                     client,
		pvLister:                   pvLister,
		nodeLister:                 nodeLister,
		eventRecorder:              eventRecorder,
		storageClassNames:          storageClassNames,
		removeProvisionerFinalizer: removeProvisionerFinalizer,
		finalizerRemovalDelay:      finalizerRemovalDelay,
		csiDrivers:                 csiDrivers,
	}
}

// Run will delete stale PVs on a given interval until the given context is done.
func (d *Deleter) Run(ctx context.Context, discoveryInterval time.Duration) {
	for {
		select {
		case <-ctx.Done():
			klog.Info("Deleter stopped")
			return
		default:
			d.DeletePVs(ctx)
			time.Sleep(discoveryInterval)
		}
	}
}

// DeletePVs will scan through PVs and delete those that are local PVs
// (or CSI PVs of a driver listed in csiDrivers) with a StorageClass listed
// in storageClassNames and have an affinity to a deleted Node.
// Any already deleted PVs will be skipped.
func (d *Deleter) DeletePVs(ctx context.Context) {
	pvs, err := d.pvLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("error listing pvs: %s", err.Error())
		return
	}

	for _, pv := range pvs {
		if !common.IsPVEligibleForNodeCleanup(pv, d.storageClassNames, d.csiDrivers) {
			// Either isn't a local PV or doesn't have matching storage class.
			continue
		}

		if !d.referencesNonExistentNode(pv) {
			// PV's node is up so PV is not stale
			continue
		}

		deletionTimestamp := pv.DeletionTimestamp
		phase := pv.Status.Phase
		reclaimPolicy := pv.Spec.PersistentVolumeReclaimPolicy
		// Skip any PVs that have already been marked for deletion.
		alreadyDeleted := deletionTimestamp != nil
		// PV is a stale object since it references a deleted Node.
		// Therefore it can safely be deleted in the two following cases.
		isReleasedWithDeleteReclaim := phase == v1.VolumeReleased && reclaimPolicy == v1.PersistentVolumeReclaimDelete
		isAvailable := phase == v1.VolumeAvailable
		if alreadyDeleted {
			isEligibleForFinalizerRemoval := common.IsPVEligibleForFinalizerRemoval(pv, d.removeProvisionerFinalizer, d.csiDrivers)
			containsFinalizer := slices.Contains(pv.Finalizers, volume.PVDeletionProtectionFinalizer)
			isTimeToRemoveFinalizer := time.Since(deletionTimestamp.Time) > d.finalizerRemovalDelay
			if isReleasedWithDeleteReclaim && isEligibleForFinalizerRemoval && containsFinalizer && isTimeToRemoveFinalizer {
				err := d.removePVFinalizer(ctx, pv, volume.PVDeletionProtectionFinalizer)
				switch {
				case errors.IsNotFound(err):
					klog.Warningf("PV %q no longer exists", pv.Name)
				case err != nil:
					klog.Errorf("Failed to remove deletion protection finalizer, pv: %s due to: %v", pv.Name, err)
					cleanupmetrics.PersistentVolumeFinalizerRemoveFailedTotal.Inc()
				default:
					klog.Infof("Removed deletion protection finalizer, pv: %s", pv.Name)
					d.eventRecorder.Eventf(pv, v1.EventTypeWarning, "ProvisionerFinalizerRemoved",
						"Removed finalizer %s because Node is gone, driver %s did not delete the volume",
						volume.PVDeletionProtectionFinalizer, pv.Spec.CSI.Driver)
					cleanupmetrics.PersistentVolumeFinalizerRemoveTotal.Inc()
				}
			} else {
				klog.V(4).Infof(
					"Skipping deletion of PV that has already been deleted, pv: %s (deleted on: %s)",
					pv.Name,
					deletionTimestamp.Format(time.RFC3339))
			}
			continue
		} else if isReleasedWithDeleteReclaim || isAvailable {
			klog.Infof("Attempting to delete PV that has NodeAffinity to deleted Node, pv: %s", pv.Name)
			if err = d.deletePV(ctx, pv.Name); err != nil {
				cleanupmetrics.PersistentVolumeDeleteFailedTotal.WithLabelValues(string(phase)).Inc()
				klog.Errorf("Error deleting PV %q: %v", pv.Name, err)
				continue
			}
			// TODO: Cache successful deletion to avoid multiple delete calls
			// when there is a short sync period
			cleanupmetrics.PersistentVolumeDeleteTotal.WithLabelValues(string(phase)).Inc()
		}
	}
}

// referencesNonExistentNode returns true if the PV depends on a deleted Node.
// For local PVs and CSI PVs configured with an affinity reference, the PV's
// NodeAffinity must have the form:
//
//	nodeAffinity:
//	  required:
//	    nodeSelectorTerms:
//	    - matchExpressions:
//	      - key: kubernetes.io/hostname
//	        operator: In
//	        values:
//	        - <node1>
func (d *Deleter) referencesNonExistentNode(localPV *v1.PersistentVolume) bool {
	nodes := common.ResolvePVNodes(localPV, d.csiDrivers)
	if len(nodes.Names) == 0 {
		return false
	}

	return !common.AnyPVNodeExists(d.nodeLister, nodes)
}

func (d *Deleter) removePVFinalizer(ctx context.Context, pv *v1.PersistentVolume, finalizer string) error {
	idx := slices.Index(pv.Finalizers, finalizer)
	if idx == -1 {
		return nil
	}

	options := metav1.PatchOptions{}
	finalizerPath := fmt.Sprintf("/metadata/finalizers/%d", idx)
	operations := []patchOperation{
		{
			Op:    "test",
			Path:  finalizerPath,
			Value: finalizer,
		},
		{
			Op:    "test",
			Path:  "/metadata/resourceVersion",
			Value: pv.ResourceVersion,
		},
		{
			Op:   "remove",
			Path: finalizerPath,
		},
	}

	payload, err := json.Marshal(operations)
	if err != nil {
		return err
	}

	_, err = d.client.CoreV1().PersistentVolumes().Patch(ctx, pv.Name, types.JSONPatchType, payload, options)
	return err
}

func (d *Deleter) deletePV(ctx context.Context, pvName string) error {
	err := d.client.CoreV1().PersistentVolumes().Delete(ctx, pvName, metav1.DeleteOptions{})
	if err != nil && errors.IsNotFound(err) {
		klog.Warningf("PV %q no longer exists", pvName)
		return nil
	}
	return err
}
