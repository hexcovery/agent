package k8s

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	appsv1listers "k8s.io/client-go/listers/apps/v1"
	autoscalingv2listers "k8s.io/client-go/listers/autoscaling/v2"
	batchv1listers "k8s.io/client-go/listers/batch/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

// defaultSyncWarnEvery is how often a cache that has not synced yet is reported.
const defaultSyncWarnEvery = 30 * time.Second

// Informers is the cluster agent's local copy of the cluster's objects, kept by
// one LIST+WATCH per resource, which the object collectors read at every
// interval.
type Informers struct {
	factory informers.SharedInformerFactory

	// syncWarnEvery is shortened by tests.
	syncWarnEvery time.Duration

	Pods         corev1listers.PodLister
	Nodes        corev1listers.NodeLister
	Namespaces   corev1listers.NamespaceLister
	PVCs         corev1listers.PersistentVolumeClaimLister
	Deployments  appsv1listers.DeploymentLister
	StatefulSets appsv1listers.StatefulSetLister
	DaemonSets   appsv1listers.DaemonSetLister
	ReplicaSets  appsv1listers.ReplicaSetLister
	Jobs         batchv1listers.JobLister
	CronJobs     batchv1listers.CronJobLister
	HPAs         autoscalingv2listers.HorizontalPodAutoscalerLister
}

// NewInformers builds the factory + Listers. When namespace is set the factory is
// scoped to it (matching the single-namespace agent mode); empty = all namespaces.
func NewInformers(clientset kubernetes.Interface, namespace string) *Informers {
	var opts []informers.SharedInformerOption
	if namespace != "" {
		opts = append(opts, informers.WithNamespace(namespace))
	}
	f := informers.NewSharedInformerFactoryWithOptions(clientset, 0, opts...)
	return &Informers{
		factory:       f,
		syncWarnEvery: defaultSyncWarnEvery,
		Pods:          f.Core().V1().Pods().Lister(),
		Nodes:         f.Core().V1().Nodes().Lister(),
		Namespaces:    f.Core().V1().Namespaces().Lister(),
		PVCs:          f.Core().V1().PersistentVolumeClaims().Lister(),
		Deployments:   f.Apps().V1().Deployments().Lister(),
		StatefulSets:  f.Apps().V1().StatefulSets().Lister(),
		DaemonSets:    f.Apps().V1().DaemonSets().Lister(),
		ReplicaSets:   f.Apps().V1().ReplicaSets().Lister(),
		Jobs:          f.Batch().V1().Jobs().Lister(),
		CronJobs:      f.Batch().V1().CronJobs().Lister(),
		HPAs:          f.Autoscaling().V2().HorizontalPodAutoscalers().Lister(),
	}
}

// OnPodDelete registers a DeleteFunc on the pod informer — the authoritative
// "pod is gone" signal. Registered before Start so no delete is missed.
func (in *Informers) OnPodDelete(fn func(obj any)) {
	_, _ = in.factory.Core().V1().Pods().Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{DeleteFunc: fn})
}

// OnNodeDelete registers a DeleteFunc on the node informer. Registered before
// Start so no delete is missed.
func (in *Informers) OnNodeDelete(fn func(obj any)) {
	_, _ = in.factory.Core().V1().Nodes().Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{DeleteFunc: fn})
}

// Start begins every informer and blocks until their caches have synced or ctx
// ends. It does not go on without one: an empty cache reads as an empty cluster.
func (in *Informers) Start(ctx context.Context) {
	in.factory.Start(ctx.Done())
	for ctx.Err() == nil {
		missing := in.unsynced(ctx)
		if len(missing) == 0 {
			return
		}
		if ctx.Err() == nil {
			slog.Warn("the cluster's objects are not collected yet: the Kubernetes API has not listed some of them; "+
				"check that the cluster agent's ClusterRole allows list and watch on them", "waiting_for", missing)
		}
	}
}

// unsynced waits for the caches up to syncWarnEvery and names the types of the
// ones still missing.
func (in *Informers) unsynced(ctx context.Context) []string {
	wait, cancel := context.WithTimeout(ctx, in.syncWarnEvery)
	defer cancel()
	var missing []string
	for objectType, synced := range in.factory.WaitForCacheSync(wait.Done()) {
		if !synced {
			missing = append(missing, objectType.Elem().Name())
		}
	}
	slices.Sort(missing)
	return missing
}
