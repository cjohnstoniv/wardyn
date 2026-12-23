// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cjohnstoniv/wardyn/internal/recording"
)

// TestRunnerCreateSandbox_ShortRunRecordingLandsOnceTheProxyServes: a k8s runner's proxy refuses
// every agent request until its first renew succeeds, which can be a retry later, and listens only
// from then. The agent pod must not exist before the proxy serves: a short run ends inside that
// window, and wardyn-rec's recording upload, its last act, is refused and lost.
//
// A kubelet stand-in marks the proxy pod Ready by the readiness probe CreateSandbox declares on it,
// against a proxy stand-in that behaves as wardyn-proxy does (TestSelfLapse_ListensOnlyOnceOpen
// pins that on the real proxy): nothing listening while closed, then a listener that keeps a
// recording upload in a real recording store, standing in for the control plane behind it. The
// moment CreateSandbox returns, the agent runs: the real wardyn-rec, on the exact argv Exec puts on
// the ephemeral container, around a short command that prints a marker. The recording is then read
// back from the store and must hold that marker.
func TestRunnerCreateSandbox_ShortRunRecordingLandsOnceTheProxyServes(t *testing.T) {
	const marker = "wardyn-short-run-marker-7f3a"
	rec := buildWardynRec(t)
	store, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	px := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || !strings.HasPrefix(r.URL.Path, "/wardyn/v1/recordings/") {
			http.NotFound(w, r)
			return
		}
		if err := store.SaveCast(r.Context(), strings.TrimPrefix(r.URL.Path, "/wardyn/v1/recordings/"), r.Body); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	addr := px.Listener.Addr().String()
	_ = px.Listener.Close()
	defer px.Close()

	h := newRunnerHarness(t)
	h.d.cfg.Record = true
	h.d.cfg.Sink = &fakeSink{h: h}
	h.d.cfg.ControlPlaneRelay = func(*url.URL) (string, error) { return "10.96.0.40", nil }
	var opened sync.Once
	installProbedProxyReactor(h, addr, func(ready bool) {
		if ready {
			return
		}
		// The first renew failed; its retry opens the proxy, but only once a probe has seen it
		// closed, so a probe that cannot see the window lets the agent run inside it every time.
		opened.Do(func() {
			ln, err := net.Listen("tcp", addr)
			if err != nil {
				t.Errorf("proxy stand-in: %v", err)
				return
			}
			px.Listener = ln
			px.Start()
		})
	})
	installAgentRunningReactor(t, h.cs)

	spec := testSandboxSpec()
	spec.RunID = h.runID
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sb, err := h.d.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if _, err := h.d.Exec(ctx, sb.Ref, []string{"sh", "-c", "echo " + marker}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	pod, err := h.cs.CoreV1().Pods(testNamespace).Get(ctx, sb.Ref, metav1.GetOptions{})
	if err != nil || len(pod.Spec.EphemeralContainers) != 1 {
		t.Fatalf("agent pod: %v", err)
	}
	runAgentLocally(t, rec, px, pod.Spec.EphemeralContainers[0].Command)

	rc, err := store.OpenCast(ctx, spec.RunID.String())
	if err != nil {
		t.Fatalf("no recording retrievable for the short run (%v): the agent started before its proxy served", err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil || !strings.Contains(string(got), marker) {
		t.Fatalf("recording %q (%v) does not hold the run's output %q", got, err, marker)
	}
}

// buildWardynRec builds the real recorder for this host.
func buildWardynRec(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "wardyn-rec")
	// The real recorder, not a stand-in: what it uploads, and when, is what the test reads back.
	build := exec.Command("go", "build", "-o", bin, "github.com/cjohnstoniv/wardyn/cmd/wardyn-rec")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build wardyn-rec: %v\n%s", err, out)
	}
	return bin
}

// runAgentLocally runs the ephemeral container's Command here: wardyn-rec is the built binary, its
// cast directory a temp dir, and the upload URL's wardyn-proxy host the proxy stand-in's address, since
// the recorder uploads to that host directly and never through HTTP_PROXY. PATH holds only sh, so
// wardyn-rec records to a plain log (no asciinema), as the conformance image does.
func runAgentLocally(t *testing.T, rec string, px *httptest.Server, command []string) {
	t.Helper()
	if len(command) == 0 || command[0] != "wardyn-rec" {
		t.Fatalf("the agent's command is not the recorder: %q", command)
	}
	argv := append([]string{rec}, command[1:]...)
	for i := range argv[:len(argv)-1] {
		if argv[i] == "-cast-dir" {
			argv[i+1] = t.TempDir()
		}
		if argv[i] == "-upload-url" {
			u, err := url.Parse(argv[i+1])
			if err != nil || u.Hostname() != "wardyn-proxy" {
				t.Fatalf("upload URL %q does not name the run's proxy (%v)", argv[i+1], err)
			}
			u.Host = px.Listener.Addr().String()
			argv[i+1] = u.String()
		}
	}
	path := t.TempDir()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sh, filepath.Join(path, "sh")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = []string{"PATH=" + path, "HTTP_PROXY=" + px.URL, "http_proxy=" + px.URL}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("agent: %v\n%s", err, out)
	}
}
