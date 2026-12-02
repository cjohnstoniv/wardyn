// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker && vm

package vm

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
)

// The conformance fake control plane answers a forward in the shape the run's proxy takes as a committed batch.
// Without this its bare 202 became a 502 and the sensor could never be ready. It needs no KVM, only a Go toolchain.
func TestFakeControlPlaneAnswer(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go toolchain to build the recorder")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(fakeControlPlane), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "recorder")
	if out, err := exec.Command(goBin, "build", "-o", bin, filepath.Join(dir, "main.go")).CombinedOutput(); err != nil {
		t.Fatalf("build the recorder: %v\n%s", err, out)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(), "ADDR="+addr, "LOG="+filepath.Join(dir, "log"))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	post := func(path, body string) (int, []byte) {
		var lastErr error
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			resp, err := http.Post("http://"+addr+path, "application/json", strings.NewReader(body))
			if err != nil {
				lastErr = err
				continue
			}
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			return resp.StatusCode, b
		}
		t.Fatalf("the recorder did not answer: %v", lastErr)
		return 0, nil
	}
	ev := `{"action":"kernel.process.exec","outcome":"success","target":"/bin/sh","data":{}}`
	for n := 1; n <= 3; n++ {
		body := `{"events":[` + strings.TrimSuffix(strings.Repeat(ev+",", n), ",") + `],"probe":true}`
		status, answer := post("/api/v1/internal/guest-sensor", body)
		if !proxy.GuestBatchCommitted(status, answer, n) {
			t.Fatalf("%d events: the recorder answered %d %q, which the proxy does not take as committed", n, status, answer)
		}
		if proxy.GuestBatchCommitted(status, answer, n+1) {
			t.Fatalf("%d events: the answer %q also passes for %d", n, answer, n+1)
		}
	}
	status, answer := post("/api/v1/internal/guest-sensor/silence", `{"reason":"no_heartbeat"}`)
	if status != http.StatusCreated || !bytes.Contains(answer, []byte(`"recorded":true`)) {
		t.Fatalf("the silence door answered %d %q, want 201 recorded", status, answer)
	}
}
