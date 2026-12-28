package exporter

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The public page states the queue bounds as numbers, and numbers are the part
// of a documentation page that goes wrong without anyone touching it: raising a
// limit here leaves the page quoting the old one, and a reader sizing a host
// believes it. The prose beside them is not pinned — only what the code owns.
func TestPublicPageStatesTheRealQueueBounds(t *testing.T) {
	docs := os.Getenv("HEXCOVERY_DOCS_DIR")
	if docs == "" {
		t.Skip("HEXCOVERY_DOCS_DIR is not set: the source of docs.hexcovery.com is not in this repository")
	}
	page := filepath.Join(docs, "data-collection", "agent-configuration.md")
	data, err := os.ReadFile(page)
	if err != nil {
		t.Fatalf("read %s: %v", page, err)
	}
	text := string(data)

	// Without the section the assertions below would pass on any page that
	// happens to contain the digits, so the suite would stop checking silently.
	if !strings.Contains(text, "## Batching and delivery") {
		t.Fatal("the page has no 'Batching and delivery' section — it was restructured and this test stopped checking anything")
	}

	count := strconv.Itoa(defaultChannelSize)
	if !strings.Contains(text, count) {
		t.Errorf("the queue holds %s messages, the public page does not say so", count)
	}

	mib := strconv.FormatInt(defaultQueueBytes>>20, 10) + " MiB"
	if !strings.Contains(text, mib) {
		t.Errorf("the queue budget is %s, the public page does not say so", mib)
	}
}
