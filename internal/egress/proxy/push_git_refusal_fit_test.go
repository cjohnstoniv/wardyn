// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
)

// A refusal git could not read as a report-status answer (a line past one pkt-line, or a ref git's
// ref-name rule refuses) is answered with a 403 and the refusal text instead.
func TestWriteADOGitRefusal_A403WhenTheRefusalCannotBeRead(t *testing.T) {
	const msg = "Wardyn's git broker: refused"
	caps := []string{"report-status", "side-band-64k"}
	for name, ref := range map[string]string{
		"a ref past a pkt-line": "refs/heads/" + strings.Repeat("a", 65520),
		"a space in the ref":    "refs/heads/a b",
		"a tilde in the ref":    "refs/heads/x~1",
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeADOGitRefusal(rec, &adoGitPush{refs: []string{ref}, caps: caps}, msg)
			if rec.Code != http.StatusForbidden || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") {
				t.Errorf("status %d, content type %q, want 403 text/plain", rec.Code, rec.Header().Get("Content-Type"))
			}
		})
	}
	t.Run("a readable ref is still a report-status answer", func(t *testing.T) {
		rec := httptest.NewRecorder()
		writeADOGitRefusal(rec, &adoGitPush{refs: []string{"refs/heads/ok"}, caps: caps}, msg)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/x-git-receive-pack-result" ||
			!strings.Contains(rec.Body.String(), "ng refs/heads/ok ") {
			t.Errorf("status %d, content type %q, body %q, want a 200 receive-pack result naming the ref",
				rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
		}
	})
}

// postRawPush commits an edit under src/ on the run's clone and sends one receive-pack POST for the
// run's branch through the run's broker, with a real pack and no report-status capability. It returns
// the answer.
func postRawPush(t *testing.T, r *forgeRun, path string) (int, string) {
	t.Helper()
	rev := func() string {
		cmd := exec.Command("git", "rev-parse", "HEAD")
		cmd.Dir, cmd.Env = r.work, gitEnv()
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	base := rev()
	r.editMain(t, "no report-status")
	tip := rev()
	pk := exec.Command("git", "pack-objects", "--revs", "--stdout")
	pk.Dir, pk.Env, pk.Stdin = r.work, gitEnv(), strings.NewReader(tip+"\n^"+base+"\n")
	pack, err := pk.Output()
	if err != nil {
		t.Fatal(err)
	}
	body := pktLine(zeroOID+" "+tip+" "+r.ref+"\x00side-band-64k\n") + "0000" + string(pack)
	resp, err := http.Post(r.brokerURL+path, "application/x-git-receive-pack-request", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// A held push that did not ask for report-status is refused with a 403 carrying the reason.
func TestPushHold_ANoReportPushIsA403_AppLane(t *testing.T) {
	r := newForgeRunSpec(t, "", reviewSpec(1, []string{"src/**"}), ordinaryRepo, []string{"--depth", "1"})
	r.p.pushHolds.unattended = true
	code, body := postRawPush(t, r, "/wardyn/gh/octocat/hello-world/git-receive-pack")
	if code != http.StatusForbidden || !strings.Contains(body, "this run is unattended") {
		t.Fatalf("status %d body %q, want a 403 naming the unattended refusal", code, body)
	}
	if r.landed(t) {
		t.Error("the refused push landed on the forge")
	}
}

func TestPushHold_ANoReportPushIsA403_TokenLane(t *testing.T) {
	r := newForgeRunSpec(t, "gitlab.com", reviewSpec(1, []string{"src/**"}), ordinaryRepo, []string{"--depth", "1"})
	r.p.pushHolds.unattended = true
	code, body := postRawPush(t, r, "/wardyn/git/gitlab.com/octocat/hello-world.git/git-receive-pack")
	if code != http.StatusForbidden || !strings.Contains(body, "this run is unattended") {
		t.Fatalf("status %d body %q, want a 403 naming the unattended refusal", code, body)
	}
	if r.landed(t) {
		t.Error("the refused push landed on the forge")
	}
}
