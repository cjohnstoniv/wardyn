// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// exitCodeFor is the process-exit taxonomy CI branches on. These pin each
// branch: a run outcome (*exitError) wins over everything, then API errors map
// by status class, then a transport (*url.Error) failure, then the catch-all.

func TestExitCodeFor_ClientErrorIs3(t *testing.T) {
	err := &sdk.APIError{Status: 404}
	if got := exitCodeFor(err); got != 3 {
		t.Errorf("exitCodeFor(404) = %d, want 3", got)
	}
	// A wrapped 4xx must still resolve through errors.As.
	if got := exitCodeFor(fmt.Errorf("poll: %w", err)); got != 3 {
		t.Errorf("exitCodeFor(wrapped 404) = %d, want 3", got)
	}
}

func TestExitCodeFor_ServerErrorIs4(t *testing.T) {
	err := &sdk.APIError{Status: 503}
	if got := exitCodeFor(err); got != 4 {
		t.Errorf("exitCodeFor(503) = %d, want 4", got)
	}
}

func TestExitCodeFor_AuthIs2(t *testing.T) {
	for _, code := range []int{401, 403} {
		err := &sdk.APIError{Status: code}
		if got := exitCodeFor(err); got != 2 {
			t.Errorf("exitCodeFor(%d) = %d, want 2", code, got)
		}
	}
}

func TestExitCodeFor_NetworkUnreachableIs5(t *testing.T) {
	// A real refused connection: the client's transport returns a *url.Error,
	// which do() wraps — exitCodeFor must still see it via errors.As. Port 1 on
	// loopback refuses immediately (no timeout wait).
	c := &sdk.Client{BaseURL: "http://127.0.0.1:1"}
	_, err := c.ListRuns(context.Background())
	if err == nil {
		t.Fatal("expected a transport error dialing 127.0.0.1:1, got nil")
	}
	var ue *url.Error
	if !errors.As(err, &ue) {
		t.Fatalf("err = %v, want a *url.Error in the chain", err)
	}
	if got := exitCodeFor(err); got != 5 {
		t.Errorf("exitCodeFor(transport error) = %d, want 5", got)
	}
}

func TestExitCodeFor_ExitErrorWins(t *testing.T) {
	// An *exitError wrapping an API 500 must yield the exitError's code, NOT the
	// apiError's server-class 4 — the run outcome from --wait always wins.
	err := &exitError{code: 42, err: &sdk.APIError{Status: 500}}
	if got := exitCodeFor(err); got != 42 {
		t.Errorf("exitCodeFor(exitError over apiError) = %d, want 42 (exitError wins)", got)
	}
}

func TestExitCodeFor_UnknownIs1(t *testing.T) {
	if got := exitCodeFor(errors.New("something else entirely")); got != 1 {
		t.Errorf("exitCodeFor(plain error) = %d, want 1", got)
	}
}

// A down daemon must get a recovery hint appended; a reached-but-erroring server
// must not. dialHint keys on the transport-failure class (*url.Error) so a real
// refused connection carries the "is wardynd running?" nudge while a typed API
// error (we did reach wardynd) stays silent.
func TestDialHint_RefusedVsAPI(t *testing.T) {
	// Real refused connection (port 1 on loopback refuses immediately).
	c := &sdk.Client{BaseURL: "http://127.0.0.1:1"}
	_, err := c.ListRuns(context.Background())
	if err == nil {
		t.Fatal("expected a transport error dialing 127.0.0.1:1, got nil")
	}
	if hint := dialHint(err); !strings.Contains(hint, "is wardynd running?") {
		t.Errorf("dialHint(refused) = %q, want it to carry the recovery hint", hint)
	}
	// `wardyn setup` is a subcommand group, so a bare invocation prints
	// help and exits 0 — it never starts wardynd, so the recovery hint must
	// not send an operator there. `make setup` is a live alternative.
	// (Every group has a help-only RunE so a mistyped subcommand exits
	// non-zero; the bare invocation still succeeds, and
	// TestBareGroupStillPrintsHelpAndSucceeds pins that.)
	if hint := dialHint(err); strings.Contains(hint, "`wardyn setup`") {
		t.Errorf("dialHint(refused) = %q, must not point at `wardyn setup` (a dead end: it only prints help)", hint)
	}
	if hint := dialHint(err); !strings.Contains(hint, "make setup") {
		t.Errorf("dialHint(refused) = %q, want a working recovery command (make setup)", hint)
	}
	// A reached server returning a non-auth API error must not get a hint.
	if hint := dialHint(&sdk.APIError{Status: 500}); hint != "" {
		t.Errorf("dialHint(APIError 500) = %q, want empty (server was reached)", hint)
	}
	// A 401 gets the token hint (compose stack boots with a token set, so a
	// tokenless first contact reaches the daemon and is refused).
	if hint := dialHint(&sdk.APIError{Status: 401, Body: `{"error":"missing bearer token"}`}); !strings.Contains(hint, "WARDYN_ADMIN_TOKEN") {
		t.Errorf("dialHint(APIError 401) = %q, want the --token/WARDYN_ADMIN_TOKEN hint", hint)
	}
	// No `wardyn setup` subcommand prints a token: the hint names only where the compose token is.
	if hint := dialHint(&sdk.APIError{Status: 401}); strings.Contains(hint, "wardyn setup") || !strings.Contains(hint, "deploy/compose/README.md") {
		t.Errorf("dialHint(APIError 401) = %q, want deploy/compose/README.md and no `wardyn setup`", hint)
	}
	if hint := dialHint(fmt.Errorf("list: %w", &sdk.APIError{Status: 401})); !strings.Contains(hint, "WARDYN_ADMIN_TOKEN") {
		t.Errorf("dialHint(wrapped 401) = %q, want the token hint via errors.As", hint)
	}
	// PersistentPreRun resolves --token's default from
	// WARDYN_ADMIN_TOKEN OR WARDYN_TOKEN (rootCmd below) — the 401 hint must
	// name BOTH ways to supply one, not just the first.
	if hint := dialHint(&sdk.APIError{Status: 401}); !strings.Contains(hint, "WARDYN_TOKEN") {
		t.Errorf("dialHint(APIError 401) = %q, want it to also name WARDYN_TOKEN (the fallback env var)", hint)
	}
	// Wrapped transport errors must still resolve through errors.As.
	if hint := dialHint(fmt.Errorf("poll: %w", err)); !strings.Contains(hint, "is wardynd running?") {
		t.Errorf("dialHint(wrapped refused) = %q, want the recovery hint", hint)
	}
}

// The CLI owns the "wardyn:" prefix (main() prints `wardyn: <err>`); the SDK
// must not also prefix its errors, or the composed line doubles up
// ("wardyn: wardyn: ..."). This pins the single-prefix contract at the seam
// main() actually uses.
func TestErrorLine_SinglePrefix(t *testing.T) {
	for _, err := range []error{
		&sdk.APIError{Status: 400, Body: `{"error":"bad request"}`},
		fmt.Errorf("http: %w", errors.New("connection refused")),
	} {
		line := fmt.Sprintf("wardyn: %s", err) // exactly what main() prints
		if strings.Contains(line, "wardyn: wardyn:") {
			t.Errorf("doubled prefix in %q", line)
		}
		if strings.Count(line, "wardyn:") != 1 {
			t.Errorf("want exactly one 'wardyn:' prefix, got %q", line)
		}
	}
}

// The admin bearer over plain http:// to a remote host is a cleartext
// fleet-wide credential; loopback and https are the normal, silent cases.
func TestWarnPlaintextToken(t *testing.T) {
	for _, tc := range []struct {
		url, token string
		wantWarn   bool
	}{
		{"http://wardyn.corp.example:8080", "tok", true},
		{"http://10.1.2.3:8080", "tok", true},
		{"http://localhost:8080", "tok", false},
		{"http://127.0.0.1:8080", "tok", false},
		{"http://[::1]:8080", "tok", false},
		{"https://wardyn.corp.example", "tok", false},
		{"http://wardyn.corp.example", "", false}, // no token, nothing to leak
	} {
		var b strings.Builder
		warnPlaintextToken(&b, tc.url, tc.token)
		if got := b.Len() > 0; got != tc.wantWarn {
			t.Errorf("warnPlaintextToken(%q, token=%q) warned=%v, want %v (got %q)",
				tc.url, tc.token, got, tc.wantWarn, b.String())
		}
	}
}

// The whole status taxonomy in one table, so no class falls through to 1.
// pkg/client mints an *sdk.APIError for every non-2xx (client.go: `StatusCode
// < 200 || > 299`), 3xx included — the CLI's client returns a redirect rather
// than following it (noRedirect) — so an interposed proxy's 302 must not land on the catch-all 1, the code docs/CI.md
// reserves for a FAILED run's own task exit code. Every typed API error is a
// request-level failure and must classify as 2/3/4.
func TestExitCodeFor_EveryStatusClass(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   int
	}{
		{300, 3}, {304, 3}, {302, 3}, // unfollowed redirect: request-level, not the run's code
		{401, 2}, {403, 2},
		{400, 3}, {404, 3}, {409, 3}, {429, 3},
		{500, 4}, {503, 4},
	} {
		err := &sdk.APIError{Status: tc.status, Body: "x"}
		if got := exitCodeFor(err); got != tc.want {
			t.Errorf("exitCodeFor(APIError %d) = %d, want %d", tc.status, got, tc.want)
		}
		// Wrapped must classify identically (callers wrap with %w).
		if got := exitCodeFor(fmt.Errorf("call: %w", err)); got != tc.want {
			t.Errorf("exitCodeFor(wrapped APIError %d) = %d, want %d", tc.status, got, tc.want)
		}
	}
	// A 2xx whose body doesn't decode is NOT an APIError — it stays on the
	// catch-all 1, which docs/CI.md's `1` row now names explicitly.
	if got := exitCodeFor(fmt.Errorf("decode response: %w", errors.New("json: cannot unmarshal object"))); got != 1 {
		t.Errorf("exitCodeFor(decode error) = %d, want 1", got)
	}
}

// the admin bearer must never reach --help or a usage dump
//
// cobra prints `(default "<value>")` for every non-empty string flag default,
// so seeding --token's DEFAULT from WARDYN_ADMIN_TOKEN/WARDYN_TOKEN put the
// fleet-wide bearer in `wardyn --help`, in the usage block every structural
// error prints, and therefore in any terminal capture, CI log or screenshot of
// one. The env value is resolved where the token is USED, not where the flag is
// declared, so the flag's printed default stays empty.

func TestRootUsageNeverPrintsTheAdminToken(t *testing.T) {
	const secret = "s3cr3t-admin-bearer-DO-NOT-LOG"
	for _, env := range []string{"WARDYN_ADMIN_TOKEN", "WARDYN_TOKEN"} {
		t.Run(env, func(t *testing.T) {
			t.Setenv("WARDYN_ADMIN_TOKEN", "")
			t.Setenv("WARDYN_TOKEN", "")
			t.Setenv(env, secret)
			usage := rootCmd().UsageString()
			if !strings.Contains(usage, "--token") {
				t.Fatalf("--token vanished from the usage block entirely:\n%s", usage)
			}
			if strings.Contains(usage, secret) {
				t.Errorf("usage printed the admin bearer from %s in cleartext:\n%s", env, usage)
			}
		})
	}
}

// The counterweight: resolving the token later must not stop it authenticating.
// Both env names, and an explicit --token still beating them.
func TestAdminTokenFromEnvStillAuthenticates(t *testing.T) {
	for _, tc := range []struct{ name, adminEnv, tokenEnv, flag, want string }{
		{"WARDYN_ADMIN_TOKEN", "from-admin-env", "", "", "Bearer from-admin-env"},
		{"WARDYN_TOKEN fallback", "", "from-token-env", "", "Bearer from-token-env"},
		{"flag beats env", "from-admin-env", "from-token-env", "from-flag", "Bearer from-flag"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WARDYN_ADMIN_TOKEN", tc.adminEnv)
			t.Setenv("WARDYN_TOKEN", tc.tokenEnv)
			srv := newCmdServer(t, http.StatusOK, []types.AuditEvent{}, withRunLookup)
			args := []string{"audit", "11111111-2222-3333-4444-555555555555", "--url", srv.URL}
			if tc.flag != "" {
				args = append(args, "--token", tc.flag)
			}
			if err := execCmd(t, args...); err != nil {
				t.Fatalf("audit: %v", err)
			}
			if got := srv.last().auth; got != tc.want {
				t.Errorf("Authorization = %q, want %q", got, tc.want)
			}
		})
	}
}

// #3308: the 401 hint follows the server's own reason, and for admin_token_not_configured on whether
// the CLI's client sent a token. On a deployment that signs people in with single sign-on and has no
// admin token, it never sends the person to an admin token or the compose quick-start; every other 401
// keeps the token hint. Each case runs the real command, so "sent" is the token the client used. The
// test server answers /healthz 401 too, so the organisation offers no CLI sign-in (auth_hint.go).
func TestDialHintOnSingleSignOn(t *testing.T) {
	const generic = "authenticate with --token or WARDYN_ADMIN_TOKEN/WARDYN_TOKEN (the compose quick-start's token is in deploy/compose/README.md)"
	t.Setenv("WARDYN_ADMIN_TOKEN", "")
	t.Setenv("WARDYN_TOKEN", "")
	for _, tc := range []struct {
		name, reason, token, want string
	}{
		{"sign_in_required", "sign_in_required", "", "this organisation signs people in with single sign-on and has no admin token. Set WARDYN_TOKEN to a personal API token (--token and WARDYN_ADMIN_TOKEN take one too; --token shows it in the process list): a Wardyn admin can invite you to create one, and you claim it in the console, in Settings."},
		{"admin_token_not_configured, no token sent", "admin_token_not_configured", "", generic},
		{"admin_token_not_configured, token sent", "admin_token_not_configured", "t0k", "the token in --token is not one this organisation knows (unknown, revoked or expired)"},
		{"token_revoked_or_unknown", "token_revoked_or_unknown", "t0k", "the token in --token was refused: check the token and whether its owner still has access"},
		{"no reason", "", "", generic},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotAuth string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAuth = r.Header.Get("Authorization")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = fmt.Fprintf(w, `{"error":"refused","reason":%q}`, tc.reason)
			}))
			defer srv.Close()
			args := []string{"run", "list", "--url", srv.URL}
			if tc.token != "" {
				args = append(args, "--token", tc.token)
			}
			err := execCmd(t, args...)
			if (gotAuth != "") != (tc.token != "") {
				t.Fatalf("Authorization sent = %q, token %q", gotAuth, tc.token)
			}
			got := dialHint(err)
			if got != tc.want {
				t.Fatalf("dialHint = %q\nwant %q", got, tc.want)
			}
		})
	}
}

// #3308: every 401 that is not a single sign-on case keeps the generic token hint, byte for byte.
func TestDialHint401GenericTextUnchanged(t *testing.T) {
	const generic = "authenticate with --token or WARDYN_ADMIN_TOKEN/WARDYN_TOKEN (the compose quick-start's token is in deploy/compose/README.md)"
	for _, reason := range []string{"missing_bearer_token", "invalid_admin_token"} {
		t.Run(reason, func(t *testing.T) {
			if got := dialHint(&sdk.APIError{Status: http.StatusUnauthorized, Reason: reason}); got != generic {
				t.Fatalf("dialHint(401 %s) = %q\nwant %q", reason, got, generic)
			}
		})
	}
}
