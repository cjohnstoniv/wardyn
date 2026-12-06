// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// TestPQEvidence_NonGoClientGroupIsRecorded: a custom image's client is not Go. curl (OpenSSL, or whatever TLS
// library the host's curl uses) through a terminated tunnel gets its own negotiated group recorded as
// agent_tls_group. Skipped where curl is absent, unless WARDYN_REQUIRE_INTEROP is set (hosted CI), where that fails.
func TestPQEvidence_NonGoClientGroupIsRecorded(t *testing.T) {
	curl, err := exec.LookPath("curl")
	if err != nil {
		if os.Getenv("WARDYN_REQUIRE_INTEROP") != "" {
			t.Fatal("WARDYN_REQUIRE_INTEROP is set and there is no curl on this host")
		}
		t.Skip("no curl on this host")
	}
	up, _ := pqUpstream(t, nil)
	p, caPEM := pqMITMProxy(t, up, false)
	srv := httptest.NewServer(p)
	defer srv.Close()
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(curl, "-sS", "--max-time", "15", "-o", "/dev/null", "-w", "%{http_code}", "-x", srv.URL,
		"--cacert", caFile, "-H", "Content-Type: application/json", "--data", anthropicMessagesBody("hi"),
		"https://"+anthropicHost+"/v1/messages")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "200" {
		t.Fatalf("curl: %v: %s", err, out)
	}
	var groups []string
	for _, d := range pqRows(p) {
		if d.Decision == egress.Allow && d.Request.Method == http.MethodPost {
			groups = append(groups, d.AgentTLSGroup)
		}
	}
	if len(groups) == 0 {
		t.Fatal("curl's request wrote no allow row")
	}
	for _, g := range groups {
		if g == "" || g == egress.TLSGroupUnknown || g == egress.TLSGroupPlaintext || strings.HasPrefix(g, "CurveID(") {
			t.Fatalf("agent_tls_group = %q, want the group curl negotiated", g)
		}
	}
	t.Logf("curl negotiated %s", groups[0])
}
