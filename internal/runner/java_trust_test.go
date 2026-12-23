// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package runner_test

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"log/slog"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/javatrust"
	"github.com/cjohnstoniv/wardyn/internal/runner"
)

const (
	fpA = "AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA"
	fpB = "BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB"
	fpC = "CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC"
	fpD = "DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD"
)

func testPEM(t *testing.T, n int) (string, []*x509.Certificate) {
	t.Helper()
	var out []byte
	var certs []*x509.Certificate
	for i := 0; i < n; i++ {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tpl := &x509.Certificate{
			SerialNumber: big.NewInt(int64(i + 1)), Subject: pkix.Name{CommonName: fmt.Sprintf("ca-%d", i)},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		}
		der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
		if err != nil {
			t.Fatal(err)
		}
		c, _ := x509.ParseCertificate(der)
		certs = append(certs, c)
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	}
	return string(out), certs
}

func TestSetSandboxJavaTrust_DerivesFromPEM(t *testing.T) {
	pemText, certs := testPEM(t, 2)
	env := map[string]string{"WARDYN_MITM_CA_PEM": pemText}
	runner.SetSandboxJavaTrust(env)
	want, err := javatrust.Encode(certs)
	if err != nil {
		t.Fatal(err)
	}
	got, err := base64.StdEncoding.DecodeString(env[runner.JavaTrustEnv])
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("WARDYN_MITM_CA_P12 does not decode to Encode(ParseCertsPEM(pem)): %v", err)
	}
	if env[runner.JavaTrustSumsEnv] != javatrust.Fingerprints(certs) {
		t.Errorf("sums = %q", env[runner.JavaTrustSumsEnv])
	}
}

func TestSetSandboxJavaTrust_NoPEMRemovesKey(t *testing.T) {
	env := map[string]string{runner.JavaTrustEnv: "x", runner.JavaTrustSumsEnv: "y"}
	runner.SetSandboxJavaTrust(env)
	if len(env) != 0 {
		t.Fatalf("env = %v, want both keys gone", env)
	}
}

func captureWarn(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func TestSetSandboxJavaTrust_BadPEMRemovesKey(t *testing.T) {
	buf := captureWarn(t)
	env := map[string]string{"WARDYN_MITM_CA_PEM": "not a pem", runner.JavaTrustEnv: "x", runner.JavaTrustSumsEnv: "y"}
	runner.SetSandboxJavaTrust(env)
	if len(env) != 1 || strings.Count(buf.String(), "level=WARN") != 1 {
		t.Fatalf("env = %v, log %q; want both keys gone and one Warn", env, buf)
	}
}

func TestSetSandboxJavaTrust_OversizeRemovesKeyAndWarns(t *testing.T) {
	buf := captureWarn(t)
	pemText, _ := testPEM(t, 450)
	env := map[string]string{"WARDYN_MITM_CA_PEM": pemText, runner.JavaTrustEnv: "x", runner.JavaTrustSumsEnv: "y"}
	runner.SetSandboxJavaTrust(env)
	if _, ok := env[runner.JavaTrustEnv]; ok || strings.Count(buf.String(), "level=WARN") != 1 {
		t.Fatalf("P12 kept or log %q; want it gone and one Warn", buf)
	}
}

func TestSetSandboxJavaTrust_DropsJavaBoot(t *testing.T) {
	pemText, _ := testPEM(t, 1)
	for _, off := range []string{"", "off"} {
		env := map[string]string{"WARDYN_MITM_CA_PEM": pemText, runner.JavaBootEnv: "abc", runner.JavaTrustOffEnv: off}
		runner.SetSandboxJavaTrust(env)
		if _, ok := env[runner.JavaBootEnv]; ok {
			t.Errorf("marker %q: WARDYN_JAVA_BOOT survived", off)
		}
	}
}

func TestSetSandboxJavaTrust_OffMarkerRemovesKeys(t *testing.T) {
	pemText, _ := testPEM(t, 1)
	env := map[string]string{"WARDYN_MITM_CA_PEM": pemText, runner.JavaTrustOffEnv: "off", runner.JavaTrustEnv: "x", runner.JavaTrustSumsEnv: "y"}
	runner.SetSandboxJavaTrust(env)
	if env[runner.JavaTrustEnv] != "" || env[runner.JavaTrustSumsEnv] != "" {
		t.Fatalf("keys kept with the switch off: %v", env)
	}
	runner.SetSandboxJavaTrust(map[string]string{"WARDYN_MITM_CA_PEM": pemText})
}

func TestInstallSandboxTrustedCA_RefreshesJavaTrust(t *testing.T) {
	runPEM, runCerts := testPEM(t, 1)
	corpPEM, corpCerts := testPEM(t, 1)
	env := map[string]string{"WARDYN_MITM_CA_PEM": runPEM}
	runner.SetSandboxJavaTrust(env)
	before := env[runner.JavaTrustEnv]
	runner.InstallSandboxTrustedCA(corpPEM, env)
	want, _ := javatrust.Encode(append(append([]*x509.Certificate{}, runCerts...), corpCerts...))
	got, err := base64.StdEncoding.DecodeString(env[runner.JavaTrustEnv])
	if err != nil || !bytes.Equal(got, want) || env[runner.JavaTrustEnv] == before {
		t.Fatalf("after the append the store must hold both certificates (%v)", err)
	}
}

func TestInstallSandboxTrustedCA_HonoursJavaTrustOff(t *testing.T) {
	corpPEM, _ := testPEM(t, 1)
	off := map[string]string{runner.JavaTrustOffEnv: "off"}
	runner.InstallSandboxTrustedCA(corpPEM, off)
	if _, ok := off[runner.JavaTrustEnv]; ok {
		t.Error("a P12 was added with the switch off")
	}
	on := map[string]string{}
	runner.InstallSandboxTrustedCA(corpPEM, on)
	if on[runner.JavaTrustEnv] == "" {
		t.Error("no P12 without the marker")
	}
}

func TestWithJavaIdle(t *testing.T) {
	in := map[string]string{"A": "1"}
	if out := runner.WithJavaIdle(in, true, true); out[runner.JavaIdleEnv] != "" || out[runner.JavaVolumeEnv] != "" {
		t.Errorf("no P12, yet %v", out)
	}
	in[runner.JavaTrustEnv] = "x"
	cases := []struct {
		interactive, volume bool
		idle, vol           string
	}{{false, false, "script", ""}, {true, false, "agent-run", ""}, {false, true, "script", "1"}, {true, true, "agent-run", "1"}}
	for _, c := range cases {
		out := runner.WithJavaIdle(in, c.interactive, c.volume)
		if out[runner.JavaIdleEnv] != c.idle || out[runner.JavaVolumeEnv] != c.vol {
			t.Errorf("%+v: got %v", c, out)
		}
	}
	if len(in) != 2 {
		t.Errorf("the input map changed: %v", in)
	}
	env := map[string]string{"WARDYN_MITM_CA_PEM": "x", runner.JavaIdleEnv: "script", runner.JavaVolumeEnv: "1"}
	runner.SetSandboxJavaTrust(env)
	if env[runner.JavaIdleEnv] != "" || env[runner.JavaVolumeEnv] != "" {
		t.Errorf("SetSandboxJavaTrust kept a runner-only name: %v", env)
	}
}

func TestPriorAgentIdleScript_Frozen(t *testing.T) {
	sum := sha256.Sum256([]byte(runner.PriorAgentIdleScript))
	if got := fmt.Sprintf("%x", sum); got != "677148db15c00c16d61cff140079263bea47a7d77e2c6c456ef86f022f6d854b" {
		t.Fatalf("PriorAgentIdleScript changed: sha256 %s", got)
	}
	if runner.PriorAgentIdleScript == runner.AgentIdleScript {
		t.Fatal("the current idle script equals the frozen one")
	}
}

func TestPriorAgentIdleScript011_Frozen(t *testing.T) {
	sum := sha256.Sum256([]byte(runner.PriorAgentIdleScript011))
	if got := fmt.Sprintf("%x", sum); got != "71ae1bd8e94ff156410ca7858d26c7643b22aebe68d837f77f2748d7b2828f57" {
		t.Fatalf("PriorAgentIdleScript011 changed: sha256 %s", got)
	}
	if runner.PriorAgentIdleScript011 == runner.AgentIdleScript || runner.PriorAgentIdleScript011 == runner.PriorAgentIdleScript {
		t.Fatal("the 0.11 idle script equals the current or the 0.10 one")
	}
}

func TestAgentIdleScript_NoDollarParen(t *testing.T) {
	for name, text := range map[string]string{"AgentIdleScript": runner.AgentIdleScript, "ExecJavaTrust": runner.ExecJavaTrust} {
		for _, bad := range []string{"$(", "$$"} {
			if strings.Contains(text, bad) {
				t.Errorf("%s holds %q", name, bad)
			}
		}
	}
}

// ---- the idle script and the exporter against a fake keytool -------------------------------------------------------

type harness struct {
	t                 *testing.T
	root, dir, j, log string
	env               map[string]string
}

const fakeKeytoolScript = `#!/bin/sh
echo "$@" >> "$FAKE_LOG"
env | grep -E '^(JAVA_TOOL_OPTIONS|JDK_JAVA_OPTIONS|_JAVA_OPTIONS|CLASSPATH)=' >> "$FAKE_LOG.env"
case " $* " in *" ${FAKE_HANG:-none} "*) FAKE_HANG=1;; esac
if [ "${FAKE_HANG:-}" = 1 ]; then echo $$ > "$FAKE_LOG.pid"; exec sleep 100000; fi
if [ -n "${FAKE_HOLD_ONCE:-}" ] && [ ! -e "$FAKE_LOG.held" ]; then : > "$FAKE_LOG.held"; sleep "$FAKE_HOLD_ONCE"; fi
if [ -n "${FAKE_HOLD_UNTIL:-}" ] && [ ! -e "$FAKE_LOG.held" ]; then : > "$FAKE_LOG.held"; n=0; while [ ! -e "$FAKE_HOLD_UNTIL" ] && [ "$n" -lt 100 ]; do sleep 0.1; n=$((n+1)); done; [ -e "$FAKE_HOLD_UNTIL" ] || : > "$FAKE_LOG.hold-expired"; fi
ks=""; prev=""
for a in "$@"; do if [ "$prev" = -keystore ]; then ks="$a"; fi; prev="$a"; done
case " $* " in
*" -importkeystore "*) exit "${FAKE_MERGE_RC:-0}";;
*" -list "*)
  case "$ks" in
  */t.p12) if [ -n "${FAKE_LIST_RC:-}" ]; then exit "$FAKE_LIST_RC"; fi; cat "$FAKE_DST_LIST"; exit 0;;
  *) cat "$FAKE_SRC_LIST"; exit 0;;
  esac;;
esac
exit 0
`

func listing(entries ...[3]string) string {
	var b strings.Builder
	for _, e := range entries {
		kind := e[1]
		if kind == "" {
			kind = "trustedCertEntry"
		}
		fmt.Fprintf(&b, "Alias name: %s\nEntry type: %s\nOwner: CN=%s\nCertificate fingerprints:\n\t SHA1: 11:22\n\t SHA256: %s\nSignature algorithm name: X\n\n", e[0], kind, e[0], e[2])
	}
	return b.String()
}

func write(t *testing.T, p, s string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), mode); err != nil {
		t.Fatal(err)
	}
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func newHarness(t *testing.T) *harness {
	t.Helper()
	root := t.TempDir()
	h := &harness{t: t, root: root, dir: filepath.Join(root, "ca"), j: filepath.Join(root, "ca-java"), log: filepath.Join(root, "kt.log")}
	kt := filepath.Join(root, "jdk", "bin", "keytool")
	write(t, kt, fakeKeytoolScript, 0o755)
	write(t, filepath.Join(root, "jdk", "lib", "security", "cacerts"), "store", 0o644)
	write(t, h.log, "", 0o644)
	write(t, filepath.Join(root, "src.list"), listing([3]string{"jdk-1", "", fpC}, [3]string{"jdk-2", "", fpD}), 0o644)
	write(t, filepath.Join(root, "dst.list"), listing([3]string{"wardyn-ca-0", "", fpA}, [3]string{"wardyn-ca-1", "", fpB}, [3]string{"jdk-1", "", fpC}, [3]string{"jdk-2", "", fpD}), 0o644)
	h.env = map[string]string{
		"PATH": os.Getenv("PATH"), "WARDYN_RUN_ID": "run1", "WARDYN_MITM_CA_PEM": "RUN-CA",
		"WARDYN_MITM_CA_P12": base64.StdEncoding.EncodeToString([]byte("p12")), "WARDYN_MITM_CA_SHA256": fpA + " " + fpB,
		"WARDYN_KEYTOOL": kt, "FAKE_LOG": h.log, "FAKE_SRC_LIST": filepath.Join(root, "src.list"), "FAKE_DST_LIST": filepath.Join(root, "dst.list"),
		"JAVA_TOOL_OPTIONS": "-Xmx1g", "JDK_JAVA_OPTIONS": "-Xmx1g", "_JAVA_OPTIONS": "-Xmx1g", "CLASSPATH": "/x",
	}
	return h
}

func (h *harness) bundle() string { return h.env["WARDYN_MITM_CA_P12"] }

func (h *harness) envList(extra ...string) []string {
	var out []string
	for k, v := range h.env {
		out = append(out, k+"="+v)
	}
	return append(out, extra...)
}

func (h *harness) idleScript() string {
	s := strings.ReplaceAll(runner.AgentIdleScript, "/tmp/wardyn", h.dir)
	s = strings.ReplaceAll(s, runner.TrustedCAMountPath, filepath.Join(h.root, "no-trusted-ca"))
	return strings.ReplaceAll(s, "command -v update-ca-certificates", "false") // never touch the host's store
}

// lockedBuffer is a buffer exec's copier goroutine can write while the test reads it: the idle script never exits on
// its own, so its stderr is read while it runs.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// idleProc is a started idle script. One goroutine waits on it: done closes when it has exited and been
// reaped, and err is then its exit error. Never call Wait on it.
type idleProc struct {
	*exec.Cmd
	done chan struct{}
	err  error
}

// startIdle starts the idle script in its own process group and kills the group at cleanup unless it has
// already exited. Its stderr is a lockedBuffer.
func (h *harness) startIdle(extra ...string) *idleProc {
	h.t.Helper()
	cmd := exec.Command("sh", "-c", h.idleScript())
	cmd.Env = h.envList(extra...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stderr = &lockedBuffer{}
	if err := cmd.Start(); err != nil {
		h.t.Fatal(err)
	}
	p := &idleProc{Cmd: cmd, done: make(chan struct{})}
	go func() { p.err = cmd.Wait(); close(p.done) }()
	h.t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		<-p.done
	})
	return p
}

func (h *harness) state() string {
	b, _ := os.ReadFile(filepath.Join(h.j, "state"))
	return strings.TrimSpace(string(b))
}

func (h *harness) waitState(prefix string, limit time.Duration) bool {
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(25 * time.Millisecond) {
		if strings.HasPrefix(h.state(), prefix) {
			return true
		}
	}
	return false
}

func (h *harness) ktLog() string { b, _ := os.ReadFile(h.log); return string(b) }

func TestAgentIdleScript_BuildsJavaTrustStore(t *testing.T) {
	h := newHarness(t)
	h.startIdle()
	sawPending := false
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end) && !exists(filepath.Join(h.dir, "ca-bundle.pem")); time.Sleep(2 * time.Millisecond) {
		if strings.HasPrefix(h.state(), "pending run1.c ") {
			sawPending = true
		}
	}
	if !sawPending && !strings.HasPrefix(h.state(), "pending run1.c ") && !strings.HasPrefix(h.state(), "ok") {
		t.Errorf("state was not pending by the time ca-bundle.pem appeared: %q", h.state())
	}
	if !h.waitState("ok run1.c "+h.bundle(), 10*time.Second) {
		t.Fatalf("state = %q", h.state())
	}
	log := h.ktLog()
	for _, want := range []string{"-J-Dkeystore.pkcs12.certProtectionAlgorithm=NONE", "-J-Dkeystore.pkcs12.macAlgorithm=NONE", "-list -v -keystore", "-storepass wardyn-unused"} {
		if !strings.Contains(log, want) {
			t.Errorf("keytool argv lacks %q: %s", want, log)
		}
	}
	if env, _ := os.ReadFile(h.log + ".env"); len(env) != 0 {
		t.Errorf("keytool saw option variables: %q", env)
	}
	fi, err := os.Stat(filepath.Join(h.j, "truststore.p12"))
	if err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("store: %v %v", fi, err)
	}
	if m, _ := filepath.Glob(filepath.Join(h.j, ".build.*")); len(m) != 0 {
		t.Errorf("staging left: %v", m)
	}
}

func TestAgentIdleScript_PrefersJssecacerts(t *testing.T) {
	for _, layout := range []struct {
		name  string
		files []string
		want  string
	}{
		{"both", []string{"lib/security/jssecacerts"}, "lib/security/jssecacerts"},
		{"cacerts-only", nil, "lib/security/cacerts"},
		{"jre", []string{"jre/lib/security/cacerts"}, "jre/lib/security/cacerts"},
	} {
		t.Run(layout.name, func(t *testing.T) {
			h := newHarness(t)
			for _, f := range layout.files {
				write(t, filepath.Join(h.root, "jdk", f), "x", 0o644)
			}
			h.startIdle()
			if !h.waitState("ok ", 10*time.Second) {
				t.Fatalf("state = %q", h.state())
			}
			if want := "-srckeystore " + filepath.Join(h.root, "jdk", layout.want); !strings.Contains(h.ktLog(), want) {
				t.Errorf("merge lacks %q: %s", want, h.ktLog())
			}
		})
	}
}

// idleDeclines runs the idle script with mutate applied and returns the final state line and stderr.
func idleOutcome(t *testing.T, mutate func(h *harness)) (*harness, string) {
	t.Helper()
	h := newHarness(t)
	if mutate != nil {
		mutate(h)
	}
	cmd := h.startIdle()
	errBuf := cmd.Stderr.(*lockedBuffer)
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(25 * time.Millisecond) {
		if s := h.state(); strings.HasPrefix(s, "ok") || strings.HasPrefix(s, "failed") || strings.HasPrefix(s, "none") {
			break
		}
	}
	time.Sleep(100 * time.Millisecond)
	return h, errBuf.String()
}

func wantDeclined(t *testing.T, h *harness, errOut string) {
	t.Helper()
	if h.state() != "failed run1.c "+h.bundle() || exists(filepath.Join(h.j, "truststore.p12")) {
		t.Errorf("state %q, store exists=%v", h.state(), exists(filepath.Join(h.j, "truststore.p12")))
	}
	if strings.Count(errOut, "could not build the Java trust store") != 1 {
		t.Errorf("stderr %q", errOut)
	}
}

func TestAgentIdleScript_VerifiesEveryRunCAByFingerprint(t *testing.T) {
	dst := func(entries ...[3]string) func(h *harness) {
		return func(h *harness) { write(t, h.env["FAKE_DST_LIST"], listing(entries...), 0o644) }
	}
	h, e := idleOutcome(t, nil)
	if h.state() != "ok run1.c "+h.bundle() || e != "" {
		t.Fatalf("clean case: state %q stderr %q", h.state(), e)
	}
	for name, m := range map[string]func(h *harness){
		"alias-replaced":       dst([3]string{"wardyn-ca-0", "", fpC}, [3]string{"wardyn-ca-1", "", fpB}, [3]string{"jdk-1", "", fpC}, [3]string{"jdk-2", "", fpD}),
		"first-only":           dst([3]string{"wardyn-ca-0", "", fpA}, [3]string{"jdk-1", "", fpC}, [3]string{"jdk-2", "", fpD}),
		"alias-and-owner-only": dst([3]string{"wardyn-ca-0", "", fpA}, [3]string{"SHA256: " + fpB, "", fpC}, [3]string{"jdk-1", "", fpC}, [3]string{"jdk-2", "", fpD}),
		"sums-unset":           func(h *harness) { delete(h.env, "WARDYN_MITM_CA_SHA256") },
	} {
		t.Run(name, func(t *testing.T) {
			h, e := idleOutcome(t, m)
			wantDeclined(t, h, e)
		})
	}
}

func TestAgentIdleScript_SkippedJDKRootDeclines(t *testing.T) {
	h, e := idleOutcome(t, func(h *harness) {
		write(t, h.env["FAKE_DST_LIST"], listing([3]string{"wardyn-ca-0", "", fpA}, [3]string{"wardyn-ca-1", "", fpB}, [3]string{"jdk-1", "", fpC}), 0o644)
	})
	wantDeclined(t, h, e)
	h, e = idleOutcome(t, func(h *harness) { write(t, h.env["FAKE_SRC_LIST"], "Keystore type: PKCS12\n", 0o644) })
	wantDeclined(t, h, e)
}

func TestAgentIdleScript_DeclinesKeyEntries(t *testing.T) {
	h, e := idleOutcome(t, func(h *harness) {
		write(t, h.env["FAKE_DST_LIST"], listing([3]string{"wardyn-ca-0", "", fpA}, [3]string{"wardyn-ca-1", "", fpB}, [3]string{"jdk-1", "", fpC}, [3]string{"jdk-2", "", fpD}, [3]string{"k", "PrivateKeyEntry", fpD}), 0o644)
	})
	wantDeclined(t, h, e)
}

func TestAgentIdleScript_DeclinesPasswordedStore(t *testing.T) {
	h, e := idleOutcome(t, func(h *harness) { h.env["FAKE_LIST_RC"] = "1" })
	wantDeclined(t, h, e)
}

func TestAgentIdleScript_StuckKeytool(t *testing.T) {
	if testing.Short() {
		t.Skip("takes 15 s")
	}
	h := newHarness(t)
	// The first keytool step takes 3 s and the merge never returns, so the stuck step starts 2 s after the command
	// below: the command's 15 s bound ends while the build's bound on that step still runs. (Were both to start
	// together, which one ends first would turn on the whole-second clock the command reads.)
	h.env["FAKE_HOLD_ONCE"] = "3"
	h.env["FAKE_HANG"] = "-importkeystore"
	start := time.Now()
	cmd := h.startIdle()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end) && !exists(filepath.Join(h.dir, "ca-bundle.pem")); time.Sleep(20 * time.Millisecond) {
	}
	if !exists(filepath.Join(h.dir, "ca-bundle.pem")) {
		t.Fatal("ca-bundle.pem did not appear within 3 s of a stuck keytool")
	}
	// A first command at 1 s runs within 17 s, unchanged, with exactly one "not ready" line.
	time.Sleep(time.Second - time.Since(start))
	out, errOut, took := h.execAfterCAWait(map[string]string{"WARDYN_JAVA_IDLE": "script"}, `printf %s "$JAVA_TOOL_OPTIONS"`)
	if out != "-Xmx1g" || strings.Count(errOut, "was not ready") != 1 || time.Since(start) > 17*time.Second {
		t.Errorf("exec: out %q err %q took %v", out, errOut, took)
	}
	if !h.waitState("failed run1.c ", 6*time.Second) {
		t.Fatalf("state %q", h.state())
	}
	pid, _ := os.ReadFile(h.log + ".pid")
	if p := strings.TrimSpace(string(pid)); p == "" || exists("/proc/"+p) {
		t.Errorf("the stuck keytool %q is still running", p)
	}
	if err := syscall.Kill(cmd.Process.Pid, 0); err != nil {
		t.Errorf("the idle loop is not running: %v", err)
	}
}

func TestAgentIdleScript_TermDuringBuild(t *testing.T) {
	h := newHarness(t)
	h.env["FAKE_HANG"] = "1"
	cmd := h.startIdle()
	if !h.waitState("pending ", 5*time.Second) {
		t.Fatal("no build started")
	}
	time.Sleep(300 * time.Millisecond)
	start := time.Now()
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-cmd.done:
		if ee, ok := cmd.err.(*exec.ExitError); !ok || ee.ExitCode() != 143 || time.Since(start) > time.Second {
			t.Fatalf("exit %v after %v, want 143 within 1 s", cmd.err, time.Since(start))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the script did not exit on TERM during the build")
	}
}

func TestAgentIdleScript_NoKeytoolNoStore(t *testing.T) {
	if _, err := exec.LookPath("keytool"); err == nil {
		t.Skip("a real keytool is on PATH")
	}
	h := newHarness(t)
	h.env["WARDYN_KEYTOOL"] = ""
	h.env["PATH"] = "/usr/bin:/bin"
	h.startIdle()
	if !h.waitState("none run1.c ", 5*time.Second) {
		t.Fatalf("state %q", h.state())
	}
	var names []string
	ents, _ := os.ReadDir(h.j)
	for _, e := range ents {
		names = append(names, e.Name())
	}
	ca, _ := os.ReadDir(h.dir)
	if strings.Join(names, ",") != ".lock.run1.c,state" || len(ca) != 2 {
		t.Errorf("j holds %v and the CA directory %d entries; want the lock and state, and the two CA files", names, len(ca))
	}
}

func TestAgentIdleScript_StaleStoreReplacedOrIgnored(t *testing.T) {
	if _, err := exec.LookPath("keytool"); err == nil {
		t.Skip("a real keytool is on PATH")
	}
	h := newHarness(t)
	h.env["WARDYN_KEYTOOL"] = ""
	h.env["PATH"] = "/usr/bin:/bin"
	h.env["WARDYN_JAVA_BOOT"] = "0123456789abcdef0123456789abcdef"
	write(t, filepath.Join(h.j, "truststore.p12"), "stale", 0o644)
	write(t, filepath.Join(h.j, "state"), "ok run1.other "+h.bundle()+"\n", 0o644)
	if err := os.MkdirAll(filepath.Join(h.j, ".lock.run1.other"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.startIdle()
	if !h.waitState("none run1.0123456789abcdef0123456789abcdef "+h.bundle(), 5*time.Second) {
		t.Fatalf("state %q", h.state())
	}
	if exists(filepath.Join(h.j, "truststore.p12")) || exists(filepath.Join(h.j, ".lock.run1.other")) {
		t.Error("the stale store or lock survived")
	}
	out, errOut, _ := h.execAfterCAWait(map[string]string{"WARDYN_JAVA_BOOT": "0123456789abcdef0123456789abcdef"}, `printf %s "$JAVA_TOOL_OPTIONS"`)
	if out != "-Xmx1g" || errOut != "" {
		t.Errorf("exec: out %q err %q", out, errOut)
	}
}

func TestAgentIdleScript_ReusedDiskWithoutCA(t *testing.T) {
	h := newHarness(t)
	for _, k := range []string{"WARDYN_MITM_CA_PEM", "WARDYN_MITM_CA_P12", "WARDYN_MITM_CA_SHA256"} {
		delete(h.env, k)
	}
	h.env["WARDYN_JAVA_BOOT"] = "0123456789abcdef0123456789abcdef"
	write(t, filepath.Join(h.j, "truststore.p12"), "stale", 0o644)
	write(t, filepath.Join(h.j, "state"), "ok run1.other X\n", 0o644)
	if err := os.MkdirAll(filepath.Join(h.j, ".lock.run1.other"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.startIdle()
	// The prepare removes the stale names one at a time, so wait for the whole listing, not for one name to go.
	const want = ".lock.run1.0123456789abcdef0123456789abcdef"
	var names []string
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(25 * time.Millisecond) {
		names = names[:0]
		ents, _ := os.ReadDir(h.j)
		for _, e := range ents {
			names = append(names, e.Name())
		}
		if strings.Join(names, ",") == want || time.Now().After(end) {
			break
		}
	}
	if strings.Join(names, ",") != want {
		t.Errorf("j holds %v, want only this start's lock", names)
	}
	if exists(h.dir) || strings.TrimSpace(h.ktLog()) != "" {
		t.Error("the CA directory was made or keytool was called with no CA")
	}
}

func TestAgentIdleScript_MalformedNonce(t *testing.T) {
	h := newHarness(t)
	h.env["WARDYN_JAVA_BOOT"] = "../x"
	cmd := h.startIdle()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end) && !exists(filepath.Join(h.dir, "ca-bundle.pem")); time.Sleep(20 * time.Millisecond) {
	}
	time.Sleep(200 * time.Millisecond)
	errOut := cmd.Stderr.(*lockedBuffer).String()
	if exists(h.j) || strings.TrimSpace(h.ktLog()) != "" || strings.Count(errOut, "malformed") != 1 {
		t.Errorf("j exists=%v keytool log %q stderr %q", exists(h.j), h.ktLog(), errOut)
	}
	out, execErr, _ := h.execAfterCAWait(map[string]string{"WARDYN_JAVA_BOOT": "../x"}, `printf %s "$JAVA_TOOL_OPTIONS"`)
	if out != "-Xmx1g" || execErr != "" {
		t.Errorf("exec: out %q err %q", out, execErr)
	}
}

// execScript is ExecCAWait with its paths moved into the harness, and the library path replaced.
func (h *harness) execScript(libPath string) string {
	s := strings.ReplaceAll(runner.ExecCAWait, javatrust.LinuxDir, h.j)
	s = strings.ReplaceAll(s, "/tmp/wardyn/", h.dir+"/")
	if libPath != "" {
		s = strings.ReplaceAll(s, "/usr/local/bin/agent-run-lib.sh", libPath)
	}
	return s
}

// execAfterCAWait runs command the way a person's exec does: through ExecCAWait, in the run's environment.
func (h *harness) execAfterCAWait(extra map[string]string, command string) (stdout, stderr string, took time.Duration) {
	return h.execAfterCAWaitLib("", extra, command)
}

func (h *harness) execAfterCAWaitLib(libPath string, extra map[string]string, command string) (stdout, stderr string, took time.Duration) {
	h.t.Helper()
	cmd := exec.Command("/bin/sh", "-c", h.execScript(libPath)+`exec /bin/sh -c "$1"`, "sh", command)
	env := []string{"PATH=" + h.env["PATH"], "SSL_CERT_FILE=" + h.dir + "/ca-bundle.pem"}
	for k, v := range h.env {
		if k != "PATH" {
			env = append(env, k+"="+v)
		}
	}
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	start := time.Now()
	_ = cmd.Run()
	return so.String(), se.String(), time.Since(start)
}

func TestExecJavaTrust(t *testing.T) {
	storeOpt := func(h *harness) string { return javatrust.Option(filepath.Join(h.j, "truststore.p12")) }
	run := func(t *testing.T, h *harness, state string, extra map[string]string) (string, string, time.Duration) {
		if state != "" {
			write(t, filepath.Join(h.j, "state"), state+"\n", 0o644)
			write(t, filepath.Join(h.j, "truststore.p12"), "x", 0o644)
		}
		write(t, filepath.Join(h.dir, "mitm-ca.pem"), "x", 0o644)
		write(t, filepath.Join(h.dir, "ca-bundle.pem"), "x", 0o644)
		return h.execAfterCAWait(extra, `printf %s "$JAVA_TOOL_OPTIONS"`)
	}
	for _, st := range []string{"none run1.c B", "failed run1.c B", "ok run1.c OTHER"} {
		t.Run(strings.ReplaceAll(st, " ", "-"), func(t *testing.T) {
			h := newHarness(t)
			h.env["WARDYN_MITM_CA_P12"] = "B"
			if strings.HasSuffix(st, "OTHER") {
				h.env["WARDYN_MITM_CA_P12"] = "B"
			}
			out, errOut, took := run(t, h, st, map[string]string{"WARDYN_JAVA_IDLE": "script"})
			if out != "-Xmx1g" || errOut != "" || took > 3*time.Second {
				t.Errorf("out %q err %q took %v", out, errOut, took)
			}
		})
	}
	t.Run("ok-keeps-quoted-options", func(t *testing.T) {
		h := newHarness(t)
		h.env["WARDYN_MITM_CA_P12"] = "B"
		h.env["JAVA_TOOL_OPTIONS"] = `-Dx="a b"`
		out, errOut, _ := run(t, h, "ok run1.c B", map[string]string{"WARDYN_JAVA_IDLE": "script"})
		want, _ := javatrust.Merge(map[string]string{"JAVA_TOOL_OPTIONS": `-Dx="a b"`}, nil, filepath.Join(h.j, "truststore.p12"))
		if out != want || errOut != "" || !strings.HasSuffix(out, storeOpt(h)) {
			t.Errorf("out %q want %q err %q", out, want, errOut)
		}
	})
	t.Run("own-trust-store", func(t *testing.T) {
		for _, name := range []string{"JDK_JAVA_OPTIONS", "_JAVA_OPTIONS"} {
			h := newHarness(t)
			h.env["WARDYN_MITM_CA_P12"] = "B"
			h.env[name] = "-Djavax.net.ssl.trustStoreType=JKS"
			out, _, _ := run(t, h, "ok run1.c B", map[string]string{"WARDYN_JAVA_IDLE": "script"})
			if out != "-Xmx1g" {
				t.Errorf("%s: out %q", name, out)
			}
		}
	})
	t.Run("no-advertisement-no-wait", func(t *testing.T) {
		h := newHarness(t)
		h.env["WARDYN_MITM_CA_P12"] = "B"
		out, errOut, took := run(t, h, "", nil)
		if out != "-Xmx1g" || errOut != "" || took > 3*time.Second {
			t.Errorf("out %q err %q took %v", out, errOut, took)
		}
	})
	t.Run("links-refused", func(t *testing.T) {
		h := newHarness(t)
		h.env["WARDYN_MITM_CA_P12"] = "B"
		real := filepath.Join(h.root, "real")
		write(t, filepath.Join(real, "state"), "ok run1.c B\n", 0o644)
		write(t, filepath.Join(real, "truststore.p12"), "x", 0o644)
		if err := os.Symlink(real, h.j); err != nil {
			t.Fatal(err)
		}
		out, errOut, took := run(t, h, "", map[string]string{"WARDYN_JAVA_IDLE": "script"})
		if out != "-Xmx1g" || errOut != "" || took > 3*time.Second {
			t.Errorf("out %q err %q took %v", out, errOut, took)
		}
	})
	t.Run("agent-run-advertisement", func(t *testing.T) {
		for _, c := range []struct {
			name, agentRun, lib string
			waits               bool
		}{
			{"both", "x\ncase \"${1:-}\" in --idle|--revive) WARDYN_JAVA_BUILDER=1;; esac\n", "unset WARDYN_JAVA_BUILDER\n", true},
			{"no-agent-run-line", "x\n", "unset WARDYN_JAVA_BUILDER\n", false},
			{"no-lib-builder", "WARDYN_JAVA_BUILDER=1\n", "x\n", false},
		} {
			t.Run(c.name, func(t *testing.T) {
				h := newHarness(t)
				h.env["WARDYN_MITM_CA_P12"] = "B"
				bin := filepath.Join(h.root, "bin")
				write(t, filepath.Join(bin, "agent-run"), c.agentRun, 0o755)
				lib := filepath.Join(h.root, "lib.sh")
				write(t, lib, c.lib, 0o644)
				write(t, filepath.Join(h.dir, "mitm-ca.pem"), "x", 0o644)
				write(t, filepath.Join(h.dir, "ca-bundle.pem"), "x", 0o644)
				h.env["PATH"] = bin + ":" + h.env["PATH"]
				go func() {
					time.Sleep(1500 * time.Millisecond)
					write(t, filepath.Join(h.j, "truststore.p12"), "x", 0o644)
					write(t, filepath.Join(h.j, "state"), "ok run1.c B\n", 0o644)
				}()
				out, errOut, took := h.execAfterCAWaitLib(lib, map[string]string{"WARDYN_JAVA_IDLE": "agent-run"}, `printf %s "$JAVA_TOOL_OPTIONS"`)
				if c.waits && (!strings.HasSuffix(out, storeOpt(h)) || took < time.Second || errOut != "") {
					t.Errorf("out %q err %q took %v, want the store after the wait", out, errOut, took)
				}
				if !c.waits && (out != "-Xmx1g" || took > time.Second || errOut != "") {
					t.Errorf("out %q err %q took %v, want no wait", out, errOut, took)
				}
			})
		}
	})
	t.Run("not-ready-after-the-bound", func(t *testing.T) {
		if testing.Short() {
			t.Skip("takes 15 s per case")
		}
		for _, state := range []string{"", "pending run1.c B"} {
			h := newHarness(t)
			h.env["WARDYN_MITM_CA_P12"] = "B"
			out, errOut, took := run(t, h, state, map[string]string{"WARDYN_JAVA_IDLE": "script"})
			if out != "-Xmx1g" || strings.Count(errOut, "was not ready") != 1 || took < 14*time.Second {
				t.Errorf("state %q: out %q err %q took %v", state, out, errOut, took)
			}
		}
	})
}

func TestExecJavaTrust_FirstExecOnFreshStart(t *testing.T) {
	for _, entry := range []string{"script", "agent-run"} {
		t.Run(entry, func(t *testing.T) {
			h := newHarness(t)
			h.env["WARDYN_JAVA_IDLE"] = entry
			bin := filepath.Join(h.root, "bin")
			lib := filepath.Join(h.root, "lib.sh")
			write(t, filepath.Join(bin, "agent-run"), "case \"${1:-}\" in --idle|--revive) WARDYN_JAVA_BUILDER=1;; esac\n", 0o755)
			write(t, lib, "unset WARDYN_JAVA_BUILDER\n", 0o644)
			h.env["PATH"] = bin + ":" + h.env["PATH"]
			h.env["FAKE_HOLD_ONCE"] = "2"
			write(t, filepath.Join(h.dir, "mitm-ca.pem"), "x", 0o644)
			write(t, filepath.Join(h.dir, "ca-bundle.pem"), "x", 0o644)
			go func() {
				time.Sleep(time.Second)
				if entry == "script" {
					h.startIdle()
					return
				}
				h.startLibBuilder()
			}()
			out, errOut, took := h.execAfterCAWaitLib(lib, nil, `[ -f "`+h.j+`/truststore.p12" ] && printf STORE; printf %s "$JAVA_TOOL_OPTIONS"`)
			want := "STORE-Xmx1g " + javatrust.Option(filepath.Join(h.j, "truststore.p12"))
			if out != want || errOut != "" || took < 2*time.Second {
				t.Errorf("out %q (want %q) err %q took %v", out, want, errOut, took)
			}
		})
	}
}

func repoFile(t *testing.T, rel string) string {
	t.Helper()
	dir, _ := os.Getwd()
	for i := 0; i < 8; i++ {
		if p := filepath.Join(dir, rel); exists(p) {
			return p
		}
		dir = filepath.Dir(dir)
	}
	t.Fatalf("cannot find %s", rel)
	return ""
}

// libScript runs install_mitm_ca from the real agent-run-lib.sh, in bash, as an agent-run does (set -euo pipefail).
func (h *harness) libScript(builder bool, tail string) string {
	lib := repoFile(h.t, "deploy/images/common/agent-run-lib.sh")
	s := "set -euo pipefail\nsource " + lib + "\n"
	if builder {
		s += "WARDYN_JAVA_BUILDER=1\n"
	}
	return s + "install_mitm_ca\n" + tail
}

func (h *harness) libEnv(extra ...string) []string {
	return h.envList(append(extra, "WARDYN_MITM_CA_DIR="+h.dir, "WARDYN_TRUSTED_CA_PATH="+filepath.Join(h.root, "no-trusted-ca"), "HOME="+h.root)...)
}

func (h *harness) startLibBuilder() *libBuilder { return h.startLibBuilderTail("sleep 30\n") }

// overlapProbe is a bash startup file that wraps mkdir. install_mitm_ca's first mkdir after its owner check is
// mkdir -p "$WARDYN_MITM_CA_DIR"; a builder that gets there with a start identity (id) and a usable $j (jok) but no
// lock (jown empty) had its claim on "$j"/.lock.$id refused, because another builder holds it, and the wrapper writes
// "$FAKE_LOG.overlap" for it. The wrapper reads install_mitm_ca's own locals, which a function it calls sees; the
// library itself stays the real one.
const overlapProbe = `mkdir() {
  if [ "${1:-}" = -p ] && [ "${2:-}" = "${WARDYN_MITM_CA_DIR:-}" ] && [ -n "${id:-}" ] && [ -n "${jok:-}" ] && [ -z "${jown:-}" ]; then : > "$FAKE_LOG.overlap"; fi
  command mkdir "$@"
}
`

// nonExclusiveMkdir stands in for a mkdir that reports success when the directory already exists: it refuses a path
// that exists when it looks, then creates it and takes any failure as success if a directory is there. At a
// "$j"/.lock.* path it waits, at most 5 s, until two callers have looked, so two builders that both reach the lock both
// pass the look. REAL_MKDIR is the host's mkdir.
const nonExclusiveMkdir = `#!/bin/sh
if [ "$#" -ne 1 ]; then exec REAL_MKDIR "$@"; fi
case "$1" in -*) exec REAL_MKDIR "$@";; esac
p="$1"
if [ -e "$p" ]; then echo "mkdir: cannot create directory '$p': File exists" >&2; exit 1; fi
case "$p" in */.lock.*)
  : > "$FAKE_LOG.looked.$$"
  n=0
  while [ "$n" -lt 50 ]; do set -- "$FAKE_LOG".looked.*; if [ "$#" -ge 2 ]; then break; fi; sleep 0.1; n=$((n+1)); done;;
esac
REAL_MKDIR "$p" 2>/dev/null && exit 0
[ -d "$p" ] && exit 0
exit 1
`

// waitOneBuild waits for both builders to exit 0, then checks that exactly one of them built: one owner's three
// keytool calls, and its store and state. The wait, 20 s, is twice the fake keytool's 10 s hold cap, so a builder
// held to the cap still exits inside it.
func (h *harness) waitOneBuild(builders []*libBuilder) {
	h.t.Helper()
	for i, b := range builders {
		select {
		case <-b.done:
			if b.err != nil {
				h.t.Fatalf("builder %d exited with %v; state %q", i, b.err, h.state())
			}
		case <-time.After(20 * time.Second):
			// Cleanup kills the group and joins the waiter.
			h.t.Fatalf("builder %d did not exit within 20 s; state %q", i, h.state())
		}
	}
	if n := len(strings.Split(strings.TrimSpace(h.ktLog()), "\n")); n != 3 {
		h.t.Errorf("keytool called %d times, want one owner's three calls: %s", n, h.ktLog())
	}
	if !exists(filepath.Join(h.j, "truststore.p12")) || h.state() != "ok run1.c "+h.bundle() {
		h.t.Errorf("the owner's store or state did not survive: %q", h.state())
	}
}

// libBuilder is a started builder with its one waiter: done closes once Wait has returned, and err is its result.
type libBuilder struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

// startLibBuilderTail starts a builder that runs tail after install_mitm_ca; an empty tail makes it exit when the
// build is done. One goroutine reaps it; cleanup kills its group only while it still runs, then joins that waiter.
func (h *harness) startLibBuilderTail(tail string, extra ...string) *libBuilder {
	b := &libBuilder{cmd: exec.Command("bash", "-c", h.libScript(true, tail)), done: make(chan struct{})}
	b.cmd.Env = h.libEnv(extra...)
	b.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := b.cmd.Start(); err != nil {
		h.t.Error(err)
		b.err = err
		close(b.done)
		return b
	}
	go func() { b.err = b.cmd.Wait(); close(b.done) }()
	h.t.Cleanup(func() {
		select {
		case <-b.done:
			return
		default:
		}
		_ = syscall.Kill(-b.cmd.Process.Pid, syscall.SIGKILL)
		<-b.done
	})
	return b
}

func skipIfRoot(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("install_mitm_ca would write the host's system store as root")
	}
}

func TestInstallMitmCA_OnlyIdleBuilds(t *testing.T) {
	skipIfRoot(t)
	for _, exported := range []bool{false, true} {
		t.Run(fmt.Sprintf("task-exported=%v", exported), func(t *testing.T) {
			h := newHarness(t)
			extra := []string{}
			if exported {
				extra = append(extra, "WARDYN_JAVA_BUILDER=1")
			}
			cmd := exec.Command("bash", "-c", h.libScript(false, `printf %s "${JAVA_TOOL_OPTIONS:-}"`))
			cmd.Env = h.libEnv(extra...)
			out, err := cmd.Output()
			if err != nil || string(out) != "-Xmx1g" {
				t.Fatalf("out %q err %v", out, err)
			}
			if strings.TrimSpace(h.ktLog()) != "" || exists(h.j) {
				t.Errorf("a task's install_mitm_ca built or prepared: keytool log %q, j exists %v", h.ktLog(), exists(h.j))
			}
			ents, _ := os.ReadDir(h.dir)
			if len(ents) != 2 {
				t.Errorf("CA directory holds %d entries, want only the two CA files", len(ents))
			}
		})
	}
	t.Run("idle-sets-the-variable", func(t *testing.T) {
		// The images with a held seed adopt it on the line right after the source line (TestHeldSeed_EveryAgentRunAdopts),
		// so their case line follows that one. aws-sso has no --revive mode, so its line names --idle alone.
		const src, seed = "source /usr/local/bin/agent-run-lib.sh\n", "held_seed_adopt\n"
		const both, idle = `case "${1:-}" in --idle|--revive) WARDYN_JAVA_BUILDER=1;; esac` + "\n", `case "${1:-}" in --idle) WARDYN_JAVA_BUILDER=1;; esac` + "\n"
		for f, want := range map[string]string{
			"common/agent-run-stub": src + seed + both, "codex-cli/agent-run": src + seed + both, "claude-code/agent-run": src + seed + both,
			"aws-sso/agent-run": src + idle,
		} {
			b, err := os.ReadFile(repoFile(t, "deploy/images/"+f))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Count(string(b), want) != 1 || strings.Count(string(b), "WARDYN_JAVA_BUILDER=1") != 1 {
				t.Errorf("%s: want the one case line, after the source line (and held_seed_adopt where the image has one): %q", f, want)
			}
		}
		// The harnesses image's agent-run is the set launcher, which the exporters' probe reads: it names the builder.
		set, err := os.ReadFile(repoFile(t, "deploy/images/common/agent-run-set"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(set), "WARDYN_JAVA_BUILDER=1") {
			t.Error("common/agent-run-set: the exporters' probe greps agent-run for WARDYN_JAVA_BUILDER=1, and the file has none")
		}
	})
	t.Run("two-idle-entrypoints", func(t *testing.T) {
		h := newHarness(t)
		// The first builder's keytool holds until the second builder, refused at its owner check, writes the overlap
		// marker, so the two overlap by construction; both then exit, and only then are the keytool calls counted.
		overlap := h.log + ".overlap"
		h.env["FAKE_HOLD_UNTIL"] = overlap
		probe := filepath.Join(h.root, "overlap-probe.sh")
		write(t, probe, overlapProbe, 0o644)
		builders := []*libBuilder{h.startLibBuilderTail("", "BASH_ENV="+probe), h.startLibBuilderTail("", "BASH_ENV="+probe)}
		h.waitOneBuild(builders)
		if exists(h.log + ".hold-expired") {
			t.Error("the first builder's hold ran out before the second builder reached its owner check: the two did not overlap")
		}
		if !exists(overlap) {
			t.Error("the second builder never reached its owner check while the first held the lock")
		}
	})
	t.Run("mkdir-not-exclusive", func(t *testing.T) {
		// Where mkdir reports success when the directory already exists, two builders that reach the lock together
		// must still yield one owner: the lock may not rest on mkdir.
		h := newHarness(t)
		realMkdir, err := exec.LookPath("mkdir")
		if err != nil {
			t.Fatal(err)
		}
		shim := filepath.Join(h.root, "shim")
		write(t, filepath.Join(shim, "mkdir"), strings.ReplaceAll(nonExclusiveMkdir, "REAL_MKDIR", realMkdir), 0o755)
		h.env["PATH"] = shim + string(os.PathListSeparator) + h.env["PATH"]
		h.waitOneBuild([]*libBuilder{h.startLibBuilderTail(""), h.startLibBuilderTail("")})
	})
}

func TestJavaTrust_TaskBeforeIdleBuilder(t *testing.T) {
	skipIfRoot(t)
	if testing.Short() {
		t.Skip("takes 17 s")
	}
	for _, c := range []struct {
		name      string
		idleAfter time.Duration
		ready     bool
	}{{"builder-at-1s", time.Second, true}, {"builder-at-16s", 16 * time.Second, false}} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			h.env["WARDYN_JAVA_IDLE"] = "script"
			h.env["FAKE_HOLD_ONCE"] = "2"
			type result struct {
				out, errOut string
				took        time.Duration
			}
			taskCh, personCh := make(chan result, 1), make(chan result, 1)
			go func() {
				cmd := exec.Command("bash", "-c", h.libScript(false, `printf %s "${JAVA_TOOL_OPTIONS:-}"`))
				cmd.Env = h.libEnv()
				var so, se bytes.Buffer
				cmd.Stdout, cmd.Stderr = &so, &se
				start := time.Now()
				_ = cmd.Run()
				taskCh <- result{so.String(), se.String(), time.Since(start)}
			}()
			go func() {
				time.Sleep(500 * time.Millisecond)
				out, errOut, took := h.execAfterCAWait(nil, `printf %s "$JAVA_TOOL_OPTIONS"`)
				personCh <- result{out, errOut, took}
			}()
			time.Sleep(c.idleAfter)
			h.startIdle()
			for name, ch := range map[string]chan result{"task": taskCh, "person": personCh} {
				r := <-ch
				storeOpt := javatrust.Option(filepath.Join(h.j, "truststore.p12"))
				if c.ready && (!strings.HasSuffix(r.out, storeOpt) || strings.Contains(r.errOut, "not ready")) {
					t.Errorf("%s: out %q err %q", name, r.out, r.errOut)
				}
				if !c.ready && (r.out != "-Xmx1g" || strings.Count(r.errOut, "was not ready") != 1) {
					t.Errorf("%s: out %q err %q took %v", name, r.out, r.errOut, r.took)
				}
			}
			if c.ready && len(strings.Split(strings.TrimSpace(h.ktLog()), "\n")) != 3 {
				t.Errorf("keytool called by someone other than the idle script: %s", h.ktLog())
			}
		})
	}
}

func TestJavaTrustShellLockstep(t *testing.T) {
	norm := func(s string) string {
		var out []string
		for _, l := range strings.Split(s, "\n") {
			if l = strings.TrimSpace(l); l != "" {
				out = append(out, l)
			}
		}
		return strings.Join(out, "\n")
	}
	lib := norm(string(mustRead(t, repoFile(t, "deploy/images/common/agent-run-lib.sh"))))
	for name, text := range map[string]string{
		"ShPrepare": javatrust.ShPrepare, "ShBuild": javatrust.ShBuild,
		"ShExport": strings.ReplaceAll(javatrust.ShExport, javatrust.LinuxDir, "$j"),
	} {
		if !strings.Contains(lib, norm(text)) {
			t.Errorf("agent-run-lib.sh does not hold %s", name)
		}
	}
	rc := norm(string(mustRead(t, repoFile(t, "deploy/images/common/attach-bashrc.sh"))))
	if !strings.Contains(rc, norm(javatrust.ShExport)) {
		t.Error("attach-bashrc.sh does not hold ShExport")
	}
	if norm(runner.ExecJavaTrust) != norm(javatrust.ShExport) || !strings.HasSuffix(runner.ExecCAWait, javatrust.ShExport) {
		t.Error("ExecCAWait does not end with ExecJavaTrust")
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestJavaTrust_SameRunSameDiskNewNonce(t *testing.T) {
	h := newHarness(t)
	script := "j=" + h.j + "\n" + javatrust.ShPrepare + javatrust.ShBuild
	start := func(boot string, withCA bool, p12 string) {
		t.Helper()
		env := map[string]string{}
		for k, v := range h.env {
			env[k] = v
		}
		env["WARDYN_JAVA_BOOT"] = boot
		if withCA {
			env["WARDYN_MITM_CA_P12"] = base64.StdEncoding.EncodeToString([]byte(p12))
		} else {
			delete(env, "WARDYN_MITM_CA_P12")
			delete(env, "WARDYN_MITM_CA_SHA256")
		}
		h.env = env
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = h.envList()
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
	}
	exportWith := func(boot string) string {
		cmd := exec.Command("sh", "-c", strings.ReplaceAll(javatrust.ShExport, javatrust.LinuxDir, h.j)+`printf %s "${JAVA_TOOL_OPTIONS:-}"`)
		cmd.Env = h.envList("WARDYN_JAVA_BOOT=" + boot)
		out, _ := cmd.Output()
		return string(out)
	}
	n1, n2, n3 := strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 32)
	start(n1, true, "CA-A")
	if got := exportWith(n1); !strings.HasSuffix(got, javatrust.Option(filepath.Join(h.j, "truststore.p12"))) {
		t.Fatalf("start 1 export %q", got)
	}
	start(n2, true, "CA-B")
	if exists(filepath.Join(h.j, ".lock.run1."+n1)) {
		t.Error("start 1's lock survived start 2")
	}
	if h.state() != "ok run1."+n2+" "+base64.StdEncoding.EncodeToString([]byte("CA-B")) {
		t.Errorf("state %q", h.state())
	}
	if exportWith(n1) != "-Xmx1g" {
		t.Error("an exporter with start 1's identity exported start 2's store")
	}
	start(n3, false, "")
	if exists(filepath.Join(h.j, ".lock.run1."+n2)) || exists(filepath.Join(h.j, "truststore.p12")) || h.state() != "" {
		t.Error("start 2's lock, store or state survived a start with no CA")
	}
	if exportWith(n3) != "-Xmx1g" {
		t.Error("an exporter exported with no CA")
	}
}

func TestJavaTrust_SwitchOffLeavesEnvUntouched(t *testing.T) {
	pemText, _ := testPEM(t, 1)
	env := map[string]string{"WARDYN_MITM_CA_PEM": pemText, runner.JavaTrustOffEnv: "off"}
	runner.SetSandboxJavaTrust(env)
	h := newHarness(t)
	h.env = map[string]string{"PATH": h.env["PATH"], "FAKE_LOG": h.log, "WARDYN_KEYTOOL": h.env["WARDYN_KEYTOOL"], "WARDYN_RUN_ID": "run1", "WARDYN_MITM_CA_PEM": pemText, "JAVA_TOOL_OPTIONS": "opaque-2"}
	for k, v := range env {
		h.env[k] = v
	}
	if _, ok := h.env[runner.JavaTrustEnv]; ok {
		t.Fatal("SetSandboxJavaTrust left a P12 with the switch off")
	}
	write(t, filepath.Join(h.j, "truststore.p12"), "stale", 0o644)
	write(t, filepath.Join(h.j, "state"), "ok run1.c X\n", 0o644)
	h.startIdle()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end) && exists(filepath.Join(h.j, "truststore.p12")); time.Sleep(25 * time.Millisecond) {
	}
	time.Sleep(300 * time.Millisecond)
	if exists(filepath.Join(h.j, "truststore.p12")) || strings.TrimSpace(h.ktLog()) != "" {
		t.Errorf("stale store kept or keytool called: %q", h.ktLog())
	}
	out, errOut, _ := h.execAfterCAWait(nil, `printf %s "$JAVA_TOOL_OPTIONS"`)
	if out != "opaque-2" || errOut != "" {
		t.Errorf("exec: out %q err %q", out, errOut)
	}
}

// A state file that is a FIFO would block a bare read for ever: the task reader (ExecCAWait's export) neither reads it
// nor exports, with or without the idle advertisement bounding its wait, and a published state with no regular store
// beside it exports nothing. The attach shell's reader is the same text (TestJavaTrustShellLockstep).
func TestExecJavaTrust_NonRegularStateAndStore(t *testing.T) {
	h := newHarness(t)
	h.env["WARDYN_MITM_CA_P12"] = "B"
	write(t, filepath.Join(h.dir, "mitm-ca.pem"), "x", 0o644)
	write(t, filepath.Join(h.dir, "ca-bundle.pem"), "x", 0o644)
	if err := os.MkdirAll(h.j, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(h.j, "state"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, _, took := h.execAfterCAWait(nil, `printf %s "$JAVA_TOOL_OPTIONS"`); out != "-Xmx1g" || took > 3*time.Second {
		t.Errorf("a FIFO state: out %q after %v", out, took)
	}
	if err := os.Remove(filepath.Join(h.j, "state")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(h.j, "state"), "ok run1.c B\n", 0o644)
	if out, _, took := h.execAfterCAWait(nil, `printf %s "$JAVA_TOOL_OPTIONS"`); out != "-Xmx1g" || took > 3*time.Second {
		t.Errorf("an ok state with no store: out %q after %v", out, took)
	}
}
