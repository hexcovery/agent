package deploy

import (
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// What the image is built FROM, and what the binary inside it carries, are
// decisions no reader of the Dockerfile can check: a tag moves under you and a
// build path is only visible with `strings`. These tests hold them.

var dockerfiles = []string{"../Dockerfile", "../Dockerfile.goreleaser"}

// A moving tag means two builds of the same commit can differ, with nothing in
// git to say why. The digest is what makes "rebuild 0.4.2" answerable.
func TestBaseImagesArePinnedByDigest(t *testing.T) {
	for _, path := range dockerfiles {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		for _, line := range strings.Split(string(data), "\n") {
			trimmed := strings.TrimSpace(line)
			if !strings.HasPrefix(trimmed, "FROM ") {
				continue
			}
			if !strings.Contains(trimmed, "@sha256:") {
				t.Errorf("%s: base image is not pinned by digest: %s", path, trimmed)
			}
		}
	}
}

// Kubernetes' runAsNonRoot check cannot resolve a user NAME against the image's
// passwd file, which is why the chart pins 65532 numerically. A numeric USER
// puts that guarantee in the artifact instead of in our chart, so it holds for
// anyone who runs the image any other way.
func TestImageRunsAsANumericUser(t *testing.T) {
	for _, path := range dockerfiles {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		found := false
		for _, line := range strings.Split(string(data), "\n") {
			trimmed := strings.TrimSpace(line)
			if !strings.HasPrefix(trimmed, "USER ") {
				continue
			}
			found = true
			if strings.Contains(trimmed, "nonroot") {
				t.Errorf("%s: USER is a name, which runAsNonRoot cannot verify: %s", path, trimmed)
			}
		}
		if !found {
			t.Errorf("%s: no USER, so the image runs as root", path)
		}
	}
}

// Without -trimpath the binary embeds the absolute paths of whoever built it —
// their home directory included — and two builds of one commit never match.
// Every path that produces a shipped binary needs it, or the ones that have it
// prove nothing.
func TestEveryBuildTrimsPaths(t *testing.T) {
	for _, path := range []string{
		"../.goreleaser.yaml", // release and edge binaries (edge runs it as a snapshot)
		"../Dockerfile",       // local/dev image
		"../Makefile",         // what a developer builds by hand
	} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if !strings.Contains(string(data), "-trimpath") {
			t.Errorf("%s: builds without -trimpath", path)
		}
	}
}

// A digest that nothing updates is a base image frozen at the day it was
// pinned, quietly collecting the CVEs the release gate then fails on. The pin
// above is only safe because this exists, and no comment keeps that link alive.
func TestDependabotWatchesTheDockerfiles(t *testing.T) {
	data, err := os.ReadFile("../.github/dependabot.yml")
	if err != nil {
		t.Fatalf("read dependabot.yml: %v", err)
	}
	var cfg struct {
		Updates []struct {
			Ecosystem string `yaml:"package-ecosystem"`
			Directory string `yaml:"directory"`
		} `yaml:"updates"`
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("parse dependabot.yml: %v", err)
	}
	for _, u := range cfg.Updates {
		if u.Ecosystem == "docker" && u.Directory == "/" {
			return
		}
	}
	t.Error("no docker ecosystem for /: the pinned base-image digests would never be updated")
}
