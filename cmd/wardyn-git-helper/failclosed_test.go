// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestAuthUnreadableSecretFileFailsClosed: a caller-auth secret file that is
// present but unreadable (mode 0000) means the gate is provisioned and cannot
// be checked, so the helper refuses — no mint, no token — even for a caller
// presenting the right secret. Treating it as "not provisioned" would open the
// gate to any caller.
func TestAuthUnreadableSecretFileFailsClosed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a 0000 file; the unreadable arm cannot be reached")
	}
	const secret = "per-run-secret"
	sf := writeTempSecret(t, secret)
	if err := os.Chmod(sf, 0); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(sf, 0o600) })

	if _, provisioned, err := loadExpectedSecret(sf); !provisioned || err == nil {
		t.Fatalf("loadExpectedSecret(0000 file) = provisioned %v, err %v; want provisioned with an error", provisioned, err)
	}

	var minted atomic.Bool
	fp := newFakeProxy(t, authMintMux(&minted, "ghs_should_not_mint"))
	t.Setenv("WARDYN_PROXY_URL", fp.URL())
	t.Setenv("WARDYN_GITHUB_GRANT_ID", "")
	t.Setenv("WARDYN_GIT_PAT_GRANTS", `{"github.com":"grant-auth"}`)
	t.Setenv("WARDYN_GIT_HELPER_SECRET", secret)

	ok, reason := authenticateCaller(sf)
	if ok || !strings.Contains(reason, "unreadable") {
		t.Fatalf("authenticateCaller(0000 file) = (%v, %q), want refused as unreadable", ok, reason)
	}

	var stdout, stderr bytes.Buffer
	if err := run("get", sf, strings.NewReader("protocol=https\nhost=github.com\n\n"), &stdout, &stderr); err != nil {
		t.Fatalf("a refused caller must not error git, got: %v", err)
	}
	if strings.Contains(stdout.String(), "password=") {
		t.Errorf("an unreadable secret file must yield no token, got stdout: %q", stdout.String())
	}
	if minted.Load() {
		t.Error("the helper minted although the provisioned secret could not be read")
	}
}

// TestAuthEmptySecretFileIsNotProvisioned pins the other documented arm: an
// empty (or whitespace-only) file means no gate is configured for this run.
func TestAuthEmptySecretFileIsNotProvisioned(t *testing.T) {
	for _, content := range []string{"", " \n\t\n"} {
		sf := writeTempSecret(t, content)
		secret, provisioned, err := loadExpectedSecret(sf)
		if provisioned || err != nil || secret != "" {
			t.Errorf("loadExpectedSecret(%q) = (%q, %v, %v), want not provisioned", content, secret, provisioned, err)
		}
		t.Setenv("WARDYN_GIT_HELPER_SECRET", "")
		if ok, reason := authenticateCaller(sf); !ok {
			t.Errorf("authenticateCaller(empty file %q) refused (%q); an empty file is no gate", content, reason)
		}
	}
}

// mintApprovalProxy answers the first mint with 409 pending on approvalID,
// every poll with pollState, and any later mint with remint (nil: a second 409
// pending, which carries no token).
func mintApprovalProxy(t *testing.T, approvalID, pollState string, remint any) *httptest.Server {
	t.Helper()
	var mints atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/wardyn/v1/credentials/mint", func(w http.ResponseWriter, r *http.Request) {
		if mints.Add(1) == 1 || remint == nil {
			writeJSON(w, http.StatusConflict, pendingResponse{Code: mintConflictPending, ApprovalID: approvalID})
			return
		}
		writeJSON(w, http.StatusOK, remint)
	})
	mux.HandleFunc("/wardyn/v1/approvals/"+approvalID, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, approvalResponse{ID: approvalID, State: pollState})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestMintWithApproval_TerminalArms: every terminal poll state ends the wait at
// the first poll with its own sentence, rather than falling into the default
// "keep polling" arm and blocking git until the timeout. CANCELLED is the one
// a killed run depends on. A re-mint that comes back without a token after
// APPROVED is refused, never emitted as an empty credential.
func TestMintWithApproval_TerminalArms(t *testing.T) {
	const approvalTimeout = 8 * time.Second // > pollInterval, < two polls past it
	for _, tc := range []struct {
		name, state string
		remint      any
		want        string
	}{
		{"denied", "DENIED", nil, "was denied by the operator"},
		{"expired", "EXPIRED", nil, "expired before a decision was made"},
		{"cancelled", "CANCELLED", nil, "was cancelled: the run ended before anyone decided it"},
		{"re-mint pending again", "APPROVED", nil, "re-mint after approval returned no token"},
		{"re-mint 200 without token", "APPROVED", mintResponse{Kind: "git_pat"}, "re-mint after approval: mint response missing token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := mintApprovalProxy(t, "ap-"+tc.state, tc.state, tc.remint)
			start := time.Now()
			tok, _, err := mintWithApproval(context.Background(), srv.Client(), srv.URL, "grant", approvalTimeout, io.Discard)
			if err == nil || tok != "" {
				t.Fatalf("mintWithApproval = (%q, %v), want no token and an error", tok, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %q, want it to contain %q", err, tc.want)
			}
			if elapsed := time.Since(start); elapsed > pollInterval+2*time.Second {
				t.Fatalf("a terminal %s took %s; it must end at the first poll, not wait out the timeout", tc.state, elapsed)
			}
		})
	}

	t.Run("409 without approval_id", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusConflict, pendingResponse{Code: mintConflictPending})
		}))
		t.Cleanup(srv.Close)
		tok, _, err := mintWithApproval(context.Background(), srv.Client(), srv.URL, "grant", approvalTimeout, io.Discard)
		if tok != "" || err == nil || !strings.Contains(err.Error(), "409 without approval_id") {
			t.Fatalf("mintWithApproval = (%q, %v), want the missing approval_id refusal", tok, err)
		}
	})
}

// TestMintWithApproval_AlreadyMintedHintNamesTheCLI pins the spelling of the
// command the helper tells the operator to run when a second git operation
// meets a single-use grant: it is shown at the moment a credential lease is
// decided, so it must be the live `approval approve` verb.
func TestMintWithApproval_AlreadyMintedHintNamesTheCLI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusConflict, pendingResponse{Code: mintConflictAlreadyMinted})
	}))
	t.Cleanup(srv.Close)
	_, _, err := mintWithApproval(context.Background(), srv.Client(), srv.URL, "grant", time.Second, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "`wardyn approval approve <id> --scope run`") {
		t.Fatalf("err = %v, want the `wardyn approval approve <id> --scope run` hint", err)
	}
}

// policyClosedApprovalID and policyClosedPoll are the exact id and JSON the control plane's sandbox approval view
// gives for a credential approval the system cancelled for a changed policy (internal/api
// TestSandboxApprovalView_PolicyClosed pins the same bytes).
const (
	replacementA = "11111111-1111-4111-8111-111111111111"
	replacementB = "22222222-2222-4222-8222-222222222222"
)

const (
	policyClosedApprovalID = "5e2f0c9a-6b1d-4a83-9c47-0d1e2f3a4b5c"
	policyClosedPoll       = `{"id":"` + policyClosedApprovalID + `","kind":"credential","state":"CANCELLED","policy_closed":true}`
)

// scriptedMintProxy serves the mint route from a script of answers (the last repeats) and each approval id's poll
// route from a handler. mints counts the mint calls.
func scriptedMintProxy(t *testing.T, mints []func(http.ResponseWriter), polls map[string]http.HandlerFunc) (*httptest.Server, func() int) {
	t.Helper()
	var mu sync.Mutex
	n := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/wardyn/v1/credentials/mint", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		i := min(n, len(mints)-1)
		n++
		mu.Unlock()
		mints[i](w)
	})
	for id, h := range polls {
		mux.HandleFunc("/wardyn/v1/approvals/"+id, h)
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, func() int { mu.Lock(); defer mu.Unlock(); return n }
}

func pendingOn(id string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		writeJSON(w, http.StatusConflict, pendingResponse{Code: mintConflictPending, ApprovalID: id})
	}
}

func tokenAnswer(token string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		writeJSON(w, http.StatusOK, mintResponse{Kind: "git_pat", Token: token, Username: "u", JTI: "j"})
	}
}

func pollState(id, state string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, approvalResponse{ID: id, State: state})
	}
}

// TestMintWithApproval_FollowsAReplacement: the approval is APPROVED but the re-mint answers 409 pending for another
// id (the policy changed under it). The helper tells the operator on stderr, waits on the replacement, and mints
// when that is approved. A same-id 409 stays terminal (TestMintWithApproval_TerminalArms).
func TestMintWithApproval_FollowsAReplacement(t *testing.T) {
	t.Parallel()
	srv, mints := scriptedMintProxy(t,
		[]func(http.ResponseWriter){pendingOn(replacementA), pendingOn(replacementB), tokenAnswer("pat-after-replacement")},
		map[string]http.HandlerFunc{replacementA: pollState(replacementA, "APPROVED"), replacementB: pollState(replacementB, "APPROVED")})
	var stderr bytes.Buffer
	tok, user, err := mintWithApproval(context.Background(), srv.Client(), srv.URL, "grant", 30*time.Second, &stderr)
	if err != nil || tok != "pat-after-replacement" || user != "u" {
		t.Fatalf("mintWithApproval = (%q, %q, %v), want the token minted under the replacement", tok, user, err)
	}
	want := "wardyn-git-helper: approval " + replacementA + " was closed because the policy changed; waiting on " + replacementB + "\n"
	if !strings.Contains(stderr.String(), want) || mints() != 3 {
		t.Fatalf("stderr %q, %d mints; want the line %q and 3 mints", stderr.String(), mints(), want)
	}
}

// TestMintWithApproval_PolicyClosedCancelIsMintedAgain: a CANCELLED poll answer flagged policy_closed (the control
// plane's exact JSON) is asked again. A 200 is the token; a 409 for another id is followed; any other answer says the
// re-mint failed and why, never that the run ended (it has not).
func TestMintWithApproval_PolicyClosedCancelIsMintedAgain(t *testing.T) {
	closedPoll := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(policyClosedPoll))
	}
	t.Run("a token", func(t *testing.T) {
		t.Parallel()
		srv, mints := scriptedMintProxy(t, []func(http.ResponseWriter){pendingOn(policyClosedApprovalID), tokenAnswer("pat-again")},
			map[string]http.HandlerFunc{policyClosedApprovalID: closedPoll})
		tok, _, err := mintWithApproval(context.Background(), srv.Client(), srv.URL, "grant", 30*time.Second, io.Discard)
		if err != nil || tok != "pat-again" || mints() != 2 {
			t.Fatalf("mintWithApproval = (%q, %v) after %d mints, want the token from one more mint", tok, err, mints())
		}
	})
	t.Run("the replacement is followed", func(t *testing.T) {
		t.Parallel()
		srv, _ := scriptedMintProxy(t,
			[]func(http.ResponseWriter){pendingOn(policyClosedApprovalID), pendingOn(replacementB), tokenAnswer("pat-second")},
			map[string]http.HandlerFunc{policyClosedApprovalID: closedPoll, replacementB: pollState(replacementB, "APPROVED")})
		var stderr bytes.Buffer
		tok, _, err := mintWithApproval(context.Background(), srv.Client(), srv.URL, "grant", 30*time.Second, &stderr)
		if err != nil || tok != "pat-second" || !strings.Contains(stderr.String(), "waiting on "+replacementB) {
			t.Fatalf("mintWithApproval = (%q, %v), stderr %q; want the replacement followed to a token", tok, err, stderr.String())
		}
	})
	t.Run("a denial is reported as the denial", func(t *testing.T) {
		t.Parallel()
		denied := func(w http.ResponseWriter) {
			writeJSON(w, http.StatusConflict, pendingResponse{Code: mintConflictDenied, ApprovalID: "ap-other", Denied: true, Reason: "no"})
		}
		srv, _ := scriptedMintProxy(t, []func(http.ResponseWriter){pendingOn(policyClosedApprovalID), denied},
			map[string]http.HandlerFunc{policyClosedApprovalID: closedPoll})
		_, _, err := mintWithApproval(context.Background(), srv.Client(), srv.URL, "grant", 30*time.Second, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "closed because the policy changed; asking again failed: credential grant denied: no") ||
			strings.Contains(err.Error(), "the run ended") {
			t.Fatalf("err = %v, want the policy-closed re-mint's denial, not the run-ended sentence", err)
		}
	})
}

// TestMintWithApproval_ReplacementKeepsTheOriginalDeadline: following a replacement never resets the clock, and the
// deadline rides every request: a poll of the replacement that never answers is cut at the original deadline.
func TestMintWithApproval_ReplacementKeepsTheOriginalDeadline(t *testing.T) {
	t.Parallel()
	hang := func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	srv, _ := scriptedMintProxy(t, []func(http.ResponseWriter){pendingOn(replacementA), pendingOn(replacementB)},
		map[string]http.HandlerFunc{replacementA: pollState(replacementA, "APPROVED"), replacementB: hang})
	const budget = 5 * time.Second // the first poll comes at pollInterval, the replacement's poll hangs
	start := time.Now()
	_, _, err := mintWithApproval(context.Background(), srv.Client(), srv.URL, "grant", budget, io.Discard)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "timed out waiting for approval "+replacementB) {
		t.Fatalf("err = %v, want the timeout naming the replacement", err)
	}
	if elapsed < budget-500*time.Millisecond || elapsed > budget+2*time.Second {
		t.Fatalf("waited %s, want about the original %s", elapsed, budget)
	}
}

// TestMintWithApproval_NoReplacementWithoutARealPendingAnswer: a re-mint 409 is a replacement only when it is the real
// pending answer (code pending, no denial) naming a valid, nonzero approval id other than the current one. Every
// other shape ends in a terminal error, on both paths: after an APPROVED poll, and after a CANCELLED poll
// flagged policy_closed. Nothing is followed, and only one re-mint is made.
func TestMintWithApproval_NoReplacementWithoutARealPendingAnswer(t *testing.T) {
	const zero = "00000000-0000-0000-0000-000000000000"
	closedPoll := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(policyClosedPoll))
	}
	for _, c := range []struct {
		name  string
		body  pendingResponse
		first func(canonical string) string // how the first answer spells the current id: nil as it is
	}{
		{"pending and denied", pendingResponse{Code: mintConflictPending, ApprovalID: replacementB, Denied: true, Reason: "no"}, nil},
		{"an unknown code", pendingResponse{Code: "something_else", ApprovalID: replacementB}, nil},
		{"no code", pendingResponse{ApprovalID: replacementB}, nil},
		{"the zero id", pendingResponse{Code: mintConflictPending, ApprovalID: zero}, nil},
		{"the same id", pendingResponse{Code: mintConflictPending, ApprovalID: "CURRENT"}, nil},
		{"the same id, the first spelled compact", pendingResponse{Code: mintConflictPending, ApprovalID: "CURRENT"},
			func(c string) string { return strings.ReplaceAll(c, "-", "") }},
		{"the same id, the first spelled as a URN", pendingResponse{Code: mintConflictPending, ApprovalID: "CURRENT"},
			func(c string) string { return "urn:uuid:" + c }},
		{"an id that is not a uuid", pendingResponse{Code: mintConflictPending, ApprovalID: "ap-second"}, nil},
		{"no id", pendingResponse{Code: mintConflictPending}, nil},
	} {
		for _, path := range []string{"approved", "policy closed"} {
			t.Run(c.name+"/"+path, func(t *testing.T) {
				t.Parallel()
				canonical, want := replacementA, "re-mint after approval returned no token"
				if path == "policy closed" {
					canonical, want = policyClosedApprovalID, "closed because the policy changed; asking again returned no token"
				}
				current := canonical
				if c.first != nil {
					current = c.first(canonical)
				}
				poll := pollState(current, "APPROVED")
				if path == "policy closed" {
					poll = closedPoll
				}
				body := c.body
				if body.ApprovalID == "CURRENT" {
					body.ApprovalID = canonical // the 409 names the same approval in its canonical spelling
				}
				polls := map[string]http.HandlerFunc{current: poll}
				if body.ApprovalID != "" && body.ApprovalID != current {
					polls[body.ApprovalID] = pollState(body.ApprovalID, "APPROVED") // were it followed, it would mint
				}
				srv, mints := scriptedMintProxy(t,
					[]func(http.ResponseWriter){
						pendingOn(current),
						func(w http.ResponseWriter) { writeJSON(w, http.StatusConflict, body) },
					}, polls)
				var stderr bytes.Buffer
				tok, _, err := mintWithApproval(context.Background(), srv.Client(), srv.URL, "grant", 30*time.Second, &stderr)
				if tok != "" || err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("mintWithApproval = (%q, %v), want no token and %q", tok, err, want)
				}
				if mints() != 2 || strings.Contains(stderr.String(), "waiting on") {
					t.Fatalf("%d mints, stderr %q; want 2 mints and nothing followed", mints(), stderr.String())
				}
			})
		}
	}
}
