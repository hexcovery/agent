package deploy

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// What the agent publishes is gated on a scan, and the gate is an ORDER of
// steps in a workflow file — the kind of thing that survives review because
// each step looks right on its own. These tests pin the order, who holds the
// publishing secrets, and the coordinates both depend on.

const (
	stagingImage = "rg.fr-par.scw.cloud/hexcovery-agent-staging/agent"
	publicImage  = "rg.fr-par.scw.cloud/hexcovery-agent/agent"
	// What people pull: our address in front of publicImage.
	installImage = "registry.hexcovery.com/hexcovery-agent/agent"

	workflowDir     = "../.github/workflows/"
	edgeWorkflow    = workflowDir + "edge.yml"
	releaseWorkflow = workflowDir + "release.yml"

	checksAction = "./.github/actions/checks"
	packagesE2E  = "./.github/actions/packages-e2e"

	mainOnly = "github.ref == 'refs/heads/main'"
)

// The job of each workflow that publishes.
var publishers = map[string]string{
	edgeWorkflow:    "edge",
	releaseWorkflow: "release",
}

type workflowStep struct {
	Name string            `yaml:"name"`
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	If   string            `yaml:"if"`
	Env  map[string]string `yaml:"env"`
	With map[string]string `yaml:"with"`
}

type workflowJob struct {
	If          string            `yaml:"if"`
	Needs       yaml.Node         `yaml:"needs"`
	Environment string            `yaml:"environment"`
	Permissions map[string]string `yaml:"permissions"`
	Steps       []workflowStep    `yaml:"steps"`
}

type workflowFile struct {
	On          yaml.Node         `yaml:"on"`
	Env         map[string]string `yaml:"env"`
	Permissions map[string]string `yaml:"permissions"`
	Concurrency struct {
		CancelInProgress bool `yaml:"cancel-in-progress"`
	} `yaml:"concurrency"`
	Jobs map[string]workflowJob `yaml:"jobs"`
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func readWorkflow(t *testing.T, path string) workflowFile {
	t.Helper()
	var wf workflowFile
	if err := yaml.Unmarshal([]byte(readFile(t, path)), &wf); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return wf
}

func allWorkflows(t *testing.T) []string {
	t.Helper()
	paths, err := filepath.Glob(workflowDir + "*.yml")
	if err != nil || len(paths) == 0 {
		t.Fatalf("no workflows found: %v", err)
	}
	return paths
}

func publishingJob(t *testing.T, path string) workflowJob {
	t.Helper()
	job, ok := readWorkflow(t, path).Jobs[publishers[path]]
	if !ok {
		t.Fatalf("%s has no %q job — this test needs updating", path, publishers[path])
	}
	return job
}

// `needs:` is a scalar when there is one dependency and a list when there are
// several; a []string would silently fail to parse the common case.
func needsOf(job workflowJob) []string {
	var one string
	if job.Needs.Decode(&one) == nil && one != "" {
		return []string{one}
	}
	var many []string
	_ = job.Needs.Decode(&many)
	return many
}

func stepIndex(job workflowJob, name string) int {
	for i, step := range job.Steps {
		if strings.Contains(step.Name, name) {
			return i
		}
	}
	return -1
}

func usesAction(job workflowJob, action string) bool {
	for _, step := range job.Steps {
		if step.Uses == action {
			return true
		}
	}
	return false
}

// Scan, then publish, then sign. Publishing before the scan leaves a rejected
// image on a public registry; signing before the scan puts our name on it.
func TestImageIsScannedBeforeItIsPublishedAndSigned(t *testing.T) {
	for workflow := range publishers {
		job := publishingJob(t, workflow)
		promote := stepIndex(job, "Promote the image to the public registry")
		sign := stepIndex(job, "Sign the published image")

		// Trivy picks linux/amd64 when handed a multi-platform index, so each
		// platform needs its own scan.
		for _, platform := range []string{"linux/amd64", "linux/arm64"} {
			scan := stepIndex(job, "Trivy scan ("+platform+")")
			if scan < 0 {
				t.Errorf("%s: nothing scans %s", workflow, platform)
				continue
			}
			if got := job.Steps[scan].With["platform"]; got != platform {
				t.Errorf("%s: the %s scan examines %q", workflow, platform, got)
			}
			if promote < 0 || scan > promote {
				t.Errorf("%s: the image is published before its %s scan", workflow, platform)
			}
		}
		if sign < promote || sign < 0 {
			t.Errorf("%s: the image must be signed after its promotion, or the signature is on the staging copy", workflow)
		}
	}
}

func TestPublishingChecksWhoCanPullWhat(t *testing.T) {
	for workflow := range publishers {
		job := publishingJob(t, workflow)
		assert := stepIndex(job, "Assert the public registry is public and the staging one is not")
		if assert < 0 || !strings.Contains(job.Steps[assert].Run, "private=${STAGING_IMAGE}:") {
			t.Errorf("%s: nothing checks that images not scanned yet are private", workflow)
		}
	}
}

func TestTheChartIsSigned(t *testing.T) {
	job := publishingJob(t, releaseWorkflow)
	publish := stepIndex(job, "Publish and sign the Helm chart")
	if publish < 0 || !strings.Contains(job.Steps[publish].Run, `cosign sign --yes "${PUBLIC_CHARTS}/agent@${digest}"`) {
		t.Error("the release publishes a chart it does not sign by digest")
	}
}

// SECURITY.md gives the commands people check a download with: the file they
// name is the one goreleaser signs into.
func TestSecurityPolicyNamesTheSignatureWePublish(t *testing.T) {
	const suffix = ".sigstore.json"
	if !strings.Contains(readFile(t, "../.goreleaser.yaml"), `signature: "${artifact}`+suffix+`"`) {
		t.Errorf("goreleaser does not sign into <artifact>%s — this test needs updating", suffix)
	}
	if !strings.Contains(readFile(t, "../SECURITY.md"), "--bundle checksums.txt"+suffix) {
		t.Errorf("SECURITY.md does not check checksums.txt with its %s", suffix)
	}
}

func TestTheWorkflowsAgreeOnTheRegistry(t *testing.T) {
	for workflow := range publishers {
		env := readWorkflow(t, workflow).Env
		if env["STAGING_IMAGE"] != stagingImage || env["PUBLIC_IMAGE"] != publicImage {
			t.Errorf("%s: staging %q and public %q, want %q and %q", workflow,
				env["STAGING_IMAGE"], env["PUBLIC_IMAGE"], stagingImage, publicImage)
		}
	}
}

// goreleaser builds into the private namespace and must not tag `latest`
// there: `latest` names the image people get, and it is the promotion —
// after the scan — that is allowed to move it.
func TestGoreleaserBuildsIntoStagingOnly(t *testing.T) {
	var cfg struct {
		DockersV2 []struct {
			Images []string `yaml:"images"`
			Tags   []string `yaml:"tags"`
		} `yaml:"dockers_v2"`
	}
	if err := yaml.Unmarshal([]byte(readFile(t, "../.goreleaser.yaml")), &cfg); err != nil {
		t.Fatalf("parse .goreleaser.yaml: %v", err)
	}
	if len(cfg.DockersV2) == 0 {
		t.Fatal("no dockers_v2 block — this test needs updating")
	}

	for _, block := range cfg.DockersV2 {
		for _, image := range block.Images {
			if image != stagingImage {
				t.Errorf("goreleaser pushes straight to %q instead of the staging namespace", image)
			}
		}
		for _, tag := range block.Tags {
			if tag == "latest" {
				t.Error("goreleaser tags `latest` on the unscanned image; the promotion step owns that tag")
			}
		}
	}
}

// Publishing signs what it publishes. Doing that to something no test has
// touched is how a broken commit acquires our signature.
func TestPublishingWaitsForTheChecks(t *testing.T) {
	for workflow, publisher := range publishers {
		all := readWorkflow(t, workflow).Jobs
		checked, packaged := false, false
		for _, dep := range needsOf(publishingJob(t, workflow)) {
			checked = checked || usesAction(all[dep], checksAction)
			packaged = packaged || usesAction(all[dep], packagesE2E)
		}
		if !checked {
			t.Errorf("%s: %q publishes without waiting for the checks", workflow, publisher)
		}
		if !packaged {
			t.Errorf("%s: %q publishes packages nobody installed on a real distribution", workflow, publisher)
		}
	}
	if !usesAction(readWorkflow(t, workflowDir+"ci.yml").Jobs["check"], checksAction) {
		t.Error("ci.yml does not run the checks the publishing workflows run")
	}
}

// workflow_dispatch runs on any branch: the publishing job refuses anything but
// main. The exact condition also keeps out an `always()`, which would let it run
// after a failed check.
func TestThePublishersRunOnMainOnly(t *testing.T) {
	for workflow, publisher := range publishers {
		if got := publishingJob(t, workflow).If; got != mainOnly {
			t.Errorf("%s: %q runs on %q, want %q", workflow, publisher, got, mainOnly)
		}
	}
}

// Anybody can read these workflows, and a pull request can start some of them.
// The publishing secrets are in the `release` environment, which GitHub opens to
// main only, and no other job names a secret, gets an identity to sign with, or
// writes to the repository.
func TestOnlyThePublishersHoldSecrets(t *testing.T) {
	for _, workflow := range allWorkflows(t) {
		wf := readWorkflow(t, workflow)
		if len(wf.Permissions) != 1 || wf.Permissions["contents"] != "read" {
			t.Errorf("%s: permissions = %v, want contents: read alone", workflow, wf.Permissions)
		}
		for _, value := range wf.Env {
			if strings.Contains(value, "secrets.") {
				t.Errorf("%s: a secret in the workflow's env reaches every job", workflow)
			}
		}
		for name, job := range wf.Jobs {
			if publishers[workflow] == name {
				checkPublisher(t, workflow, name, job)
				continue
			}
			if job.Environment != "" || len(job.Permissions) != 0 || namesASecret(job) {
				t.Errorf("%s: %q does not publish, and has an environment, permissions or a secret", workflow, name)
			}
		}
	}
}

func checkPublisher(t *testing.T, workflow, name string, job workflowJob) {
	t.Helper()
	if job.Environment != "release" {
		t.Errorf("%s: %q runs in environment %q, want release", workflow, name, job.Environment)
	}
	if len(job.Permissions) != 2 || job.Permissions["contents"] != "read" || job.Permissions["id-token"] != "write" {
		t.Errorf("%s: %q permissions = %v, want contents: read and id-token: write", workflow, name, job.Permissions)
	}
	if !namesASecret(job) {
		t.Errorf("%s: %q publishes without the publishing secrets — this test needs updating", workflow, name)
	}
	for _, step := range job.Steps {
		if strings.Contains(step.Run, "secrets.") || strings.Contains(step.Run, "PKG_SIGNING") {
			t.Errorf("%s: %q names a secret in a run script; it reaches the script through env only", workflow, step.Name)
		}
	}
}

func namesASecret(job workflowJob) bool {
	for _, step := range job.Steps {
		values := []string{step.Run, step.If}
		for _, v := range step.Env {
			values = append(values, v)
		}
		for _, v := range step.With {
			values = append(values, v)
		}
		for _, v := range values {
			if strings.Contains(v, "secrets.") || strings.Contains(v, "github.token") {
				return true
			}
		}
	}
	return false
}

// pull_request_target and workflow_run run with the repository's own rights on
// what a pull request brings.
func TestNoWorkflowRunsAPullRequestWithOurRights(t *testing.T) {
	for _, workflow := range allWorkflows(t) {
		var events map[string]yaml.Node
		on := readWorkflow(t, workflow).On
		if err := on.Decode(&events); err != nil || len(events) == 0 {
			t.Fatalf("%s: cannot read its events: %v", workflow, err)
		}
		for _, event := range []string{"pull_request_target", "workflow_run"} {
			if _, ok := events[event]; ok {
				t.Errorf("%s runs on %s", workflow, event)
			}
		}
		if _, ok := events["pull_request"]; ok && publishers[workflow] != "" {
			t.Errorf("%s publishes, and a pull request can start it", workflow)
		}
	}
}

// A tag can be moved to other code by whoever holds the action's repository.
// checkout leaves its token in .git/config unless told not to.
func TestActionsArePinnedAndCheckoutKeepsNoToken(t *testing.T) {
	actions, err := filepath.Glob("../.github/actions/*/action.yml")
	if err != nil || len(actions) == 0 {
		t.Fatalf("no composite actions found: %v", err)
	}
	steps := map[string][]workflowStep{}
	for _, path := range actions {
		var action struct {
			Runs struct {
				Steps []workflowStep `yaml:"steps"`
			} `yaml:"runs"`
		}
		if err := yaml.Unmarshal([]byte(readFile(t, path)), &action); err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		steps[path] = action.Runs.Steps
	}
	for _, path := range allWorkflows(t) {
		for _, job := range readWorkflow(t, path).Jobs {
			steps[path] = append(steps[path], job.Steps...)
		}
	}
	for path, list := range steps {
		for _, step := range list {
			if step.Uses == "" || strings.HasPrefix(step.Uses, "./") {
				continue
			}
			_, ref, _ := strings.Cut(step.Uses, "@")
			if len(ref) != 40 || strings.Trim(ref, "0123456789abcdef") != "" {
				t.Errorf("%s: %s is not pinned to a commit", path, step.Uses)
			}
			if strings.HasPrefix(step.Uses, "actions/checkout@") && step.With["persist-credentials"] != "false" {
				t.Errorf("%s: a checkout keeps its token in .git/config", path)
			}
		}
	}
}

// What the workflows download runs beside the publishing secrets. The tool
// action holds the checksum of each; these actions fetch the same tools, or an
// image run with every privilege, and trust what the download site says.
func TestDownloadedToolsHaveTheirChecksumHere(t *testing.T) {
	const pins = "../.github/actions/tool/action.yml"
	paths, err := filepath.Glob("../.github/actions/*/action.yml")
	if err != nil || len(paths) == 0 {
		t.Fatalf("no composite actions found: %v", err)
	}
	for _, path := range append(paths, allWorkflows(t)...) {
		content := readFile(t, path)
		for _, action := range []string{"goreleaser/goreleaser-action", "azure/setup-helm", "anchore/sbom-action", "docker/setup-qemu-action"} {
			if strings.Contains(content, "uses: "+action) {
				t.Errorf("%s: %s downloads a program with no checksum of ours: use .github/actions/tool", path, action)
			}
		}
		if path != pins && strings.Contains(content, "releases/download/") {
			t.Errorf("%s downloads a release file itself: add it to .github/actions/tool", path)
		}
	}

	pinned := readFile(t, pins)
	urls := strings.Count(pinned, " url=")
	sums := regexp.MustCompile(`(?m)^\s+sha256=[0-9a-f]{64}$`).FindAllString(pinned, -1)
	if urls == 0 || len(sums) != urls || !strings.Contains(pinned, "sha256sum --check") {
		t.Errorf("%s: %d downloads and %d checksums, want one each, and checked", pins, urls, len(sums))
	}
}

// A version is one commit: a re-run of a failed release is fine, the same
// number built from other code would put two binaries under one version.
func TestAReleaseVersionIsBoundToItsCommit(t *testing.T) {
	job := publishingJob(t, releaseWorkflow)
	tag := stepIndex(job, "Refuse a version whose tag is not this commit")
	check := stepIndex(job, "Refuse a version already released from another commit")
	build := stepIndex(job, "goreleaser (build")
	record := stepIndex(job, "Record the commit this version is published from")
	promote := stepIndex(job, "Promote the image to the public registry")
	if tag < 0 || check < 0 || build < 0 || tag > build || check > build {
		t.Error("release must check the version's tag and commit marker before it builds")
	}
	// Written before the first thing goes public, so a run that fails halfway
	// still binds its re-run to this commit.
	if record < 0 || promote < 0 || record > promote {
		t.Error("release must record the commit before it publishes anything")
	}
	// goreleaser refuses a dirty tree, untracked files included: a marker
	// downloaded into the checkout would fail every re-run.
	if check >= 0 && !strings.Contains(job.Steps[check].Run, `marker="${RUNNER_TEMP}/released-commit"`) {
		t.Error("release must download the commit marker outside the checkout ($RUNNER_TEMP)")
	}
}

// Edge may break by definition, so its publish skips the package e2e when the
// packaging did not change since the last published edge build. A release never
// skips it. The comparison needs the commit edge was really published from,
// recorded after the publish and never before it.
func TestOnlyEdgeSkipsThePackageE2E(t *testing.T) {
	for workflow, want := range map[string]string{
		edgeWorkflow:    "steps.changed.outputs.e2e == 'true'",
		releaseWorkflow: "",
	} {
		found := false
		for _, step := range readWorkflow(t, workflow).Jobs["packages"].Steps {
			if step.Uses != packagesE2E {
				continue
			}
			found = true
			if step.If != want {
				t.Errorf("%s: the package e2e runs on %q, want %q", workflow, step.If, want)
			}
		}
		if !found {
			t.Errorf("%s: its packages job does not run the package e2e", workflow)
		}
	}

	job := publishingJob(t, edgeWorkflow)
	if record := stepIndex(job, "Record the published edge commit"); record != len(job.Steps)-1 {
		t.Error("edge must record the published edge commit as its last step")
	}
}

// The paths e2e-needed.sh compares must exist: a renamed file would drop out of
// the comparison, and its changes would never be tested again.
func TestThePackagingPathsExist(t *testing.T) {
	var paths []string
	for _, line := range strings.Split(readFile(t, "packaging/e2e-needed.sh"), "\n") {
		if value, ok := strings.CutPrefix(line, `PACKAGING="`); ok {
			paths = strings.Fields(strings.TrimSuffix(value, `"`))
		}
	}
	if len(paths) == 0 {
		t.Fatal("e2e-needed.sh has no PACKAGING list — this test needs updating")
	}
	for _, p := range paths {
		if _, err := os.Stat("../" + p); err != nil {
			t.Errorf("e2e-needed.sh compares %s, which does not exist", p)
		}
	}
}

// edge/ is synced with --delete from a directory holding only this build's
// files: synced from dist/ with filters, files of older layouts stay forever.
func TestEdgeTarballsAreSyncedFromTheirOwnDirectory(t *testing.T) {
	if !strings.Contains(readFile(t, edgeWorkflow),
		`aws s3 sync edge-upload/ "s3://${BUCKET}/edge/" --endpoint-url "$S3_ENDPOINT" --delete`) {
		t.Error("edge does not sync edge/ from its own staging directory with --delete")
	}
}

// The one-liner installs from the repository. Moving install.sh, latest/ and
// the version marker before the repository holds the version would hand
// people a release they cannot install.
func TestReleasePublishesTheRepositoriesFirst(t *testing.T) {
	job := publishingJob(t, releaseWorkflow)
	repos := stepIndex(job, "Publish the stable APT and RPM repositories")
	upload := stepIndex(job, "Upload the tarballs and install.sh")
	if repos < 0 || upload < 0 {
		t.Fatal("the repository publish or the bucket upload step is missing — this test needs updating")
	}
	if repos > upload {
		t.Error("install.sh and the version marker move before the repositories hold the release")
	}
}

// A run canceled in the middle of a publish can leave a new repomd.xml.asc
// beside the old repomd.xml, and dnf refuses the repository until the next one.
func TestPublishingRunsAreQueuedNotCanceled(t *testing.T) {
	for workflow := range publishers {
		if readWorkflow(t, workflow).Concurrency.CancelInProgress {
			t.Errorf("%s cancels a run in progress, which can stop it halfway through a repository publish", workflow)
		}
	}
}

// The signed roots go last: a client that reads them finds every file they name.
func TestRepositoryRootsAreUploadedLast(t *testing.T) {
	script := readFile(t, "packaging/publish-repo.sh")
	order := func(first, then string) {
		i, j := strings.Index(script, first), strings.Index(script, then)
		if i < 0 || j < 0 {
			t.Fatalf("publish-repo.sh lost %q or %q — this test needs updating", first, then)
		}
		if i > j {
			t.Errorf("publish-repo.sh uploads %q after %q", first, then)
		}
	}
	order(`push "apt/$pool"`, `push "$dists_rel/main"`)
	order(`push "$dists_rel/main"`, `push_file "$dists_rel/Release"`)
	order(`push_file "$dists_rel/Release"`, `push_file "$dists_rel/InRelease"`)
	order(`push "$rel/pool"`, `push "$rel/repodata" --exclude`)
	order(`push "$rel/repodata" --exclude`, `push_file "$rel/repodata/repomd.xml"`)
}

// The chart is what people install, so it must name the registry that only
// ever receives scanned images.
func TestChartPullsFromThePublicRegistry(t *testing.T) {
	var values struct {
		Image struct {
			Repository string `yaml:"repository"`
		} `yaml:"image"`
	}
	if err := yaml.Unmarshal([]byte(readFile(t, "helm/agent/values.yaml")), &values); err != nil {
		t.Fatalf("parse values.yaml: %v", err)
	}
	if values.Image.Repository != installImage {
		t.Errorf("the chart pulls from %q, not the public registry %q", values.Image.Repository, installImage)
	}
}
