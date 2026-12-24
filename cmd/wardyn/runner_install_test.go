// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package main

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/spf13/cobra"

	"github.com/cjohnstoniv/wardyn/internal/certbundle"
	"github.com/cjohnstoniv/wardyn/internal/cliprofile"
	"github.com/cjohnstoniv/wardyn/internal/federation"
	"github.com/cjohnstoniv/wardyn/internal/releasesig"
	"github.com/cjohnstoniv/wardyn/internal/releasesig/releasesigtest"
	"github.com/cjohnstoniv/wardyn/internal/types"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// installRig is setupRig with a signed release: the fake organisation serves <base>/v<version>/ with
// SHA256SUMS, its bundle and the runner, signed by a test Fulcio and a virtual Rekor, never the real ones.
type installRig struct {
	*setupRig
	signer *releasesigtest.Signer
}

func newInstallRig(t *testing.T) *installRig {
	r := &installRig{setupRig: newSetupRig(t), signer: releasesigtest.New(t)}
	oldTrust, oldArch := releaseTrust, setupGOARCH
	t.Cleanup(func() { releaseTrust, setupGOARCH = oldTrust, oldArch })
	releaseTrust = func() (root.TrustedMaterial, error) { return r.signer.TrustedMaterial(), nil }
	setupGOARCH = "amd64"
	return r
}

// publish serves version's release with runner as its linux/amd64 runner; edit changes what is served
// after signing, signedAs how SHA256SUMS is signed.
func (r *installRig) publish(version string, runner []byte, signedAs releasesigtest.Options, edit func(files map[string][]byte)) {
	sum := sha256.Sum256(runner)
	sums := []byte(hex.EncodeToString(sum[:]) + "  ./wardyn-runnerd-linux-amd64\n" + strings.Repeat("0", 64) + "  ./wardyn-runnerd-darwin-arm64\n")
	files := map[string][]byte{"SHA256SUMS": sums, "SHA256SUMS.sigstore.json": r.signer.Sign(sums, signedAs), "wardyn-runnerd-linux-amd64": runner}
	if edit != nil {
		edit(files)
	}
	for name, b := range files {
		r.assets["/release/v"+version+"/"+name] = b
	}
}

func releaseSigner(version string) releasesigtest.Options {
	return releasesigtest.Options{Identity: releasesig.Identity(version), Issuer: releasesig.Issuer, Repository: releasesig.Repository}
}

// fakeRunner is a wardyn-runnerd of version: --version says it (fails for ""), and setup does what wardyn-runnerd setup
// does to the binary (read itself first, as it may be .previous, keep the old one as .previous and rename
// itself into place), records the call and
// writes the status a started service would, connected unless starts is false.
func (r *installRig) fakeRunner(version string, starts bool) []byte {
	state := `{"state":"connected","pid":1,"since":"%s"}`
	if !starts {
		state = `{"state":"offline","pid":1,"since":"%s","last_error":"` + version + ` refused to start"}`
	}
	dst := installedRunnerd()
	return []byte(fmt.Sprintf(`#!/bin/sh
[ "$1" = --version ] && { [ -n "%[1]s" ] || exit 1; echo "wardyn-runnerd version %[1]s"; exit 0; }
case "%[1]s" in 0.9.*) case "$*" in *--org-ca-file*) echo "unknown flag: --org-ca-file" >&2; exit 1;; esac;; esac
echo "%[1]s $*" >> %[2]s/calls
if ! /usr/bin/cmp -s "$0" %[3]s; then
  /bin/cp "$0" %[3]s.tmp
  [ -f %[3]s ] && /bin/cp %[3]s %[3]s.p && /bin/mv %[3]s.p %[3]s.previous
  /bin/mv %[3]s.tmp %[3]s
fi
/bin/mkdir -p %[4]s
printf '%[5]s' "$(/bin/date -u +%%Y-%%m-%%dT%%H:%%M:%%SZ)" > %[4]s/status.json
`, version, r.rec, dst, r.stateDir(), state))
}

// installed puts runner in place as an earlier setup would have: the binary, the identity and the service's
// organisation.
func (r *installRig) installed(runner []byte) {
	r.t.Helper()
	id := fmt.Sprintf(`{"runner_id":%q,"key_fingerprint":"fp-1","org_url_sha256":%q}`, r.runnerID, federation.OrgURLSHA256(r.srv.URL))
	for path, body := range map[string]string{
		installedRunnerd():                                        string(runner),
		filepath.Join(r.stateDir(), "runner.json"):                id,
		filepath.Join(r.home, ".config", "wardyn", "runnerd.env"): "WARDYN_RUNNER_ORG_URL=" + r.srv.URL + "\n",
		r.unit(): "[Service]\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
			r.t.Fatal(err)
		}
	}
}

func (r *installRig) unit() string {
	return filepath.Join(r.home, ".config", "systemd", "user", "wardyn-runnerd.service")
}

func (r *installRig) cli(args ...string) (string, error) {
	r.t.Helper()
	root := rootCmd()
	var out strings.Builder
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetIn(strings.NewReader(""))
	root.SetArgs(append([]string{"runner"}, args...))
	err := root.Execute()
	return out.String(), err
}

func (r *installRig) installedIs(want []byte) bool {
	got, err := os.ReadFile(installedRunnerd())
	return err == nil && string(got) == string(want)
}

// A rerun of install on a computer with a runner upgrades it: verified, swapped, started.
func TestRunnerInstallRerunUpgrades(t *testing.T) {
	r := newInstallRig(t)
	old, next := r.fakeRunner("0.10.0", true), r.fakeRunner("0.10.1", true)
	r.installed(old)
	r.publish("0.10.1", next, releaseSigner("0.10.1"), nil)
	out, err := r.cli("install", "--version", "0.10.1")
	if err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	prev, _ := os.ReadFile(installedRunnerd() + ".previous")
	if !r.installedIs(next) || string(prev) != string(old) || !strings.Contains(out, fmt.Sprintf(copyUpgradeDone, "0.10.1")) {
		t.Fatalf("after the upgrade the runner is not v0.10.1 with v0.10.0 kept:\n%s", out)
	}
	if !strings.Contains(out, releasesig.Identity("0.10.1")) || r.record("calls") != "0.10.1 setup --org "+r.srv.URL+"\n" {
		t.Fatalf("output %q, calls %q", out, r.record("calls"))
	}
}

// A runner set up by a current wardyn-runnerd keeps its organisation and state directory in runnerd.json
// and has no runnerd.env: upgrade finds both there.
func TestRunnerUpgradeReadsRunnerdJSON(t *testing.T) {
	r := newInstallRig(t)
	old, next := r.fakeRunner("0.10.0", true), r.fakeRunner("0.10.1", true)
	r.installed(old)
	cfg := filepath.Join(r.home, ".config", "wardyn")
	if err := os.Remove(filepath.Join(cfg, "runnerd.env")); err != nil {
		t.Fatal(err)
	}
	custom := filepath.Join(r.home, "state")
	body := fmt.Sprintf(`{"org_url":%q,"state_dir":%q}`, r.srv.URL, custom)
	if err := os.WriteFile(filepath.Join(cfg, "runnerd.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := runnerStateDirs(); got[0] != custom {
		t.Fatalf("state directories %v do not start with runnerd.json's %s", got, custom)
	}
	r.publish("0.10.1", next, releaseSigner("0.10.1"), nil)
	out, err := r.cli("upgrade", "--version", "0.10.1")
	if err != nil || !r.installedIs(next) || r.record("calls") != "0.10.1 setup --org "+r.srv.URL+"\n" {
		t.Fatalf("upgrade: %v, calls %q\n%s", err, r.record("calls"), out)
	}
}

func TestRunnerUpgradeRollsBackAFailedStart(t *testing.T) {
	r := newInstallRig(t)
	old, broken := r.fakeRunner("0.10.0", true), r.fakeRunner("0.10.1", false)
	r.installed(old)
	r.publish("0.10.1", broken, releaseSigner("0.10.1"), nil)
	out, err := r.cli("upgrade", "--version", "0.10.1")
	if err == nil || !strings.Contains(err.Error(), "so the runner is back on 0.10.0") || !strings.Contains(err.Error(), "0.10.1 refused to start") {
		t.Fatalf("a runner that did not start: err = %v\n%s", err, out)
	}
	if !r.installedIs(old) {
		t.Fatalf("the previous runner was not put back:\n%s", out)
	}
	if calls := r.record("calls"); calls != "0.10.1 setup --org "+r.srv.URL+"\n0.10.0 setup --org "+r.srv.URL+"\n" {
		t.Fatalf("calls = %q, want the new setup then the previous one's", calls)
	}
	if _, serr := os.Stat(installedRunnerd() + ".rollback"); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("a rollback that worked left its copy behind (%v)", serr)
	}
}

// The rollback runs from a copy of .previous. An older runner's setup keeps the binary it replaces over
// .previous before it restores, so if that setup then fails, the copy is the only old runner left, and the
// restore line names it. A rollback that works leaves no copy.
func TestRunnerUpgradeRollbackRunsFromItsOwnCopy(t *testing.T) {
	r := newInstallRig(t)
	// This fake old setup overwrites .previous with the failed binary (as the fake does for every setup), then fails.
	old, broken := append(r.fakeRunner("0.10.0", true), "exit 1\n"...), r.fakeRunner("0.10.1", false)
	r.installed(old)
	r.publish("0.10.1", broken, releaseSigner("0.10.1"), nil)
	out, err := r.cli("upgrade", "--version", "0.10.1")
	rollbackCopy := installedRunnerd() + ".rollback"
	if err == nil || !strings.Contains(err.Error(), restoreLine("0.10.0", rollbackCopy, r.srv.URL)) {
		t.Fatalf("a rollback that failed: err = %v, want the restore line to name %s\n%s", err, rollbackCopy, out)
	}
	if got, rerr := os.ReadFile(rollbackCopy); rerr != nil || string(got) != string(old) {
		t.Fatalf("the rollback copy = %q (%v), want the old runner", got, rerr)
	}
	if st, serr := os.Stat(rollbackCopy); serr != nil || st.Mode().Perm()&0o100 == 0 {
		t.Fatalf("the rollback copy cannot run: %v %v", st, serr)
	}
	if got, _ := os.ReadFile(installedRunnerd() + ".previous"); string(got) != string(broken) {
		t.Fatalf(".previous = %q, want the failed binary the old setup kept over it, or the test proves nothing", got)
	}
}

// The rollback runs the previous binary, which may predate --org-ca-file (a 0.9 runner upgraded to 0.10 on
// an install with a stored organisation CA): it must get the flags that version has.
func TestRunnerUpgradeRollsBackAnOlderRunnerWithoutOrgCAFile(t *testing.T) {
	r := newInstallRig(t)
	old, broken := r.fakeRunner("0.9.8", true), r.fakeRunner("0.10.0", false)
	r.installed(old)
	r.publish("0.10.0", broken, releaseSigner("0.10.0"), nil)
	anchor, _, err := anchorFile(r.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(anchor), 0o700); err != nil {
		t.Fatal(err)
	}
	// The test server's own certificate: the download then trusts the stored anchor, as a real one would.
	if err := os.WriteFile(anchor, certbundle.Encode([]*x509.Certificate{r.srv.Certificate()}), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := r.cli("upgrade", "--version", "0.10.0")
	if err == nil || !strings.Contains(err.Error(), "so the runner is back on 0.9.8") {
		t.Fatalf("a runner that did not start: err = %v\n%s", err, out)
	}
	if !r.installedIs(old) {
		t.Fatalf("the previous runner was not put back:\n%s", out)
	}
	if calls := r.record("calls"); calls != "0.10.0 setup --org "+r.srv.URL+" --org-ca-file "+anchor+"\n0.9.8 setup --org "+r.srv.URL+"\n" {
		t.Fatalf("calls = %q, want the new setup with the anchor then the older one's without", calls)
	}
}

// A 0.9 runner keeps its trusted CA and image pin in the service's environment file, which the new setup
// moves into runnerd.json: the rollback puts the file back as it was, and removes runnerd.json, before the
// older setup, which reads only that file, runs.
func TestRunnerUpgradeRollbackPutsTheServiceFilesBack(t *testing.T) {
	r := newInstallRig(t)
	envFile := filepath.Join(r.home, ".config", "wardyn", "runnerd.env")
	config := filepath.Join(r.home, ".config", "wardyn", "runnerd.json")
	seen := filepath.Join(r.rec, "seen")
	// The older setup notes whether it finds the CA line; the new one migrates, then does not start.
	old := []byte(string(r.fakeRunner("0.9.8", true)) + fmt.Sprintf("grep -q '^WARDYN_TRUSTED_CA_FILE=' %s && echo saw-ca >> %s\n", envFile, seen))
	broken := []byte(string(r.fakeRunner("0.10.0", false)) +
		fmt.Sprintf("printf '{\"trusted_ca_file\":\"/etc/wardyn/run-ca.pem\"}' > %s && rm %s && echo migrated >> %s\n", config, envFile, seen))
	r.installed(old)
	env := "WARDYN_RUNNER_ORG_URL=" + r.srv.URL + "\nWARDYN_PROXY_IMAGE=registry.example/wardyn-proxy:pinned\nWARDYN_PROXY_IMAGE_PINNED=1\n" +
		"WARDYN_TRUSTED_CA_FILE=/etc/wardyn/run-ca.pem\n"
	if err := os.WriteFile(envFile, []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(envFile)
	if err != nil {
		t.Fatal(err)
	}
	r.publish("0.10.0", broken, releaseSigner("0.10.0"), nil)
	out, err := r.cli("upgrade", "--version", "0.10.0")
	if err == nil || !strings.Contains(err.Error(), "so the runner is back on 0.9.8") {
		t.Fatalf("a runner that did not start: err = %v\n%s", err, out)
	}
	if got := r.record("seen"); got != "migrated\nsaw-ca\n" {
		t.Fatalf("seen = %q, want the new setup to migrate and the older one to find the CA line", got)
	}
	got, err := os.ReadFile(envFile)
	if err != nil || string(got) != env || !strings.Contains(string(got), "\nWARDYN_TRUSTED_CA_FILE=/etc/wardyn/run-ca.pem\n") {
		t.Fatalf("environment file after the rollback = %q (%v), want %q", got, err, env)
	}
	if after, err := os.Stat(envFile); err != nil || after.Mode().Perm() != before.Mode().Perm() {
		t.Fatalf("environment file after the rollback: %v (%v), want mode %v", after, err, before.Mode().Perm())
	}
	if _, err := os.Stat(config); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("runnerd.json is there after the rollback (%v), but there was none before", err)
	}
}

// A development runnerd reports build metadata after a "+", which must not hide that it predates the flag;
// a release candidate of the first release that takes it keeps it.
func TestTakesOrgCAFileReadsTheReleaseCore(t *testing.T) {
	for v, want := range map[string]bool{
		"0.9.8":                 false,
		"0.9.8+abc123def-dirty": false,
		"0.9.9-rc.1":            false,
		"0.10.0":                true,
		"0.10.0-rc.1":           true,
		"0.10.0+abc":            true,
		"":                      false,
		"dev":                   false,
		"0.10":                  false,
	} {
		if got := takesOrgCAFile(v); got != want {
			t.Errorf("takesOrgCAFile(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestRunnerUpgradeAtTheSameVersionIsANoOp(t *testing.T) {
	r := newInstallRig(t)
	current := r.fakeRunner("0.10.1", true)
	r.installed(current)
	r.publish("0.10.1", current, releaseSigner("0.10.1"), nil)
	for _, verb := range []string{"upgrade", "install"} {
		out, err := r.cli(verb, "--version", "0.10.1")
		if err != nil || !strings.Contains(out, fmt.Sprintf(copyUpgradeCurrent, "0.10.1")) {
			t.Fatalf("%s at the installed version: %v\n%s", verb, err, out)
		}
	}
	if got := r.called("GET /release"); len(got) != 0 || r.record("calls") != "" {
		t.Fatalf("a no-op downloaded %v or ran setup %q", got, r.record("calls"))
	}
}

// A runner whose version cannot be read and whose bytes are already the release's keeps no new .previous,
// so a failed start must not put back an older .previous left by an earlier upgrade.
func TestRunnerUpgradeNeverRestoresAStalePrevious(t *testing.T) {
	r := newInstallRig(t)
	broken, stale := r.fakeRunner("", false), r.fakeRunner("0.9.0", true)
	r.installed(broken)
	if err := os.WriteFile(installedRunnerd()+".previous", stale, 0o700); err != nil {
		t.Fatal(err)
	}
	r.publish("0.10.1", broken, releaseSigner("0.10.1"), nil)
	out, err := r.cli("upgrade", "--version", "0.10.1")
	if err == nil || !strings.Contains(err.Error(), "kept no previous runner to put back") {
		t.Fatalf("err = %v\n%s", err, out)
	}
	if !r.installedIs(broken) || r.record("calls") != " setup --org "+r.srv.URL+"\n" {
		t.Fatalf("the stale v0.9.0 .previous was put back: calls %q\n%s", r.record("calls"), out)
	}
}

// The organisation's advertised mirror is held to https, as the flag and the managed preference are.
func TestRunnerUpgradeRefusesAPlainHTTPAdvertisedMirror(t *testing.T) {
	r := newInstallRig(t)
	old := r.fakeRunner("0.10.0", true)
	r.installed(old)
	r.advertised = "http://mirror.example"
	out, err := r.cli("upgrade", "--version", "0.10.1")
	if err == nil || !strings.Contains(err.Error(), "the organisation's advertised mirror (/healthz.cli_artifact_base)") {
		t.Fatalf("err = %v\n%s", err, out)
	}
	if got := r.called("GET /release"); len(got) != 0 || !r.installedIs(old) {
		t.Fatalf("downloaded %v from the organisation's own origin instead", got)
	}
}

// Every refusal leaves the installed runner alone and runs nothing.
func TestRunnerUpgradeRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		signedAs releasesigtest.Options
		edit     func(map[string][]byte)
		want     string
	}{
		"tampered SHA256SUMS": {releaseSigner("0.10.1"), func(f map[string][]byte) {
			f["SHA256SUMS"] = append([]byte(nil), f["SHA256SUMS"]...)
			f["SHA256SUMS"][0] ^= 1
		},
			releasesig.ErrSignature.Error()},
		"tampered asset":   {releaseSigner("0.10.1"), func(f map[string][]byte) { f["wardyn-runnerd-linux-amd64"] = []byte("#!/bin/sh\n") }, "but the signed SHA256SUMS lists"},
		"another version":  {releaseSigner("0.10.0"), nil, releasesig.ErrIdentity.Error()},
		"another workflow": {releasesigtest.Options{Identity: releasesig.Repository + "/.github/workflows/ci.yml@refs/tags/v0.10.1", Issuer: releasesig.Issuer, Repository: releasesig.Repository}, nil, releasesig.ErrIdentity.Error()},
		"another issuer":   {releasesigtest.Options{Identity: releasesig.Identity("0.10.1"), Issuer: "https://accounts.google.com", Repository: releasesig.Repository}, nil, releasesig.ErrIdentity.Error()},
		"missing bundle":   {releaseSigner("0.10.1"), func(f map[string][]byte) { delete(f, "SHA256SUMS.sigstore.json") }, "signature bundle missing: "},
		"asset missing on mirror": {releaseSigner("0.10.1"), func(f map[string][]byte) { delete(f, "wardyn-runnerd-linux-amd64") },
			"asset missing on mirror: "},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRig(t)
			old := r.fakeRunner("0.10.0", true)
			r.installed(old)
			r.publish("0.10.1", r.fakeRunner("0.10.1", true), tc.signedAs, tc.edit)
			out, err := r.cli("upgrade", "--version", "0.10.1")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q\n%s", err, tc.want, out)
			}
			if !r.installedIs(old) || r.record("calls") != "" {
				t.Fatalf("a refused release changed the runner or ran setup %q", r.record("calls"))
			}
		})
	}
}

// --artifact-base reaches cli.json only once the release it names has been verified: a refused one is not
// remembered, a verified one is.
func TestRunnerUpgradeSavesArtifactBaseOnlyOnceVerified(t *testing.T) {
	for name, tc := range map[string]struct {
		edit      func(map[string][]byte)
		wantSaved bool
	}{
		"tampered asset": {func(f map[string][]byte) { f["wardyn-runnerd-linux-amd64"] = []byte("#!/bin/sh\n") }, false},
		"verified":       {nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRig(t)
			r.installed(r.fakeRunner("0.10.0", true))
			r.publish("0.10.1", r.fakeRunner("0.10.1", true), releaseSigner("0.10.1"), tc.edit)
			base := r.srv.URL + "/release"
			out, err := r.cli("upgrade", "--version", "0.10.1", "--artifact-base", base)
			if (err == nil) != tc.wantSaved {
				t.Fatalf("upgrade: err = %v\n%s", err, out)
			}
			saved, _ := cliprofile.ReadArtifactBase(filepath.Join(r.home, ".config", "wardyn"))
			if want := map[bool]string{true: base, false: ""}[tc.wantSaved]; saved != want {
				t.Fatalf("saved artifact base = %q, want %q", saved, want)
			}
		})
	}
}

// install on a computer that already runs a runner is an upgrade, and says so when it was given the setup
// flags it does not use.
func TestRunnerInstallOnAnUpgradeNamesTheSetupFlagsItIgnores(t *testing.T) {
	r := newInstallRig(t)
	r.installed(r.fakeRunner("0.10.0", true))
	r.publish("0.10.1", r.fakeRunner("0.10.1", true), releaseSigner("0.10.1"), nil)
	out, err := r.cli("install", "--version", "0.10.1", "--pool", "team", "--name", "box")
	if err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	if want := fmt.Sprintf(copyUpgradeIgnores, "--pool, --name"); !strings.Contains(out, want) {
		t.Fatalf("output lacks %q:\n%s", want, out)
	}
}

// On a computer with no runner, install is setup with the signed release's runner.
func TestRunnerInstallSetsUpWithTheSignedRunner(t *testing.T) {
	r := newInstallRig(t)
	bin, _ := r.fakeRunnerd(r.binDir, 0)
	script, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	r.publish("0.10.1", script, releaseSigner("0.10.1"), nil)
	out, err := r.cli("install", "--url", r.srv.URL, "--token", "wdn_personal", "--version", "0.10.1")
	if err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	if r.mints != 1 || !r.claimed || !strings.Contains(r.record("argv"), "setup\n--org\n") || !strings.Contains(out, releasesig.Identity("0.10.1")) {
		t.Fatalf("mints=%d claimed=%v argv=%q\n%s", r.mints, r.claimed, r.record("argv"), out)
	}
}

// An install that stopped part way is finished by running it again, at the same version too: the service, then
// the claim. A runner that is set up, one started by hand included, is left alone.
func TestRunnerInstallFinishesASetupThatStopped(t *testing.T) {
	for name, tc := range map[string]struct {
		noService, noConfig, claimed, wantSetup bool
	}{
		"registered, no settings and no service": {noService: true, noConfig: true, wantSetup: true},
		"service started, not claimed":           {wantSetup: true},
		"set up and claimed":                     {claimed: true},
		"set up with --no-service":               {noService: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRig(t)
			bin := r.fakeRunner("0.10.1", true)
			r.installed(bin)
			r.claimed = tc.claimed
			for path, gone := range map[string]bool{r.unit(): tc.noService, filepath.Join(r.home, ".config", "wardyn", "runnerd.env"): tc.noConfig} {
				if gone {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				}
			}
			r.publish("0.10.1", bin, releaseSigner("0.10.1"), nil)
			if tc.noConfig {
				if _, err := r.cli("upgrade", "--version", "0.10.1"); err == nil || err.Error() != errUpgradeNotInstalled {
					t.Fatalf("upgrade of a setup that stopped: err = %v", err)
				}
			}
			out, err := r.cli("install", "--url", r.srv.URL, "--token", "wdn_personal", "--version", "0.10.1")
			if err != nil {
				t.Fatalf("install: %v\n%s", err, out)
			}
			if nothing := strings.Contains(out, fmt.Sprintf(copyUpgradeCurrent, "0.10.1")); nothing == tc.wantSetup {
				t.Fatalf("nothing to do = %v, want setup = %v\n%s", nothing, tc.wantSetup, out)
			}
			wantCalls := ""
			if tc.wantSetup {
				wantCalls = "0.10.1 setup --org " + r.srv.URL + "\n"
			}
			if r.record("calls") != wantCalls || r.claimed != (tc.claimed || tc.wantSetup) || r.mints != 0 {
				t.Fatalf("calls %q, claimed %v, mints %d\n%s", r.record("calls"), r.claimed, r.mints, out)
			}
		})
	}
}

// laptopPool gives the organisation the person's user pool Laptop, and returns the routes for a test to change.
func (r *installRig) laptopPool() (uuid.UUID, poolRoutes, map[string]any) {
	pool := uuid.New()
	routes := map[string]any{
		"GET /api/v1/me/runner-pools": sdk.RunnerPoolList{Pools: []sdk.RunnerPoolCatalogueEntry{
			{RunnerPoolChoice: sdk.RunnerPoolChoice{ID: pool, Name: "Laptop", Scope: sdk.RunnerPoolUser}}}},
		"GET /api/v1/runner-pools/" + pool.String():                                        sdk.RunnerPool{ID: pool, Name: "Laptop", Scope: sdk.RunnerPoolUser},
		"GET /api/v1/runner-pools/" + pool.String() + "/members":                           []sdk.RunnerPoolMemberView{},
		"GET /api/v1/me/runners":                                                           []sdk.RunnerView{{ID: r.runnerID, State: types.RunnerClaimed}},
		"PUT /api/v1/me/runner-pools/" + pool.String() + "/runners/" + r.runnerID.String(): sdk.RunnerPoolMember{PoolID: pool},
		"GET /api/v1/me/runner-pool-defaults":                                              sdk.RunnerPoolDefaults{},
		"PUT /api/v1/me/runner-pool-defaults":                                              sdk.RunnerPoolDefaults{},
	}
	pools := newPoolRoutes(r.t, routes)
	r.fallback = pools.Config.Handler
	return pool, pools, routes
}

// An install that stopped after wardyn-runnerd setup began is finished by the next one with the pool and default
// it was asked for, also when the inventory cannot be read and when the files left look like --no-service.
func TestRunnerInstallFinishesWithWhatItWasAskedFor(t *testing.T) {
	r := newInstallRig(t)
	bin := r.fakeRunner("0.10.1", true)
	r.installed(bin)
	r.publish("0.10.1", bin, releaseSigner("0.10.1"), nil)
	pool, pools, _ := r.laptopPool()
	install := []string{"install", "--url", r.srv.URL, "--token", "wdn_personal", "--version", "0.10.1"}

	r.claimStatus = http.StatusForbidden
	if out, err := r.cli(append(install, "--pool", "Laptop", "--default")...); err == nil {
		t.Fatalf("an install whose claim was refused succeeded:\n%s", out)
	}
	r.readStatus = http.StatusInternalServerError
	if out, err := r.cli(install...); err == nil || !strings.Contains(err.Error(), "the claim is left") {
		t.Fatalf("a retry that could not read the runner: err = %v\n%s", err, out)
	}
	if err := os.Remove(r.unit()); err != nil { // settings and no service file, as --no-service leaves
		t.Fatal(err)
	}
	if _, err := r.cli("upgrade", "--version", "0.10.1"); err == nil || err.Error() != errUpgradeUnfinished {
		t.Fatalf("upgrade of an unfinished install: err = %v", err)
	}
	r.claimStatus, r.readStatus = 0, 0
	out, err := r.cli(install...)
	if err != nil || !r.claimed || r.mints != 0 {
		t.Fatalf("the retry: %v, claimed %v, mints %d\n%s", err, r.claimed, r.mints, out)
	}
	if !pools.sent(http.MethodPut, "/api/v1/me/runner-pools/"+pool.String()+"/runners/"+r.runnerID.String()) || !pools.sent(http.MethodPut, "/api/v1/me/runner-pool-defaults") {
		t.Fatalf("the retry dropped the pool or the default the first install was asked for:\n%s", out)
	}
	if calls := strings.Count(r.record("calls"), "setup --org"); calls != 3 {
		t.Fatalf("wardyn-runnerd setup ran %d times, want one for each install", calls)
	}
	if out, err := r.cli(install...); err != nil || !strings.Contains(out, fmt.Sprintf(copyUpgradeCurrent, "0.10.1")) {
		t.Fatalf("an install after the finished one: %v\n%s", err, out)
	}
}

// An install whose runner did not connect is not finished: each retry waits for the connection again, and does
// not set the default again over one chosen in between. A runner that connected since has finished it, so the next
// install or upgrade sets nothing up again.
func TestRunnerInstallRetryWaitsForTheConnection(t *testing.T) {
	for _, next := range []string{"install", "upgrade"} {
		t.Run("then "+next, func(t *testing.T) { testInstallRetryWaits(t, next) })
	}
}

func testInstallRetryWaits(t *testing.T, next string) {
	r := newInstallRig(t)
	bin := r.fakeRunner("0.10.1", true)
	r.installed(bin)
	r.publish("0.10.1", bin, releaseSigner("0.10.1"), nil)
	_, pools, _ := r.laptopPool()
	r.online = false
	install := []string{"install", "--url", r.srv.URL, "--token", "wdn_personal", "--version", "0.10.1"}
	for _, args := range [][]string{append(install, "--pool", "Laptop", "--default"), install} {
		if out, err := r.cli(args...); err == nil || !strings.Contains(err.Error(), fmt.Sprintf(errSetupNotConnected, setupConnectWait)) || !r.claimed {
			t.Fatalf("install with the runner offline: err = %v, claimed %v\n%s", err, r.claimed, out)
		}
	}
	r.online = true
	out, err := r.cli(append([]string{next}, install[1:]...)...)
	if err != nil || !strings.Contains(out, fmt.Sprintf(copyUpgradeCurrent, "0.10.1")) || strings.Contains(out, copyUpgradeUnfinished) {
		t.Fatalf("%s with the runner online: %v\n%s", next, err, out)
	}
	if calls := strings.Count(r.record("calls"), "setup --org"); calls != 2 {
		t.Errorf("wardyn-runnerd setup ran %d times, want one for each install that failed", calls)
	}
	defaults := 0
	for _, q := range pools.reqs {
		if q.method == http.MethodPut && q.path == "/api/v1/me/runner-pool-defaults" {
			defaults++
		}
	}
	if defaults != 1 || r.mints != 0 {
		t.Errorf("the default was set %d times and %d tokens minted, want 1 and 0", defaults, r.mints)
	}
	dir, err := cliprofile.Dir()
	if err != nil {
		t.Fatal(err)
	}
	if p, err := cliprofile.ReadPendingSetup(dir); err != nil || p != nil {
		t.Errorf("after the runner connected the setup is still unfinished: %+v, %v", p, err)
	}
}

// A claim no install can finish leaves upgrade working, and says what is unfinished; install still fails.
func TestRunnerUpgradeWorksWhileTheClaimIsRefused(t *testing.T) {
	r := newInstallRig(t)
	bin, next := r.fakeRunner("0.10.1", true), r.fakeRunner("0.10.2", true)
	r.installed(bin)
	r.publish("0.10.1", bin, releaseSigner("0.10.1"), nil)
	r.publish("0.10.2", next, releaseSigner("0.10.2"), nil)
	r.claimStatus = http.StatusForbidden
	install := []string{"install", "--url", r.srv.URL, "--token", "wdn_personal", "--version", "0.10.1"}
	if out, err := r.cli(install...); err == nil || !strings.Contains(err.Error(), "cannot be claimed") {
		t.Fatalf("an install whose claim is refused: err = %v\n%s", err, out)
	}
	out, err := r.cli("upgrade", "--version", "0.10.2")
	if err != nil || !r.installedIs(next) || !strings.Contains(out, copyUpgradeUnfinished) {
		t.Fatalf("upgrade: %v\n%s", err, out)
	}
	install[len(install)-1] = "0.10.2"
	if out, err := r.cli(install...); err == nil || !strings.Contains(err.Error(), "cannot be claimed") {
		t.Fatalf("the install again: err = %v\n%s", err, out)
	}
}

// When the default fails during an install, the error's way out is the install again, and after it upgrade works.
func TestRunnerInstallDefaultFailureIsFinishedByInstall(t *testing.T) {
	r := newInstallRig(t)
	bin := r.fakeRunner("0.10.1", true)
	r.installed(bin)
	r.publish("0.10.1", bin, releaseSigner("0.10.1"), nil)
	_, _, routes := r.laptopPool()
	const put = "PUT /api/v1/me/runner-pool-defaults"
	works := routes[put]
	routes[put] = poolRefusal{"not now"}
	install := []string{"install", "--url", r.srv.URL, "--token", "wdn_personal", "--version", "0.10.1", "--pool", "Laptop", "--default"}
	if out, err := r.cli(install...); err == nil || !strings.Contains(err.Error(), "making that pool your default failed") ||
		!strings.Contains(err.Error(), "run this command again to finish") || strings.Contains(err.Error(), "pool default set") {
		t.Fatalf("a default that failed: err = %v\n%s", err, out)
	}
	routes[put] = works
	if out, err := r.cli(install...); err != nil {
		t.Fatalf("the install again: %v\n%s", err, out)
	}
	if out, err := r.cli("upgrade", "--version", "0.10.1"); err != nil || !strings.Contains(out, fmt.Sprintf(copyUpgradeCurrent, "0.10.1")) {
		t.Fatalf("upgrade after it: %v\n%s", err, out)
	}
}

// The unfinished setup's choices stand in only for flags not given now, and only at its own organisation.
func TestResumeSetupTakesOnlyTheChoicesNotGiven(t *testing.T) {
	r := newSetupRig(t)
	dir, err := cliprofile.Dir()
	if err != nil {
		t.Fatal(err)
	}
	if err := cliprofile.WritePendingSetup(dir, cliprofile.PendingSetup{Org: r.srv.URL, Pool: "Laptop", Default: true}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		url, pool string
		args      []string
		def       bool
	}{
		{url: r.srv.URL, pool: "Laptop", def: true},
		{url: r.srv.URL, args: []string{"--pool", "Other"}, pool: "Other", def: true},
		{url: r.srv.URL, args: []string{"--default=false"}, pool: "Laptop"},
		{url: r.srv.URL, args: []string{"--pool", ""}},
		{url: "https://other.example"},
	} {
		var f runnerSetupFlags
		cmd := &cobra.Command{}
		cmd.SetOut(io.Discard)
		cmd.Flags().StringVar(&f.pool, "pool", "", "")
		cmd.Flags().BoolVar(&f.makeDefault, "default", false, "")
		if err := cmd.ParseFlags(tc.args); err != nil {
			t.Fatal(err)
		}
		pending, err := resumeSetup(cmd, func() *sdk.Client { return &sdk.Client{BaseURL: tc.url} }, &f)
		if err != nil || !pending || f.pool != tc.pool || f.makeDefault != tc.def {
			t.Errorf("%s %v: pending %v, pool %q, default %v, %v; want pool %q, default %v", tc.url, tc.args, pending, f.pool, f.makeDefault, err, tc.pool, tc.def)
		}
	}
}

// A claimed runner in no pool is unfinished only when the install names a pool; without a sign-in nothing is asked.
func TestRunnerUnplacedReadsTheClaimAndThePool(t *testing.T) {
	r := newInstallRig(t)
	r.installed(r.fakeRunner("0.10.1", true))
	r.claimed = true
	c := &sdk.Client{BaseURL: r.srv.URL, Token: "wdn_personal"}
	if ctx := context.Background(); !runnerUnplaced(ctx, c, r.runnerID, "Laptop") || runnerUnplaced(ctx, c, r.runnerID, "") {
		t.Fatal("a claimed runner in no pool is unfinished exactly when a pool is asked for")
	}
	if runnerUnplaced(context.Background(), &sdk.Client{BaseURL: r.srv.URL}, r.runnerID, "Laptop") {
		t.Fatal("a runner was read with no credential")
	}
}

func TestRunnerOfferLine(t *testing.T) {
	r := newInstallRig(t)
	if got := runnerOfferLine(context.Background(), r.srv.URL, "0.10.1"); got != "" {
		t.Fatalf("no runner installed, yet %q", got)
	}
	r.installed(r.fakeRunner("0.10.0", true))
	if got, want := runnerOfferLine(context.Background(), r.srv.URL, "0.10.1+abc1234"), fmt.Sprintf(copyNoticeRunnerOlder, "0.10.0", "0.10.1", "0.10.1"); got != want {
		t.Fatalf("offer = %q, want %q", got, want)
	}
	if got := runnerOfferLine(context.Background(), r.srv.URL, "0.10.0"); got != "" {
		t.Fatalf("a current runner was offered an upgrade: %q", got)
	}
	if got := runnerOfferLine(context.Background(), "https://other.example", "0.10.1"); got != "" {
		t.Fatalf("another organisation's version was offered: %q", got)
	}
}

// A runner set up with --no-service is refused before anything is downloaded: setup would install a service.
func TestRunnerUpgradeRefusesARunnerStartedByHand(t *testing.T) {
	r := newInstallRig(t)
	old, next := r.fakeRunner("0.10.0", true), r.fakeRunner("0.10.1", true)
	r.installed(old)
	if err := os.Remove(r.unit()); err != nil {
		t.Fatal(err)
	}
	r.publish("0.10.1", next, releaseSigner("0.10.1"), nil)
	out, err := r.cli("upgrade", "--version", "0.10.1")
	if err == nil || err.Error() != fmt.Sprintf(errUpgradeByHand, "0.10.1", r.srv.URL) {
		t.Fatalf("err = %v\n%s", err, out)
	}
	if !r.installedIs(old) || strings.Contains(out, "Verified") {
		t.Fatalf("the refused upgrade still acted:\n%s", out)
	}
}

// A .previous that cannot be examined (a link that loops answers ELOOP, not "no such file") is not "none
// before": the upgrade is refused with the runner as it was, not run on a guess.
func TestRunnerUpgradeRefusesAPreviousItCannotExamine(t *testing.T) {
	r := newInstallRig(t)
	old, next := r.fakeRunner("0.10.0", true), r.fakeRunner("0.10.1", true)
	r.installed(old)
	prev := installedRunnerd() + ".previous"
	if err := os.Symlink(prev, prev); err != nil {
		t.Fatal(err)
	}
	r.publish("0.10.1", next, releaseSigner("0.10.1"), nil)
	out, err := r.cli("upgrade", "--version", "0.10.1")
	if err == nil || !strings.Contains(err.Error(), "could not check for a previous runner") {
		t.Fatalf("err = %v\n%s", err, out)
	}
	if got := r.called("GET /release"); len(got) != 0 || strings.Contains(out, "Replacing the runner") || !r.installedIs(old) || r.record("calls") != "" {
		t.Fatalf("the upgrade went on past a .previous it could not examine: downloaded %v, calls %q\n%s", got, r.record("calls"), out)
	}
}

// A Mac whose setup installed wardyn-macvm beside the runner is told the upgrade left it behind; a Mac with
// the runner alone, and any other OS, are not.
func TestNoteMacVMHelper(t *testing.T) {
	oldGOOS := setupGOOS
	t.Cleanup(func() { setupGOOS = oldGOOS })
	dir := t.TempDir()
	installed := filepath.Join(dir, "wardyn-runnerd")
	note := func(goos string) string {
		setupGOOS = goos
		var out strings.Builder
		noteMacVMHelper(&out, installed, "0.10.1", "https://org.example")
		return out.String()
	}
	want := fmt.Sprintf(copyUpgradeMacVM+"\n", "0.10.1", "https://org.example")
	if got := note("darwin"); got != "" {
		t.Fatalf("no helper beside the runner, but darwin printed %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "wardyn-macvm"), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := note("darwin"); got != want {
		t.Fatalf("darwin with a helper printed %q, want %q", got, want)
	}
	if got := note("linux"); got != "" {
		t.Fatalf("linux printed %q", got)
	}
}
