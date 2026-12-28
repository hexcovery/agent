package k8s

import (
	"context"
	"fmt"
	"os"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	metricsclient "k8s.io/metrics/pkg/client/clientset/versioned"
)

// Client wraps Kubernetes clients.
type Client struct {
	Clientset     kubernetes.Interface
	MetricsClient metricsclient.Interface
	ClusterName   string
	Namespace     string // optional: filter to specific namespace
	// Informers is what the cluster agent's object collectors read. Nil in the
	// node agent, which has none of them.
	Informers *Informers
	// Meta bounds which object labels/annotations the collectors ship (allowlist +
	// value cap). Defaults to DefaultMetadataConfig(); overridden from agent config.
	Meta MetadataConfig
	// RestConfig is the API connection the clients were built from; the kubelet
	// client reuses its credentials.
	RestConfig *rest.Config
}

// NewClient creates a new Kubernetes client.
// It auto-detects in-cluster config, falls back to kubeconfig.
func NewClient(ctx context.Context, clusterName, namespace string) (*Client, error) {
	var config *rest.Config
	var err error
	var inCluster bool

	// Try in-cluster config first
	config, err = rest.InClusterConfig()
	if err != nil {
		// Fall back to kubeconfig
		loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
		configOverrides := &clientcmd.ConfigOverrides{}
		kubeConfig := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, configOverrides)
		config, err = kubeConfig.ClientConfig()
		if err != nil {
			// No kubeconfig AND not in a pod means Kubernetes collection was
			// switched on where there is no cluster — a configuration choice,
			// not a fault, and client-go's "try setting KUBERNETES_MASTER"
			// sends the reader somewhere useless. Any other failure (a
			// kubeconfig that exists and is broken, an unreachable API) is a
			// real fault and keeps its own error: telling that operator to
			// disable collection would be the wrong advice.
			if clientcmd.IsEmptyConfig(err) {
				return nil, fmt.Errorf(
					"kubernetes collection is enabled, or NODE_NAME is set, but there is no cluster to reach: " +
						"not running in a pod and no kubeconfig found. On a plain host use `profile: linux`, " +
						"or set `collectors.kubernetes.enabled: false`, and leave NODE_NAME unset")
			}
			return nil, fmt.Errorf("load kubeconfig: %w", err)
		}
		inCluster = false
	} else {
		inCluster = true
	}

	// Create clientset
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("create kubernetes client: %w", err)
	}

	// Create metrics client
	metricsClient, err := metricsclient.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("create metrics client: %w", err)
	}

	// Auto-detect cluster name if not provided
	if clusterName == "" {
		clusterName = autoDetectClusterName(inCluster)
	}

	return &Client{
		Clientset:     clientset,
		MetricsClient: metricsClient,
		ClusterName:   clusterName,
		Namespace:     namespace,
		Meta:          DefaultMetadataConfig(),
		RestConfig:    config,
	}, nil
}

// autoDetectClusterName attempts to determine cluster name from environment.
func autoDetectClusterName(inCluster bool) string {
	// Try common environment variables
	if name := os.Getenv("CLUSTER_NAME"); name != "" {
		return name
	}
	if name := os.Getenv("K8S_CLUSTER_NAME"); name != "" {
		return name
	}

	// Check for cloud provider metadata
	if name := os.Getenv("EKS_CLUSTER_NAME"); name != "" {
		return name
	}
	if name := os.Getenv("GKE_CLUSTER_NAME"); name != "" {
		return name
	}
	if name := os.Getenv("AKS_CLUSTER_NAME"); name != "" {
		return name
	}

	// Default
	if inCluster {
		return "unknown-cluster"
	}
	return "local-cluster"
}
