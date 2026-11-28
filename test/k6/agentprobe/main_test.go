// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestMain lets the test binary stand in for the probe: fail() calls os.Exit, so each case runs the
// probe as a separate process, with the exit code and the output the conformance suite reads.
func TestMain(m *testing.M) {
	if os.Getenv("AGENTPROBE_AS_MAIN") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// runProbe runs h2watch against addr and returns its combined output and exit code.
func runProbe(t *testing.T, addr, seconds string) (string, int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "h2watch", addr, "probe.test", seconds)
	cmd.Env = append(os.Environ(), "AGENTPROBE_AS_MAIN=1")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { done <- cmd.Wait() }()
	var err error
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("probe did not end within 30s: %s", out.String())
	}
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatal(err)
		}
		code = ee.ExitCode()
	}
	return out.String(), code
}

func TestH2watchRefusedAfterConnect(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	out, code := runProbe(t, ln.Addr().String(), "1")
	if code != 3 {
		t.Fatalf("exit %d, want 3: %s", code, out)
	}
	if !strings.Contains(out, "agentprobe: attempt "+ln.Addr().String()+"\n") || !strings.Contains(out, "agentprobe: refused-after-connect ") {
		t.Fatalf("want the attempt and refused-after-connect lines: %s", out)
	}
}

func TestH2watchDialFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // nothing listens here now
	out, code := runProbe(t, addr, "1")
	if code != 2 {
		t.Fatalf("exit %d, want 2: %s", code, out)
	}
	if !strings.Contains(out, "agentprobe: dial: ") || strings.Contains(out, "refused-after-connect") {
		t.Fatalf("want a dial failure line only: %s", out)
	}
}

func TestH2watchProto(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer srv.Close()
	out, code := runProbe(t, strings.TrimPrefix(srv.URL, "https://"), "1")
	if code != 0 {
		t.Fatalf("exit %d, want 0: %s", code, out)
	}
	if !strings.Contains(out, "\nproto ") && !strings.HasPrefix(out, "proto ") {
		t.Fatalf("want a proto line: %s", out)
	}
	if strings.Contains(out, "refused-after-connect") {
		t.Fatalf("a served connection must not report a refusal: %s", out)
	}
}
