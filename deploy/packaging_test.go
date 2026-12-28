package deploy

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The .deb/.rpm packages carry decisions that no single file states on its own:
// config.yaml belongs to the customer and is never part of the package, the
// service is enabled but not started on install, and the capabilities come from
// the unit, never from setcap. These tests pin them on the files themselves; the
// end-to-end run in packaging/e2e.sh proves them on real distributions.

type nfpmContent struct {
	Src  string `yaml:"src"`
	Dst  string `yaml:"dst"`
	Type string `yaml:"type"`
}

type nfpmBlock struct {
	ID       string        `yaml:"id"`
	Formats  []string      `yaml:"formats"`
	Bindir   string        `yaml:"bindir"`
	Contents []nfpmContent `yaml:"contents"`
	Scripts  struct {
		PostInstall string `yaml:"postinstall"`
		PreRemove   string `yaml:"preremove"`
		PostRemove  string `yaml:"postremove"`
	} `yaml:"scripts"`
}

type archiveFile struct {
	Src string `yaml:"src"`
	Dst string `yaml:"dst"`
}

func goreleaserConfig(t *testing.T) (nfpms []nfpmBlock, archiveFiles []archiveFile) {
	t.Helper()
	data, err := os.ReadFile("../.goreleaser.yaml")
	if err != nil {
		t.Fatalf("read .goreleaser.yaml: %v", err)
	}
	var cfg struct {
		Nfpms    []nfpmBlock `yaml:"nfpms"`
		Archives []struct {
			Files []yaml.Node `yaml:"files"`
		} `yaml:"archives"`
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("parse .goreleaser.yaml: %v", err)
	}
	for _, archive := range cfg.Archives {
		for _, node := range archive.Files {
			var plain string
			if node.Decode(&plain) == nil {
				archiveFiles = append(archiveFiles, archiveFile{Src: plain})
				continue
			}
			var f archiveFile
			if err := node.Decode(&f); err != nil {
				t.Fatalf("archive file entry: %v", err)
			}
			archiveFiles = append(archiveFiles, f)
		}
	}
	return cfg.Nfpms, archiveFiles
}

func agentPackage(t *testing.T) nfpmBlock {
	t.Helper()
	nfpms, _ := goreleaserConfig(t)
	if len(nfpms) != 1 {
		t.Fatalf("expected exactly one nfpms block, got %d — this test needs updating", len(nfpms))
	}
	return nfpms[0]
}

func readScript(t *testing.T, path string) string {
	t.Helper()
	if path == "" {
		t.Fatal("script not declared in .goreleaser.yaml")
	}
	data, err := os.ReadFile("../" + path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func TestPackageIsDebAndRPM(t *testing.T) {
	pkg := agentPackage(t)
	got := strings.Join(pkg.Formats, ",")
	if got != "deb,rpm" {
		t.Errorf("formats = %q, want deb,rpm", got)
	}
}

// A conffile that the customer edits and we also change makes dpkg stop and ask
// at upgrade time, which hangs unattended upgrades. config.yaml is therefore not
// in the package at all: postinstall creates it once from config.yaml.default.
func TestPackageNeverOwnsTheCustomerConfig(t *testing.T) {
	pkg := agentPackage(t)
	foundDefault := false
	for _, c := range pkg.Contents {
		switch c.Dst {
		case "/etc/hexcovery-agent/config.yaml", "/etc/hexcovery-agent/environment":
			t.Errorf("the package ships %s; it belongs to the customer and must only be created by postinstall", c.Dst)
		case "/etc/hexcovery-agent/config.yaml.default":
			foundDefault = true
			if strings.HasPrefix(c.Type, "config") {
				t.Errorf("config.yaml.default is a %q; it must be a plain file, replaced on every upgrade", c.Type)
			}
		}
	}
	if !foundDefault {
		t.Error("the package does not ship /etc/hexcovery-agent/config.yaml.default")
	}
}

// Apache-2.0 §4 asks for the license and the NOTICE to travel with every copy, and
// our dependencies' licenses ask the same of the binary.
func TestPackageCarriesTheLicenses(t *testing.T) {
	shipped := map[string]bool{}
	for _, c := range agentPackage(t).Contents {
		shipped[c.Dst] = true
	}
	for _, name := range []string{"LICENSE", "NOTICE", "THIRD_PARTY_NOTICES"} {
		if !shipped["/usr/share/doc/hexcovery-agent/"+name] {
			t.Errorf("the package does not ship %s", name)
		}
	}
	for _, path := range dockerfiles {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if !strings.Contains(string(data), "COPY LICENSE NOTICE THIRD_PARTY_NOTICES /usr/share/doc/hexcovery-agent/") {
			t.Errorf("%s: the image does not carry the licenses", path)
		}
	}
}

func TestPackagedPathsMatchTheUnit(t *testing.T) {
	pkg := agentPackage(t)
	if pkg.Bindir != "/usr/bin" {
		t.Errorf("bindir = %q, want /usr/bin", pkg.Bindir)
	}
	unitShipped := false
	for _, c := range pkg.Contents {
		if c.Dst == "/usr/lib/systemd/system/hexcovery-agent.service" {
			unitShipped = true
		}
	}
	if !unitShipped {
		t.Error("the unit is not shipped to /usr/lib/systemd/system — /etc/systemd/system is the administrator's")
	}

	unit, err := os.ReadFile("systemd/hexcovery-agent.service")
	if err != nil {
		t.Fatalf("read unit: %v", err)
	}
	if !strings.Contains(string(unit), "ExecStart=/usr/bin/hexcovery-agent ") {
		t.Error("the unit's ExecStart does not point at the packaged binary /usr/bin/hexcovery-agent")
	}
}

func TestPostinstallCreatesCustomerFilesOnlyWhenAbsent(t *testing.T) {
	script := readScript(t, agentPackage(t).Scripts.PostInstall)

	for _, file := range []string{"config.yaml", "environment"} {
		guard := regexp.MustCompile(`\[ -e "\$CONF_DIR/` + regexp.QuoteMeta(file) + `" \] \|\|`)
		if !guard.MatchString(script) {
			t.Errorf("postinstall does not guard the creation of %s on its absence", file)
		}
	}
	if strings.Count(script, "install -m 0640 -o root -g hexcovery-agent") < 2 {
		t.Error("postinstall must create config.yaml and environment with install -m 0640 -o root -g hexcovery-agent")
	}
}

// Enabling without starting: on a fresh install there is no API key yet, and a
// started agent would fail in a restart loop until there is.
func TestPostinstallEnablesButNeverStarts(t *testing.T) {
	script := readScript(t, agentPackage(t).Scripts.PostInstall)
	if !strings.Contains(script, "enable") {
		t.Error("postinstall never enables the service")
	}
	for _, line := range strings.Split(script, "\n") {
		code := strings.TrimSpace(line)
		if strings.HasPrefix(code, "#") {
			continue
		}
		if regexp.MustCompile(`\b(start|--now)\b`).MatchString(code) && !strings.Contains(code, "try-restart") {
			t.Errorf("postinstall starts the service: %q", code)
		}
	}
}

func TestPackageScriptsNeverSetCapabilities(t *testing.T) {
	pkg := agentPackage(t)
	for _, path := range []string{pkg.Scripts.PostInstall, pkg.Scripts.PreRemove, pkg.Scripts.PostRemove} {
		if strings.Contains(readScript(t, path), "setcap") {
			t.Errorf("%s runs setcap; the capabilities come from the systemd unit", path)
		}
	}
}

// config.yaml and environment are the customer's: removal and purge leave them,
// and a reinstall finds them in place.
func TestRemovalNeverDeletesCustomerFiles(t *testing.T) {
	pkg := agentPackage(t)
	for _, path := range []string{pkg.Scripts.PreRemove, pkg.Scripts.PostRemove} {
		script := readScript(t, path)
		for _, line := range strings.Split(script, "\n") {
			if strings.Contains(line, "rm ") && strings.Contains(line, "hexcovery-agent") {
				t.Errorf("%s deletes files: %q", path, strings.TrimSpace(line))
			}
		}
	}
}

func TestPreremoveStopsOnlyOnRemoval(t *testing.T) {
	script := readScript(t, agentPackage(t).Scripts.PreRemove)
	// deb passes "remove" (and "upgrade" on upgrade), rpm passes 0 on erase.
	if !strings.Contains(script, "remove)") || !strings.Contains(script, "0)") {
		t.Error("preremove must act only on deb `remove` and rpm `0`, never on an upgrade")
	}
}

// dnf checks each package's own signature (gpgcheck=1) besides the signed
// repomd.xml; apt verifies only the signed Release, so the .debs carry none.
func TestPublishingSignsTheRPMs(t *testing.T) {
	data, err := os.ReadFile("packaging/publish-repo.sh")
	if err != nil {
		t.Fatalf("read publish-repo.sh: %v", err)
	}
	script := string(data)
	if !strings.Contains(script, "rpmsign") || !strings.Contains(script, "--addsign") {
		t.Error("publish-repo.sh does not sign the RPMs with rpmsign --addsign")
	}
	if !strings.Contains(script, "is not signed") {
		t.Error("publish-repo.sh does not refuse an RPM that is still unsigned after signing")
	}
}

// The publisher signs again what it pulls from the bucket, so it must check it
// first, before anything is added: a package planted in the bucket would
// otherwise come out with our signature. e2e.sh exercises the refusals.
func TestPublishingVerifiesWhatItPullsBeforeSigning(t *testing.T) {
	data, err := os.ReadFile("packaging/publish-repo.sh")
	if err != nil {
		t.Fatalf("read publish-repo.sh: %v", err)
	}
	script := string(data)
	before := func(first, then, why string) {
		i, j := strings.Index(script, first), strings.Index(script, then)
		if i < 0 || j < 0 || i > j {
			t.Errorf("publish-repo.sh: %s (%q before %q)", why, first, then)
		}
	}
	// The anchor is the committed key, never the bucket's gpg.key.
	before(`PUBLIC_KEY=${PKG_PUBLIC_KEY:-$HERE/hexcovery-packages.asc}`, `gpg --batch --quiet --import "$PUBLIC_KEY"`,
		"the trust anchor must be the committed public key")
	before(`cp "$PUBLIC_KEY" "$REPO/gpg.key"`, "push_file gpg.key", "the published gpg.key must be the committed key")
	// What is known is what the previous signed index lists.
	before(`verified --output "$WORK/Release.old" --decrypt "$dists/InRelease"`, `by-hash/SHA256/$sum"`,
		"InRelease must verify before the Packages it names is read")
	before(`verified --verify "$repo/repodata/repomd.xml.asc"`, `rpm-index.py`,
		"repomd.xml must verify before the metadata it names is read")
	before(`rpm-index.py`, "createrepo_c --quiet", "the RPMs must be known from the signed metadata before indexing")
	if !strings.Contains(script, "--pkglist") || strings.Contains(script, "createrepo_c --update") ||
		strings.Contains(script, " --update ") {
		t.Error("createrepo_c must index the verified list (--pkglist), never reuse pulled metadata (--update)")
	}
	// gpg exits 0 on a revoked key's signature.
	if !strings.Contains(script, "REVKEYSIG") {
		t.Error("publish-repo.sh must refuse a signature by a revoked key")
	}
	// One key signs both suites, so a signature says nothing about which.
	before(`--decrypt "$dists/InRelease"`, `grep -qx "Suite: $SUITE"`,
		"a verified InRelease must be checked to be this suite's")
	if !strings.Contains(script, `grep -q '\.edge\.' "$WORK/rpm-known"`) {
		t.Error("publish-repo.sh must refuse stable RPM metadata that lists edge builds")
	}
}

// A pull that came back empty must not read as "nothing published yet": the
// suite would be re-signed with the new build alone.
func TestAMissingIndexIsRefusedUnlessReset(t *testing.T) {
	data, err := os.ReadFile("packaging/publish-repo.sh")
	if err != nil {
		t.Fatalf("read publish-repo.sh: %v", err)
	}
	script := string(data)
	for _, missing := range []string{`[ ! -f "$dists/InRelease" ]`, `[ ! -f "$repo/repodata/repomd.xml" ]`} {
		i := strings.Index(script, missing)
		if i < 0 {
			t.Errorf("publish-repo.sh does not check for %s", missing)
			continue
		}
		next := script[i:]
		if f, e := strings.Index(next, `fail "no `), strings.Index(next, "else"); f < 0 || f > e {
			t.Errorf("publish-repo.sh: a missing index (%s) must fail", missing)
		}
		if r := strings.LastIndex(script[:i], `if [ "$RESET" = "yes" ]`); r < 0 {
			t.Errorf("publish-repo.sh: only PKG_RESET_SUITE may publish over a missing index (%s)", missing)
		}
	}
}

// dnf names the key in its import prompt by the fingerprint of the key that
// signs, and the docs tell the operator to compare it with the published one:
// the signing key must be the primary, with no subkey picked out.
func TestThePrimarySigns(t *testing.T) {
	data, err := os.ReadFile("packaging/publish-repo.sh")
	if err != nil {
		t.Fatalf("read publish-repo.sh: %v", err)
	}
	script := string(data)
	if !strings.Contains(script, `--local-user "$SIGN_FPR!"`) || !strings.Contains(script, `_gpg_name $SIGN_FPR!`) {
		t.Error("publish-repo.sh must sign with the primary's fingerprint")
	}
	if strings.Contains(script, "ssb") {
		t.Error("publish-repo.sh must not pick a subkey to sign with")
	}
}

// The tarball is the manual install path for a distribution without apt or dnf:
// it has to carry everything a package would install.
func TestTarballCarriesTheUnitsAndTheDefaultConfig(t *testing.T) {
	_, files := goreleaserConfig(t)
	want := map[string]bool{
		"hexcovery-agent.service":    false,
		"hexcovery-agent-smart.conf": false,
		"config.yaml.default":        false,
		"LICENSE":                    false,
		"NOTICE":                     false,
		"THIRD_PARTY_NOTICES":        false,
	}
	for _, f := range files {
		name := f.Dst
		if name == "" {
			name = f.Src
		}
		name = name[strings.LastIndex(name, "/")+1:]
		if _, ok := want[name]; ok {
			want[name] = true
		}
	}
	for name, found := range want {
		if !found {
			t.Errorf("the tarball does not carry %s", name)
		}
	}
}
