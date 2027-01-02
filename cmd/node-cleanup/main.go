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

package main

import (
	"context"
	"log"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	flag "github.com/spf13/pflag"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/record"
	"k8s.io/component-base/metrics/legacyregistry"
	_ "k8s.io/component-base/metrics/prometheus/clientgo" // for client metric registration

	"k8s.io/klog/v2"
	"sigs.k8s.io/sig-storage-local-static-provisioner/pkg/common"
	metrics "sigs.k8s.io/sig-storage-local-static-provisioner/pkg/metrics/node-cleanup"
	nodeCleanupController "sigs.k8s.io/sig-storage-local-static-provisioner/pkg/node-cleanup/controller"
	nodeCleanupDeleter "sigs.k8s.io/sig-storage-local-static-provisioner/pkg/node-cleanup/deleter"
)

// Command line flags
var (
	kubeconfig                 = flag.String("kubeconfig", "", "Absolute path to the kubeconfig file. Either this or kube-api-endpoint needs to be set if the provisioner is being run out of cluster.")
	kubeAPIEndpoint            = flag.String("kube-api-endpoint", "", "Master URL to build a client config from. Either this or kubeconfig needs to be set if the provisioner is being run out of cluster.")
	resync                     = flag.Duration("resync", 10*time.Minute, "Duration, in minutes, of the resync interval of the controller.")
	storageClassNames          = flag.StringSlice("storageclass-names", []string{}, "Comma separated list of names of StorageClasses to opt-in PVs and PVCs for cleanup.")
	csiDriverFlags             = flag.StringSlice("csi-drivers", []string{}, "Comma separated list of CSI drivers whose PVs are also eligible for cleanup, in addition to local PVs. Format: <driver>[=<ref>[|<ref>...]] where <ref> is affinity[:<topologyKey>], annotation:<key> or attribute:<key>; the first reference that yields a node wins. Without references, localdisk.csi.acstor.io uses its built-in ones and any other driver uses kubernetes.io/hostname node affinity. Only PVs that also belong to one of --storageclass-names are cleaned up. CSI PVs of drivers not listed here are never touched.")
	removeProvisionerFinalizer = flag.StringSlice("remove-provisioner-finalizer", []string{}, "Comma separated list of CSI drivers whose PVs get the provisioner deletion protection finalizer (external-provisioner.volume.kubernetes.io/finalizer) removed, so they do not stay Terminating after their Node is deleted. A PV qualifies once it is Released with a Delete reclaim policy, has been deleted for longer than --pvc-deletion-delay, and its Node is still gone. The CSI driver never gets a DeleteVolume call for such a PV, so only list drivers whose volumes are lost with their Node. Each driver must also be listed in --csi-drivers.")
	workerThreads              = flag.Uint("worker-threads", 10, "Number of controller worker threads.")
	pvcDeletionDelay           = flag.Duration("pvc-deletion-delay", 60*time.Second, "Duration, in seconds, to wait after Node deletion for PVC cleanup. Deleted PVs also wait this long before --remove-provisioner-finalizer removes their finalizer.")
	stalePVDiscoveryInterval   = flag.Duration("stale-pv-discovery-interval", 10*time.Second, "Duration, in seconds, the PV Deleter should wait between tries to clean up stale PVs.")
	listenAddress              = flag.String("listen-address", ":8080", "The TCP network address where the prometheus metrics endpoint will listen (example: `:8080`).")
	metricsPath                = flag.String("metrics-path", "/metrics", "The HTTP path where prometheus metrics will be exposed.")
)

func main() {
	klog.InitFlags(nil)
	flag.Parse()

	ctx := context.Background()

	csiDrivers, err := common.ParseCSIDrivers(*csiDriverFlags)
	if err != nil {
		klog.Error(err, "Error parsing --csi-drivers")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	}

	for _, driver := range *removeProvisionerFinalizer {
		if _, ok := csiDrivers[driver]; !ok {
			klog.Errorf("%s can not be used in --remove-provisioner-finalizer, not declared in --csi-drivers", driver)
			klog.FlushAndExit(klog.ExitFlushTimeout, 1)
		}
	}

	config, err := buildConfig(*kubeconfig, *kubeAPIEndpoint)
	if err != nil {
		klog.Error(err, "Error building kubeconfig")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	}

	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		klog.Error(err, "Error building kubernetes clientset")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	}

	eventSink := typedcorev1.EventSinkImpl{Interface: clientset.CoreV1().Events(corev1.NamespaceAll)}
	eventBroadcaster := record.NewBroadcaster()
	eventBroadcaster.StartRecordingToSink(&eventSink)
	defer eventBroadcaster.Shutdown()
	eventSource := corev1.EventSource{Component: "cleanup-controller"}
	eventRecorder := eventBroadcaster.NewRecorder(scheme.Scheme, eventSource)

	factory := informers.NewSharedInformerFactory(clientset, *resync)
	pvInformer := factory.Core().V1().PersistentVolumes()
	pvcInformer := factory.Core().V1().PersistentVolumeClaims()
	nodeInformer := factory.Core().V1().Nodes()

	controller := nodeCleanupController.NewCleanupController(
		clientset,
		pvInformer,
		pvcInformer,
		nodeInformer,
		eventRecorder,
		*storageClassNames,
		csiDrivers,
		*pvcDeletionDelay,
		*stalePVDiscoveryInterval)
	deleter := nodeCleanupDeleter.NewDeleter(
		clientset,
		pvInformer.Lister(),
		nodeInformer.Lister(),
		eventRecorder,
		*storageClassNames,
		*removeProvisionerFinalizer,
		*pvcDeletionDelay,
		csiDrivers)

	factory.Start(ctx.Done())

	// Prepare http endpoint for metrics
	if *listenAddress != "" {
		reg := prometheus.NewRegistry()
		reg.MustRegister([]prometheus.Collector{
			metrics.PersistentVolumeDeleteTotal,
			metrics.PersistentVolumeDeleteFailedTotal,
			metrics.PersistentVolumeFinalizerRemoveTotal,
			metrics.PersistentVolumeFinalizerRemoveFailedTotal,
			metrics.PersistentVolumeClaimDeleteTotal,
			metrics.PersistentVolumeClaimDeleteFailedTotal,
		}...)
		gatherers := prometheus.Gatherers{
			reg,
			legacyregistry.DefaultGatherer,
		}

		http.Handle(*metricsPath, promhttp.HandlerFor(gatherers, promhttp.HandlerOpts{}))

		go func() {
			klog.Infof("Starting metrics server at %s\n", *listenAddress)
			log.Fatal(http.ListenAndServe(*listenAddress, nil))
		}()
	}

	// Wait for the caches to be synced, otherwise Deleter could treat live nodes as deleted
	for informer, synced := range factory.WaitForCacheSync(ctx.Done()) {
		if !synced {
			klog.Errorf("Failed to sync informer cache: %v", informer)
			klog.FlushAndExit(klog.ExitFlushTimeout, 1)
		}
	}

	// Start Deleter
	go deleter.Run(ctx, *stalePVDiscoveryInterval)

	// Start controller
	if err = controller.Run(ctx, int(*workerThreads)); err != nil {
		klog.Error(err, "Error running controller")
		klog.FlushAndExit(klog.ExitFlushTimeout, 1)
	}
}

func buildConfig(kubeconfig string, kubeAPIEndpoint string) (*rest.Config, error) {
	// If kubeconfig was passed in then try to build from that
	// since we may be out-of-cluster.
	if kubeconfig != "" {
		return clientcmd.BuildConfigFromFlags(kubeAPIEndpoint, kubeconfig)
	}
	// Otherwise we are in-cluster.
	return rest.InClusterConfig()
}
