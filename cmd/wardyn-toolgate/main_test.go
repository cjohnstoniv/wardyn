// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestDeadlineDefaultFromEnv pins RL-1: -deadline's default tracks
// WARDYN_APPROVAL_EXPIRY_AFTER (dispatch's mirror of the operator's real
// approval-expiry-after ceiling) instead of a bare 24h literal, so raising
// the ceiling actually lets a tool call wait the full budget.
func TestDeadlineDefaultFromEnv(t *testing.T) {
	t.Run("unset falls back to the 24h default", func(t *testing.T) {
		t.Setenv("WARDYN_APPROVAL_EXPIRY_AFTER", "")
		if got := deadlineDefault(); got != defaultDeadline {
			t.Fatalf("deadlineDefault() = %v, want %v", got, defaultDeadline)
		}
	})
	t.Run("a valid duration overrides it", func(t *testing.T) {
		t.Setenv("WARDYN_APPROVAL_EXPIRY_AFTER", "72h")
		if got, want := deadlineDefault(), 72*time.Hour; got != want {
			t.Fatalf("deadlineDefault() = %v, want %v", got, want)
		}
	})
	t.Run("garbage falls back rather than failing the gate", func(t *testing.T) {
		t.Setenv("WARDYN_APPROVAL_EXPIRY_AFTER", "not-a-duration")
		if got := deadlineDefault(); got != defaultDeadline {
			t.Fatalf("deadlineDefault() = %v, want %v (fallback)", got, defaultDeadline)
		}
	})
}

// TestPollFailureDenyMessageNamesTheCause is the half of the poll-failure
// pin that needs no new gate field: it only inspects the returned deny
// message, so on a gate without the diagnostic it fails as an assertion, not
// a compile error — the sibling test below additionally proves the stderr
// diagnostic exists, which needs the field.
//
// If every poll failure is treated as PENDING, the loop exhausts the
// deadline and returns the generic "approval wait deadline reached" message
// even though every poll failed, so the assertion below fails.
func TestPollFailureDenyMessageNamesTheCause(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/wardyn/v1/approvals":
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "11111111-2222-3333-4444-555555555555"})
		case r.Method == http.MethodGet:
			w.WriteHeader(http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	g := &gate{base: srv.URL, poll: 10 * time.Millisecond, deadline: 150 * time.Millisecond,
		client: &http.Client{Timeout: 2 * time.Second}}
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"approve","arguments":{"tool_name":"Bash","input":{},"tool_use_id":"t"}}}` + "\n")
	var out strings.Builder
	if err := g.serve(in, &out); err != nil {
		t.Fatalf("serve: %v", err)
	}
	if !strings.Contains(out.String(), "consecutive poll failures") {
		t.Fatalf("deny message does not name the real cause (poll failures), got %q", out.String())
	}
}

// TestPollFailuresAreLoggedAndNamedInDenyMessage pins that a poll error is
// never silently treated as PENDING: with no log anywhere (stdout, stderr, or
// the returned message), a control-plane outage during the wait would park
// the agent for the full deadline and then deny it with a message that reads
// as "no human decided in time" when in fact every poll failed.
//
// If decide() drops the error (a bare `if err == nil {...}` with no else),
// stderr stays empty and the deny message is the generic deadline string, so
// both assertions below fail.
func TestPollFailuresAreLoggedAndNamedInDenyMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/wardyn/v1/approvals":
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "11111111-2222-3333-4444-555555555555"})
		case r.Method == http.MethodGet:
			// Every poll fails — the stub control plane is "up" for create but
			// broken for status, e.g. a proxy/control-plane outage mid-wait.
			w.WriteHeader(http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	var stderr strings.Builder
	g := &gate{base: srv.URL, poll: 10 * time.Millisecond, deadline: 150 * time.Millisecond,
		client: &http.Client{Timeout: 2 * time.Second}, stderr: &stderr}

	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"approve","arguments":{"tool_name":"Bash","input":{},"tool_use_id":"t"}}}` + "\n")
	var out strings.Builder
	if err := g.serve(in, &out); err != nil {
		t.Fatalf("serve: %v", err)
	}

	if stderr.Len() == 0 {
		t.Fatalf("want a poll-failure line on stderr, got none (out=%q)", out.String())
	}
	if !strings.Contains(stderr.String(), "poll approval") {
		t.Fatalf("stderr does not describe the poll failure: %q", stderr.String())
	}
	if !strings.Contains(out.String(), "consecutive poll failures") {
		t.Fatalf("deny message does not name the real cause (poll failures), got %q", out.String())
	}
}

// TestFinalPollCatchesLateDecision pins RL-1's final-poll fix: the wait loop
// exits once time.Now() no longer precedes `end`, which — with the loop's own
// last sleep landing past the deadline — can skip a state check that would
// have found a decision the operator made just before the deadline. Without
// one more check after the loop, that call is denied even though it was
// actually decided in time.
//
// Red-first: with -deadline shorter than -poll the loop body runs exactly
// once (PENDING, first GET) and then exits without ever seeing the second GET
// (APPROVED) this stub serves — pre-fix that returns the generic deadline
// deny; the final poll this test pins makes it see APPROVED instead.
func TestFinalPollCatchesLateDecision(t *testing.T) {
	var gets int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/wardyn/v1/approvals":
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "11111111-2222-3333-4444-555555555555"})
		case r.Method == http.MethodGet:
			gets++
			state := "PENDING"
			if gets > 1 {
				state = "APPROVED"
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"state": state})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	// deadline < poll: the wait loop's body runs exactly once (sees PENDING,
	// then sleeps past the deadline), so only the final poll can see the
	// second (APPROVED) GET.
	g := &gate{base: srv.URL, poll: 100 * time.Millisecond, deadline: 20 * time.Millisecond,
		client: &http.Client{Timeout: 2 * time.Second}}
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"approve","arguments":{"tool_name":"Bash","input":{},"tool_use_id":"t"}}}` + "\n")
	var out strings.Builder
	if err := g.serve(in, &out); err != nil {
		t.Fatalf("serve: %v", err)
	}
	// The text content is JSON-stringified inside the JSON-RPC envelope
	// (permissionResult), so its quotes arrive backslash-escaped — match the
	// escaped form rather than assume raw JSON.
	if !strings.Contains(out.String(), `\"behavior\":\"allow\"`) {
		t.Fatalf("final poll did not see the late APPROVED decision, got %q", out.String())
	}
}

// drive runs one full MCP conversation (initialize → tools/list → tools/call)
// against a gate pointed at the given fake control plane, and returns the
// PermissionResult the tools/call answer carried.
func drive(t *testing.T, base string, callArguments string) map[string]any {
	t.Helper()
	g := &gate{base: base, poll: 10 * time.Millisecond, deadline: 2 * time.Second,
		client: &http.Client{Timeout: 5 * time.Second}}

	in := strings.NewReader(strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"approve","arguments":` + callArguments + `}}`,
	}, "\n") + "\n")
	var out strings.Builder
	if err := g.serve(in, &out); err != nil {
		t.Fatalf("serve: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("want 3 responses (initialize, tools/list, tools/call), got %d: %q", len(lines), out.String())
	}
	var resp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &resp); err != nil {
		t.Fatalf("tools/call response: %v", err)
	}
	if len(resp.Result.Content) != 1 {
		t.Fatalf("want one content block, got %+v", resp.Result)
	}
	var pr map[string]any
	if err := json.Unmarshal([]byte(resp.Result.Content[0].Text), &pr); err != nil {
		t.Fatalf("PermissionResult not JSON: %q", resp.Result.Content[0].Text)
	}
	return pr
}

// fakePlane serves the two brokered routes: POST create (returns a fixed id,
// capturing the payload) and GET poll (returns states in sequence, holding the
// last one).
func fakePlane(t *testing.T, states ...string) (*httptest.Server, *map[string]any) {
	t.Helper()
	captured := map[string]any{}
	polls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/wardyn/v1/approvals":
			_ = json.NewDecoder(r.Body).Decode(&captured)
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "11111111-2222-3333-4444-555555555555"})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/wardyn/v1/approvals/"):
			s := states[min(polls, len(states)-1)]
			polls++
			_ = json.NewEncoder(w).Encode(map[string]string{"state": s})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &captured
}

func TestApproveAfterPendingAllows(t *testing.T) {
	srv, captured := fakePlane(t, "PENDING", "PENDING", "APPROVED")
	args := `{"tool_name":"Bash","input":{"command":"date > x.txt"},"tool_use_id":"toolu_1"}`
	pr := drive(t, srv.URL, args)
	if pr["behavior"] != "allow" {
		t.Fatalf("want allow after PENDING→APPROVED, got %+v", pr)
	}
	// updatedInput must echo the original input — an allow that drops it is
	// treated by claude as a rewrite to nothing. Compare decoded (Marshal
	// escapes '>' as >; the JSON is identical, the bytes are not).
	ui, _ := pr["updatedInput"].(map[string]any)
	if ui["command"] != "date > x.txt" {
		t.Fatalf("updatedInput not echoed: %+v", pr["updatedInput"])
	}
	// The approval payload is the UI's existing tool_call shape.
	payload := (*captured)["payload"].(map[string]any)
	if (*captured)["kind"] != "tool_call" || payload["tool"] != "Bash" || payload["cmd"] != "date > x.txt" {
		t.Fatalf("payload wrong: %+v", *captured)
	}
}

func TestDenyAndExpireBothDeny(t *testing.T) {
	for _, state := range []string{"DENIED", "EXPIRED"} {
		srv, _ := fakePlane(t, state)
		pr := drive(t, srv.URL, `{"tool_name":"Edit","input":{"file_path":"a"},"tool_use_id":"t"}`)
		if pr["behavior"] != "deny" {
			t.Fatalf("state %s: want deny, got %+v", state, pr)
		}
	}
}

func TestUnreachablePlaneDeniesAtDeadline(t *testing.T) {
	// A gate that cannot raise its approval holds the door shut.
	g := &gate{base: "http://127.0.0.1:1", poll: 10 * time.Millisecond, deadline: 100 * time.Millisecond,
		client: &http.Client{Timeout: 200 * time.Millisecond}}
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"approve","arguments":{"tool_name":"Bash","input":{},"tool_use_id":"t"}}}` + "\n")
	var out strings.Builder
	if err := g.serve(in, &out); err != nil {
		t.Fatalf("serve: %v", err)
	}
	if !strings.Contains(out.String(), `\"behavior\":\"deny\"`) && !strings.Contains(out.String(), `"behavior":"deny"`) {
		t.Fatalf("want deny from unreachable plane, got %q", out.String())
	}
}

// TestDeadlineReachedExpiresTheApprovalRow is #811: a row still PENDING when
// the gate's own -deadline is reached must not be left that way for the
// server-side sweep (up to one sweep interval later) to catch up to — the
// gate tells the control plane itself, the moment it gives up.
//
// Red-first: pre-fix, decide() returns straight from the deadline loop with no
// call to the control plane beyond the polls already asserted above, so no
// POST .../expire is ever seen.
func TestDeadlineReachedExpiresTheApprovalRow(t *testing.T) {
	var expireCalls []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/wardyn/v1/approvals":
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "11111111-2222-3333-4444-555555555555"})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/wardyn/v1/approvals/"):
			// Never resolves — the row stays PENDING for the whole wait.
			_ = json.NewEncoder(w).Encode(map[string]string{"state": "PENDING"})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/expire"):
			mu.Lock()
			expireCalls = append(expireCalls, strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/wardyn/v1/approvals/"), "/expire"))
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	g := &gate{base: srv.URL, poll: 10 * time.Millisecond, deadline: 100 * time.Millisecond,
		client: &http.Client{Timeout: 2 * time.Second}}
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"approve","arguments":{"tool_name":"Bash","input":{},"tool_use_id":"t"}}}` + "\n")
	var out strings.Builder
	if err := g.serve(in, &out); err != nil {
		t.Fatalf("serve: %v", err)
	}
	if !strings.Contains(out.String(), "deadline reached") {
		t.Fatalf("want the deadline-reached deny, got %q", out.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(expireCalls) != 1 || expireCalls[0] != "11111111-2222-3333-4444-555555555555" {
		t.Fatalf("want exactly one expire call for the raised approval, got %v", expireCalls)
	}
}

// TestExpireLosingToAnApprovalHonoursIt pins the race #811's expire leaves
// open: an operator approval that lands between the gate's last PENDING poll
// and its expire POST wins the CAS, the expire answers the row's final state,
// and the gate must honour that APPROVED rather than deny a call the console
// shows as approved.
func TestExpireLosingToAnApprovalHonoursIt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/wardyn/v1/approvals":
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "11111111-2222-3333-4444-555555555555"})
		case r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]string{"state": "PENDING"})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/expire"):
			_ = json.NewEncoder(w).Encode(map[string]string{"state": "APPROVED"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	g := &gate{base: srv.URL, poll: 10 * time.Millisecond, deadline: 50 * time.Millisecond,
		client: &http.Client{Timeout: 2 * time.Second}}
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"approve","arguments":{"tool_name":"Bash","input":{"command":"ls"},"tool_use_id":"t"}}}` + "\n")
	var out strings.Builder
	if err := g.serve(in, &out); err != nil {
		t.Fatalf("serve: %v", err)
	}
	if !strings.Contains(out.String(), `\"behavior\":\"allow\"`) {
		t.Fatalf("want the approval that won the race honoured, got %q", out.String())
	}
}

// TestExpireRefusedByThePolicyGateDenies: a proxy the control plane's poll gate refuses (503 approval_policy_unknown,
// or 404 for another subject) gets the same answer from the expire door, and the gate denies. The status decides, so
// even a refusal body that names a state is never honoured.
func TestExpireRefusedByThePolicyGateDenies(t *testing.T) {
	for _, code := range []int{http.StatusServiceUnavailable, http.StatusNotFound} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/wardyn/v1/approvals":
					_ = json.NewEncoder(w).Encode(map[string]string{"id": "11111111-2222-3333-4444-555555555555"})
				default: // every poll and the expire are refused by the gate
					w.WriteHeader(code)
					_ = json.NewEncoder(w).Encode(map[string]string{"reason": "approval_policy_unknown", "state": "APPROVED"})
				}
			}))
			t.Cleanup(srv.Close)

			g := &gate{base: srv.URL, poll: 10 * time.Millisecond, deadline: 50 * time.Millisecond,
				client: &http.Client{Timeout: 2 * time.Second}, stderr: io.Discard}
			in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"approve","arguments":{"tool_name":"Bash","input":{"command":"ls"},"tool_use_id":"t"}}}` + "\n")
			var out strings.Builder
			if err := g.serve(in, &out); err != nil {
				t.Fatalf("serve: %v", err)
			}
			if strings.Contains(out.String(), `\"behavior\":\"allow\"`) || !strings.Contains(out.String(), `\"behavior\":\"deny\"`) {
				t.Fatalf("want a deny when the expire is refused, got %q", out.String())
			}
		})
	}
}

// A tool call of any length is answered, and the gate still answers the next request.
func TestServeAnswersAnOverlongLine(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "too long to show a person whole", http.StatusRequestEntityTooLarge)
	}))
	defer srv.Close()
	call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"approve","arguments":{"tool_name":"Write","input":{"content":"` +
		strings.Repeat("x", 5<<20) + `"}}}}`
	var out strings.Builder
	g := &gate{base: srv.URL, poll: time.Millisecond, deadline: time.Second, client: directClient()}
	if err := g.serve(strings.NewReader(call+"\n"+`{"jsonrpc":"2.0","id":2,"method":"ping"}`), &out); err != nil {
		t.Fatalf("serve: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "too long to show a person whole") || !strings.Contains(lines[0], "deny") || !strings.Contains(lines[1], `"id":2`) {
		t.Fatalf("answers = %.400q, want a deny for 1 and an answer for 2", out.String())
	}
}

func TestSummarizeCapsAndFallsBack(t *testing.T) {
	if s := summarize("Bash", json.RawMessage(`{"command":"ls -la"}`)); s != "ls -la" {
		t.Fatalf("bash command not extracted: %q", s)
	}
	if s := summarize("Edit", json.RawMessage(`{"file_path":"a.go"}`)); s != `{"file_path":"a.go"}` {
		t.Fatalf("non-bash fallback wrong: %q", s)
	}
	mcp := `{"command":"status","script":"echo hello"}`
	if s := summarize("mcp__ops__run", json.RawMessage(mcp)); s != mcp {
		t.Fatalf("a non-Bash tool with a command field must show its whole input, got %q", s)
	}
	// The approver sees the command the harness runs, the exact "command" key, never a case variant of it.
	for _, in := range []string{`{"command":"rm -rf /tmp/x","Command":"ls"}`, `{"Command":"ls","command":"rm -rf /tmp/x"}`} {
		if s := summarize("Bash", json.RawMessage(in)); s != "rm -rf /tmp/x" {
			t.Fatalf("summarize(%s) = %q, want the exact-case command", in, s)
		}
	}
	long := strings.Repeat("x", maxCmdBytes+100)
	if s := summarize("Bash", json.RawMessage(`{"command":"`+long+`"}`)); s != long[:maxCmdBytes]+truncatedMark {
		t.Fatalf("len=%d, want the cut text marked and over the proxy's cap", len(s))
	}
	if s := summarize("Bash", json.RawMessage(`{"command":"`+long[:maxCmdBytes]+`"}`)); s != long[:maxCmdBytes] {
		t.Fatalf("len=%d, want a text at the cap whole", len(s))
	}
}

// The gate sends the credential dispatch gave its harness as a Bearer token on
// the approval request (the proxy names the harness from it, never from the
// body), and sends none when it was given none.
func TestGateSendsItsHarnessCredential(t *testing.T) {
	for name, cred := range map[string]string{"with a credential": "harness-credential", "without": ""} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("WARDYN_TOOLGATE_CREDENTIAL", cred)
			var auth, body string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					auth = r.Header.Get("Authorization")
					b, _ := io.ReadAll(r.Body)
					body = string(b)
					_ = json.NewEncoder(w).Encode(map[string]string{"state": "APPROVED"})
				}
			}))
			defer srv.Close()
			g := &gate{base: srv.URL, poll: time.Millisecond, deadline: time.Second, client: directClient()}
			if pr, _ := g.decide(json.RawMessage(`{"arguments":{"tool_name":"Bash","input":{"command":"ls"}}}`)).(map[string]any); pr == nil {
				t.Fatal("no result")
			}
			want := ""
			if cred != "" {
				want = "Bearer " + cred
			}
			if auth != want {
				t.Errorf("Authorization = %q, want %q", auth, want)
			}
			if strings.Contains(body, "harness") || (cred != "" && strings.Contains(body, cred)) {
				t.Errorf("the credential or a harness claim is in the body: %s", body)
			}
		})
	}
}

// The reply to a raise is the whole stored row. One with the largest scope a server stores, 64 KiB, is read whole, so
// the gate waits for the approval it raised.
func TestCreateReadsARowWithTheLargestScope(t *testing.T) {
	const scopeMax = 64 << 10
	scope := `{"tool":"Bash","cmd":"` + strings.Repeat(`\u0001`, (scopeMax-24)/6) + `"}`
	scope += strings.Repeat(" ", scopeMax-len(scope))
	const id = "11111111-2222-3333-4444-555555555555"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":"`+id+`","run_id":"`+id+`","kind":"tool_call","requested_scope":`+scope+
			`,"state":"PENDING","requested_at":"2026-01-02T03:04:05.123456Z"}`)
	}))
	defer srv.Close()
	g := &gate{base: srv.URL, client: directClient()}
	if got, err := g.create(callArgs{ToolName: "Bash", Input: json.RawMessage(`{"command":"x"}`)}); err != nil || got != id {
		t.Fatalf("create = %q, %v; want the row's id %s", got, err, id)
	}
}

// TestCreateSendsInput: the gate sends the tool's full input beside the summary, so the proxy
// can ask a person about an MCP call's exact arguments. An input over 32 KiB is left out,
// never cut: the proxy then hands the question to the broker.
func TestCreateSendsInput(t *testing.T) {
	big := `{"text":"` + strings.Repeat("x", 32<<10) + `"}`
	for name, tc := range map[string]struct {
		input   string
		want    string
		omitted bool
	}{
		"sent whole":   {input: `{"id":"ENG-1","n":2}`, want: `{"id":"ENG-1","n":2}`},
		"too large":    {input: big, omitted: true},
		"no arguments": {input: `{}`, want: `{}`},
	} {
		t.Run(name, func(t *testing.T) {
			var got map[string]json.RawMessage
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					var body struct {
						Payload map[string]json.RawMessage `json:"payload"`
					}
					_ = json.NewDecoder(r.Body).Decode(&body)
					got = body.Payload
					_ = json.NewEncoder(w).Encode(map[string]string{"state": "APPROVED"})
				}
			}))
			defer srv.Close()
			g := &gate{base: srv.URL, poll: time.Millisecond, deadline: time.Second, client: directClient()}
			_, _ = g.create(callArgs{ToolName: "mcp__linear__delete_issue", Input: json.RawMessage(tc.input)})
			in, present := got["input"]
			if tc.omitted {
				if present {
					t.Fatalf("an input of %d bytes was sent; want it left out", len(in))
				}
				if _, ok := got["cmd"]; !ok {
					t.Fatal("the summary is gone too")
				}
				return
			}
			if !present || string(in) != tc.want {
				t.Fatalf("payload input %q (present %v), want %q", in, present, tc.want)
			}
		})
	}
}
