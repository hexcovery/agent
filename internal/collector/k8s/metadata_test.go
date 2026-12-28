package k8s

import (
	"strings"
	"testing"
)

func TestMatchAllow(t *testing.T) {
	allow := []string{"app.kubernetes.io/", "app", "hexcovery.com/"}
	cases := map[string]bool{
		"app.kubernetes.io/name":     true,  // prefix
		"app.kubernetes.io/anything": true,  // prefix keeps the whole domain
		"app":                        true,  // exact
		"application":                false, // exact "app" must NOT prefix-match a bare key
		"hexcovery.com/service":      true,
		"pod-template-hash":          false, // churn, unlisted
		"other":                      false,
	}
	for k, want := range cases {
		if got := matchAllow(k, allow); got != want {
			t.Errorf("matchAllow(%q) = %v, want %v", k, got, want)
		}
	}
}

func TestFilterMetadata(t *testing.T) {
	cfg := DefaultMetadataConfig()
	in := map[string]string{
		"app.kubernetes.io/name": "web",                     // prefix keep
		"app":                    "legacy",                  // exact keep
		"pod-template-hash":      "abc123",                  // churn → dropped (unlisted)
		"hexcovery.com/huge":     strings.Repeat("x", 5000), // allowed key, over cap → dropped
	}
	out := filterMetadata(in, cfg.LabelAllow, cfg.ValueMaxBytes)
	if out["app.kubernetes.io/name"] != "web" || out["app"] != "legacy" {
		t.Fatalf("kept keys wrong: %v", out)
	}
	if _, ok := out["pod-template-hash"]; ok {
		t.Error("churn key should be dropped")
	}
	if _, ok := out["hexcovery.com/huge"]; ok {
		t.Error("over-cap value should be dropped even for an allowed key")
	}

	if filterMetadata(nil, cfg.LabelAllow, cfg.ValueMaxBytes) != nil {
		t.Error("nil in → nil out")
	}
	if filterMetadata(map[string]string{"nope": "x"}, cfg.LabelAllow, 0) != nil {
		t.Error("no matches → nil")
	}
}
