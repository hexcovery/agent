package deploy

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// install.sh is the customer's first contact with Hexcovery and it runs as
// root, from a pipe, on a machine we will never see. shellcheck keeps it
// correct; these tests keep the properties that a correct-looking rewrite
// could still drop.

func installer(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatalf("read install.sh: %v", err)
	}
	return string(data)
}

// VERSION reaches a package spec, so it is validated — but every value the
// installer ever accepted must still be accepted: scripts out there pass
// `latest`. The case block is run as it is, under sh.
func TestInstallerAcceptsEveryDocumentedVersion(t *testing.T) {
	sh := installer(t)
	start := strings.Index(sh, `case "${VERSION:-}" in`)
	if start < 0 {
		t.Fatal("install.sh: no VERSION validation block")
	}
	end := strings.Index(sh[start:], "esac")
	if end < 0 {
		t.Fatal("install.sh: VERSION validation block has no esac")
	}
	block := sh[start : start+end+len("esac")]
	for version, want := range map[string]string{
		"":       "ok:",
		"latest": "ok:",
		"edge":   "ok:edge",
		"1.2.3":  "ok:1.2.3",
		"1.2.x":  "fail",
		"1.2.":   "fail",
		"../x":   "fail",
	} {
		script := "fail() { echo fail; exit 0; }\nVERSION='" + version + "'\n" + block + "\necho \"ok:${VERSION:-}\"\n"
		out, err := exec.Command("sh", "-c", script).Output()
		if err != nil {
			t.Fatalf("VERSION=%q: %v", version, err)
		}
		if got := strings.TrimSpace(string(out)); !strings.HasPrefix(got, want) || (want == "ok:" && got != "ok:") {
			t.Errorf("VERSION=%q: got %q, want %q", version, got, want)
		}
	}
}

// Every download must be pinned to https. `curl -L` follows redirects, and a
// redirect to http:// would put the binary we are about to run as root on the
// wire in clear — where anyone on the path can rewrite it.
func TestInstallerDownloadsOverHTTPSOnly(t *testing.T) {
	for _, line := range strings.Split(installer(t), "\n") {
		trimmed := strings.TrimSpace(line)
		// `echo` lines quote the install command back at the operator; only an
		// actual invocation has to carry the pins.
		if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "echo ") || !strings.Contains(trimmed, "curl ") {
			continue
		}
		if !strings.Contains(trimmed, "--proto '=https'") || !strings.Contains(trimmed, "--proto-redir '=https'") {
			t.Errorf("curl without the https pins: %s", trimmed)
		}
	}
}

// The API-key prompt turns terminal echo off. If the script dies between
// `stty -echo` and `stty echo` — a Ctrl-C, a failed read — the operator is
// left with a terminal that types invisibly and no idea why, so restoring it
// belongs in the trap, not only on the happy path.
func TestInstallerRestoresTerminalEcho(t *testing.T) {
	sh := installer(t)

	trap := findLine(sh, "trap ")
	if trap == "" {
		t.Fatal("no EXIT trap in install.sh")
	}
	if !strings.Contains(trap, "stty echo") {
		t.Errorf("the trap does not restore terminal echo: %s", trap)
	}
	// Redirections are applied left to right. With `</dev/tty` first, a host
	// with no controlling terminal — every unattended install — gets "cannot
	// open /dev/tty" printed after the success line, which reads like a
	// failure. Silencing stderr first is what makes the fallback quiet.
	if strings.Index(trap, "2>/dev/null") > strings.Index(trap, "</dev/tty") {
		t.Errorf("the trap opens /dev/tty before silencing stderr, so it prints an error on every unattended install: %s", trap)
	}
}

// The key is written verbatim into the systemd EnvironmentFile, one
// KEY=value per line. A value carrying a newline would inject further lines
// into that file, so it is checked before it is written — the same treatment
// the other three inputs already get.
func TestInstallerValidatesTheAPIKey(t *testing.T) {
	sh := installer(t)

	keyCheck := strings.Index(sh, `*[!A-Za-z0-9._-]*) fail "HEXCOVERY_API_KEY`)
	if keyCheck < 0 {
		t.Fatal("the API key reaches the environment file without a charset check")
	}
	envWrite := strings.Index(sh, "printf 'HEXCOVERY_API_KEY=%s\\n'")
	if envWrite < 0 {
		t.Fatal("the API key is no longer written with printf — this test needs updating")
	}
	if keyCheck > envWrite {
		t.Error("the API key is validated after it has already been written")
	}
}

// A download that fails must say which file and from where — "download failed"
// alone sends them to support. VERSION is not among the causes: it selects a
// package, which the package manager reports on, never a download of ours.
func TestInstallerDownloadFailureNamesTheSource(t *testing.T) {
	fetch := findLine(installer(t), `fail "download failed`)
	if fetch == "" {
		t.Fatal("no download failure message found")
	}
	for _, want := range []string{"$1", "${DOWNLOAD}/$1"} {
		if !strings.Contains(fetch, want) {
			t.Errorf("the download failure message does not mention %s: %s", want, fetch)
		}
	}
}

// Turning SMART on installs a drop-in over the base unit. Two properties have
// to hold together: the base unit is never rewritten (its sandbox is the
// default posture for every host that did not ask for disk health), and the
// drop-in lands under the .d directory systemd reads.
func TestInstallerAddsSmartAsADropIn(t *testing.T) {
	sh := installer(t)

	if !strings.Contains(sh, "/etc/systemd/system/hexcovery-agent.service.d") {
		t.Error("the SMART opt-in does not install a drop-in directory")
	}
	if !strings.Contains(sh, "hexcovery-agent-smart.conf") {
		t.Error("the SMART drop-in artifact is never fetched")
	}
}

// SMART grants root-equivalent capabilities: only a clear yes turns it on, and
// anything unclear stops before the installer changes the host.
func TestInstallerTurnsSmartOnOnlyWhenAsked(t *testing.T) {
	sh := installer(t)
	start := strings.Index(sh, `case "${HEXCOVERY_ENABLE_SMART:-}" in`)
	if start < 0 {
		t.Fatal("install.sh: no HEXCOVERY_ENABLE_SMART validation block")
	}
	end := strings.Index(sh[start:], "esac")
	if end < 0 {
		t.Fatal("install.sh: HEXCOVERY_ENABLE_SMART validation block has no esac")
	}
	block := sh[start : start+end+len("esac")]
	for value, want := range map[string]string{
		"": "smart=0", "0": "smart=0", "false": "smart=0",
		"1": "smart=1", "true": "smart=1",
		"maybe": "fail",
	} {
		script := "fail() { echo fail; exit 0; }\nHEXCOVERY_ENABLE_SMART='" + value + "'\n" + block + "\necho \"smart=$smart\"\n"
		out, err := exec.Command("sh", "-c", script).Output()
		if err != nil {
			t.Fatalf("HEXCOVERY_ENABLE_SMART=%q: %v", value, err)
		}
		if got := strings.TrimSpace(string(out)); got != want {
			t.Errorf("HEXCOVERY_ENABLE_SMART=%q: got %q, want %q", value, got, want)
		}
	}
	if start > strings.Index(sh, "\n  detect_elevation\n") {
		t.Error("HEXCOVERY_ENABLE_SMART is validated after the installer has started acting")
	}
}

// The installer is a convenience over the signed repository, not a second way
// to put a binary on a host: it must never download one itself, and every
// repository it configures must have its signatures checked.
func TestInstallerInstallsOnlyFromTheSignedRepository(t *testing.T) {
	sh := installer(t)

	for _, gone := range []string{".tar.gz", "checksums.txt", "/usr/local/bin"} {
		if strings.Contains(sh, gone) {
			t.Errorf("install.sh still handles %s — binaries come from the package repository only", gone)
		}
	}
	for _, want := range []string{
		"Signed-By: /etc/apt/keyrings/hexcovery.asc",
		"gpgcheck=1",
		"repo_gpgcheck=1",
		"fetch agent/gpg.key",
		`DOWNLOAD="https://download.hexcovery.com"`,
	} {
		if !strings.Contains(sh, want) {
			t.Errorf("install.sh does not configure the signed repository with %q", want)
		}
	}
}

// A host with neither apt nor dnf cannot use the repository; the installer
// must say so and point at the manual path rather than improvise one.
func TestInstallerRefusesWithoutAPackageManager(t *testing.T) {
	line := findLine(installer(t), "neither apt nor dnf")
	if line == "" {
		t.Fatal("install.sh does not refuse a distribution without apt or dnf")
	}
	if !strings.Contains(line, "TARBALL_DOCS") {
		t.Errorf("the refusal does not point at the tarball docs: %s", line)
	}
}

// The whole point of elevating inside the script: sudo copies its argv into
// the journal, and this agent collects the journal by default — so a key handed
// to sudo lands in the customer's own `logs`. Nothing carrying the key may cross
// `as_root`, and that is a property a future edit can silently break.
func TestInstallerNeverPassesTheKeyThroughTheElevator(t *testing.T) {
	for _, line := range strings.Split(installer(t), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") || !strings.Contains(trimmed, "as_root ") {
			continue
		}
		// The value is what must not cross: its expansion, in either spelling.
		// The variable's name in a pattern (probing the file for a key) is not it.
		if strings.Contains(trimmed, "$HEXCOVERY_API_KEY") || strings.Contains(trimmed, "${HEXCOVERY_API_KEY") {
			t.Errorf("the API key crosses the elevator, so it reaches the authentication log: %s", trimmed)
		}
	}
}

// `/etc/hexcovery-agent` is 0750 root:hexcovery-agent: an unprivileged read of
// anything inside it answers "absent" for a file that is there. Asking that
// question without elevation makes every upgrade take the fresh-install branch
// and overwrite the operator's key.
func TestInstallerProbesTheConfigDirAsRoot(t *testing.T) {
	for _, line := range strings.Split(installer(t), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") || !strings.Contains(trimmed, `"$CONF_DIR/`) {
			continue
		}
		if strings.Contains(trimmed, "[ -f ") || strings.Contains(trimmed, "[ -e ") {
			t.Errorf("existence inside CONF_DIR is tested without elevation: %s", trimmed)
		}
	}
	if !strings.Contains(installer(t), `as_root grep -qs '^HEXCOVERY_API_KEY=.' "$CONF_DIR/environment"`) {
		t.Error("nothing probes the environment file for a key as root")
	}
}

// The script is served over the wire and read by `sh` as it arrives. A
// connection cut halfway through a top-level script executes the half that
// made it; wrapped in a function invoked on the last line, a truncated copy
// defines something and does nothing.
func TestInstallerOnlyActsFromMain(t *testing.T) {
	sh := installer(t)

	if !strings.Contains(sh, "\nmain() {\n") {
		t.Error("install.sh does not wrap its work in main()")
	}
	if !strings.HasSuffix(strings.TrimSpace(sh), "\nmain \"$@\"") {
		t.Error("install.sh does not end by invoking main — a truncated download would run half of it")
	}
}

// Requiring root is what forced the key through sudo in the first place. The
// script elevates itself instead, with doas where there is no sudo.
func TestInstallerElevatesItself(t *testing.T) {
	sh := installer(t)

	if strings.Contains(sh, "must run as root") {
		t.Error("install.sh still refuses to run unprivileged, which forces the key through sudo's argv")
	}
	for _, want := range []string{"as_root()", "doas"} {
		if !strings.Contains(sh, want) {
			t.Errorf("the elevation path is missing %q", want)
		}
	}
}

// Telling people to stop using `sudo HEXCOVERY_API_KEY=… sh` does not remove it
// from the scripts they already have, and by the time the installer runs the
// key is already logged — so the one useful thing left is to say so and name
// the remedy. It has to be read from the parent's argv: SUDO_COMMAND carries
// the resolved command and its arguments only, never the VAR=value words that
// sudo consumed, so a test against it can never fire.
func TestInstallerDetectsTheKeyInTheParentArgv(t *testing.T) {
	sh := installer(t)

	if !strings.Contains(sh, "/proc/$PPID/cmdline") {
		t.Error("nothing inspects the parent's argv, so the retired form goes unreported")
	}
	for _, line := range strings.Split(sh, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue // the comment explaining why SUDO_COMMAND is unusable
		}
		if strings.Contains(trimmed, "SUDO_COMMAND") {
			t.Errorf("SUDO_COMMAND never holds the VAR=value words, so this can never fire: %s", trimmed)
		}
	}
}

// Downloads are unprivileged and land in the temp directory; installation is a
// separate, privileged step. Fetching straight into /etc both needs root for
// the download and reports a permission failure as "download failed".
func TestInstallerDownloadsOnlyIntoTheTempDir(t *testing.T) {
	for _, line := range strings.Split(installer(t), "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "fetch ") {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) != 3 {
			t.Errorf("unexpected fetch call, this test needs updating: %s", trimmed)
			continue
		}
		if !strings.HasPrefix(fields[2], `"$TMP/`) {
			t.Errorf("fetch writes outside the temp directory: %s", trimmed)
		}
	}
}

// Mode and ownership are stated by the command that places the file, not
// inherited from whatever umask sudoers imposes. `tee` is what a rewrite
// naturally reaches for and is exactly what must not come back: it puts the
// destination in root's argv and the content on root's stdin, one elevation per
// file, with the permissions decided afterwards.
func TestInstallerPlacesConfigFilesWithInstall(t *testing.T) {
	sh := installer(t)

	if strings.Contains(sh, "tee ") {
		t.Error("a config file is written through tee instead of install(1)")
	}
	want := `install -m 0640 -o root -g hexcovery-agent "$TMP/environment" "$CONF_DIR/environment"`
	if !strings.Contains(sh, want) {
		t.Errorf("the installer does not place the environment file with %q", want)
	}
	// config.yaml is created by the package and is the operator's from then on.
	if strings.Contains(sh, `"$CONF_DIR/config.yaml"`) && !strings.Contains(sh, "smart:") {
		t.Error("the installer writes config.yaml for something other than the SMART opt-in")
	}
}

func findLine(s, prefix string) string {
	for _, line := range strings.Split(s, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.Contains(trimmed, prefix) {
			return trimmed
		}
	}
	return ""
}
