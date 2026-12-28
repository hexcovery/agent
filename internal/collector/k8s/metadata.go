package k8s

import "strings"

// MetadataConfig controls which K8s object labels/annotations the collectors ship.
// The allowlists bound cardinality (never ship everything); the value cap is a blob
// safety net (e.g. kubectl's last-applied-configuration). An allowlist entry ending in
// "/" is a prefix (keeps every key under that domain), otherwise it's an exact key.
type MetadataConfig struct {
	LabelAllow      []string
	AnnotationAllow []string
	ValueMaxBytes   int
}

// DefaultMetadataConfig is the generous, documented default: the recommended K8s label
// domains + common bare keys, and the common annotation domains. Customers extend the
// allowlists via config; churn keys (pod-template-hash…) are deliberately absent.
func DefaultMetadataConfig() MetadataConfig {
	return MetadataConfig{
		LabelAllow: []string{
			// domains (prefix — keeps every key under them)
			"app.kubernetes.io/", "kubernetes.io/", "beta.kubernetes.io/",
			"topology.kubernetes.io/", "node.kubernetes.io/", "node-role.kubernetes.io/",
			"helm.sh/", "hexcovery.com/",
			// common bare keys (exact)
			"app", "version", "component", "tier", "k8s-app",
			"env", "environment", "team", "owner", "release",
		},
		AnnotationAllow: []string{
			"prometheus.io/", "meta.helm.sh/", "deployment.kubernetes.io/",
			"kubernetes.io/", "checksum/", "hexcovery.com/",
		},
		ValueMaxBytes: 4096,
	}
}

// forObject filters an object's labels + annotations through their allowlists + cap —
// the one call every K8s collector makes to stamp its two metadata Maps.
func (m MetadataConfig) forObject(labels, annotations map[string]string) (map[string]string, map[string]string) {
	return filterMetadata(labels, m.LabelAllow, m.ValueMaxBytes),
		filterMetadata(annotations, m.AnnotationAllow, m.ValueMaxBytes)
}

// filterMetadata returns only the entries whose key is allowed and whose value fits the
// cap; nil when nothing matches.
func filterMetadata(m map[string]string, allow []string, maxValueBytes int) map[string]string {
	if len(m) == 0 || len(allow) == 0 {
		return nil
	}
	out := make(map[string]string)
	for k, v := range m {
		if maxValueBytes > 0 && len(v) > maxValueBytes {
			continue
		}
		if matchAllow(k, allow) {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// matchAllow reports whether key passes the allowlist: an entry ending in "/" is a
// prefix match (app.kubernetes.io/ → app.kubernetes.io/name), otherwise an exact match
// (bare keys like "app"). Churn keys (pod-template-hash…) fall through and are dropped.
func matchAllow(key string, allow []string) bool {
	for _, a := range allow {
		if strings.HasSuffix(a, "/") {
			if strings.HasPrefix(key, a) {
				return true
			}
		} else if key == a {
			return true
		}
	}
	return false
}
