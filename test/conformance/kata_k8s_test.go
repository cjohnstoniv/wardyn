// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package conformance_test

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/k8s"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/test/conformance"
)

// TestConformanceK8sKata starts a Linux VM sandbox as a pod under a real Kata RuntimeClass and
// proves the two things a fake clientset cannot: the guest runs a kernel of its own, and from inside
// it the apiserver is unreachable while the run's proxy is reachable (the coded probe above). It
// needs a cluster whose nodes run Kata (WARDYN_TEST_K8S_KATA_RUNTIMECLASS names the class) and
// /dev/kvm on this host; hosted conformance-k8s installs no Kata, so it skips there. A class whose
// scheduling tolerates a pool's taint needs a scheduling.nodeSelector too, or the driver refuses to boot.
func TestConformanceK8sKata(t *testing.T) {
	rc := os.Getenv("WARDYN_TEST_K8S_KATA_RUNTIMECLASS")
	if os.Getenv("WARDYN_TEST_K8S") != "1" || rc == "" {
		t.Skip("WARDYN_TEST_K8S=1 and WARDYN_TEST_K8S_KATA_RUNTIMECLASS not both set; skipping the Kata VM case")
	}
	if _, err := os.Stat("/dev/kvm"); err != nil {
		t.Skipf("no /dev/kvm on this host (%v); Kata needs KVM", err)
	}
	hostKernel, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	sub, err := k8s.New(k8sSuiteConfig(k8s.Config{
		Namespaces:          []string{os.Getenv("WARDYN_K8S_NAMESPACE")},
		ProxyImage:          os.Getenv("WARDYN_PROXY_IMAGE"),
		ConfinementRuntimes: map[types.ConfinementClass]string{types.CC3: rc},
		// Record stays off: a Linux VM sandbox is not recorded in this release.
	}))
	if err != nil {
		t.Fatalf("k8s.New: %v", err)
	}
	if _, err := sub.EnableLinuxVM(ctx); err != nil {
		t.Fatalf("EnableLinuxVM: %v", err)
	}
	sb, err := sub.CreateSandbox(ctx, runner.SandboxSpec{
		RunID:       uuid.New(),
		Image:       os.Getenv("WARDYN_TEST_K8S_AGENT_IMAGE"),
		MachineKind: types.MachineLinuxVM,
		Labels:      map[string]string{"wardyn.conformance": "true"},
		ProxyConfig: conformance.LoadableProxyConfig(),
	})
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	defer func() { _ = sub.StopSandbox(context.Background(), sb.Ref) }()
	if sb.EnforcedClass != types.CC3 || !sb.Machine.Complete() {
		t.Fatalf("sandbox = %+v, want CC3 with a complete machine", sb)
	}
	kataExecOutput(t, ctx, sub, sb.Ref)
	// One Exec: the driver adds one agent exec container per sandbox, and refuses a second.
	script := `[ "$(cat /proc/sys/kernel/osrelease)" != "` + strings.TrimSpace(string(hostKernel)) + `" ] || exit 89` + "\n" + apiServerProbeScript
	if _, err := sub.Exec(ctx, sb.Ref, []string{"sh", "-c", script}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	code, err := sub.Wait(ctx, sb.Ref)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	switch {
	case code == 89:
		t.Fatalf("the guest runs the host's kernel %s: the pod is not a VM", hostKernel)
	case code != 0:
		t.Fatalf("apiserver probe from the VM exited %d (93 = breach; 90-92 = could not run)", code)
	}
}

// kataExecOutput holds the driver's exec stream to its output under Kata: a caller that closes stdin before writing
// gets every line, spread over several reads. It also logs, without a verdict, what Kata does with a stdin a caller
// writes to and then closes (output after the close is lost under Kata 3.32), with an exec that only reads, and with a
// process that reads a stdin it was not given, so a round that fails here says which shape broke.
func kataExecOutput(t *testing.T, ctx context.Context, r interface {
	ExecStream(context.Context, string, runner.ExecSpec) (*runner.ExecSession, error)
}, ref string) {
	t.Helper()
	const lines = `for i in 1 2 3 4 5; do echo line$i; sleep 0.2; done`
	exec := func(script, input string, closeStdin bool) (string, int, error) {
		ectx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		sess, err := r.ExecStream(ectx, ref, runner.ExecSpec{Argv: []string{"sh", "-c", script}})
		if err != nil {
			return "", 0, err
		}
		defer func() { _ = sess.Close() }()
		go func() { _, _ = io.Copy(io.Discard, sess.Stderr) }()
		if input != "" {
			if _, err := io.WriteString(sess.Stdin, input); err != nil {
				return "", 0, err
			}
		}
		if closeStdin {
			_ = sess.Stdin.Close()
		}
		out, rerr := io.ReadAll(sess.Stdout)
		code, werr := sess.Wait()
		return string(out), code, errors.Join(rerr, werr, ectx.Err())
	}
	out, code, err := exec(lines, "", true)
	if got := strings.Count(out, "line"); got != 5 || code != 0 || err != nil {
		t.Errorf("exec stream with stdin closed first: %d of 5 lines (exit %d, %v): %q", got, code, err, out)
	}
	out, code, err = exec("cat; "+lines, "in\n", true)
	t.Logf("kata exec note: stdin written then closed: %d of 5 lines (exit %d, %v): %q", strings.Count(out, "line"), code, err, out)
	out, code, err = exec(lines, "", false)
	t.Logf("kata exec note: stdin never touched: %d of 5 lines (exit %d, %v)", strings.Count(out, "line"), code, err)
	out, code, err = exec("cat; echo after-cat=$?", "", true)
	t.Logf("kata exec note: a process reading the stdin it was not given: %q (exit %d, %v)", out, code, err)
}
