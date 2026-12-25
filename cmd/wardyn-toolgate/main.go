// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// wardyn-toolgate is the in-sandbox relay that turns Claude Code's tool-use
// permission prompts into Wardyn approvals. It is a minimal stdio MCP server
// exposing exactly one tool ("approve"); `claude -p --permission-prompt-tool
// mcp__gate__approve` calls it before every tool action the harness would
// otherwise have prompted a human for, and blocks until it answers.
//
// On each call it raises a `tool_call` approval through the egress proxy's
// brokered route (POST /wardyn/v1/approvals — tokenless from the sandbox; the
// proxy injects the run identity), then polls the approval until an operator
// decides in the Wardyn UI. APPROVED returns {"behavior":"allow"}; DENIED and
// EXPIRED return {"behavior":"deny"} — fail-closed, matching the approval
// FSM's own posture.
//
// The request/response contract with claude was pinned live against 2.1.234
// (C0 spike): the tool receives {"tool_name": ..., "input": {...}, "tool_use_id":
// ...} and must answer with a JSON-stringified PermissionResult in the tool
// result's text content. Two caveats carried from the same spike: the harness
// auto-approves its read-only-safe command class (echo and friends) without
// consulting any gate, and the agent must run with
// CLAUDE_CODE_MCP_TOOL_IDLE_TIMEOUT=0 so a multi-hour human decision cannot
// trip the stdio idle timer (agent-run sets it).
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "needs-you" {
		os.Exit(needsYou(os.Args[2:], os.Stderr))
	}
	if err := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "wardyn-toolgate:", err)
		os.Exit(1)
	}
}

// maxCmdBytes caps the command/summary text a person is shown, the proxy's own
// cap on the field. A longer text is cut and marked, which puts it over the
// cap: the proxy may still decide the call by rule, but never asks a person
// about a call they cannot see whole.
const maxCmdBytes = 32 << 10

// maxInputBytes caps the tool input sent whole beside the summary (create).
const maxInputBytes = 32 << 10

// maxCreateReply caps the created approval's row (create): its scope, up to 64 KiB, and 64 KiB for the fields beside it.
const maxCreateReply = 128 << 10

// defaultDeadline is -deadline's fallback when neither the flag nor
// WARDYN_APPROVAL_EXPIRY_AFTER says otherwise — the server's own default for
// the ceiling this mirrors (cmd/wardynd/boot_flags.go's approval-expiry-after).
const defaultDeadline = 24 * time.Hour

func run(args []string, in io.Reader, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("wardyn-toolgate", flag.ContinueOnError)
	// The proxy is the sandbox's one route out, so its address is already in
	// every agent's environment as the standard proxy variable.
	base := fs.String("base", os.Getenv("HTTP_PROXY"), "brokered API base URL (default: $HTTP_PROXY — the egress proxy)")
	poll := fs.Duration("poll", 2*time.Second, "approval poll interval")
	// -deadline IS the approval ceiling now (mirrored from
	// WARDYN_APPROVAL_EXPIRY_AFTER, the same value the approval-expiry sweeper
	// uses), not a distinct "control plane stopped answering" bound: claude
	// blocks on this call for as long as we keep polling, and this gate's own
	// deadline-reached deny normally lands the tool call BEFORE the sweeper's
	// EXPIRED does — the sweeper only ticks every sweep interval (10m
	// default) — so on giving up the gate expires the row itself (expire).
	//
	// Defaults from WARDYN_APPROVAL_EXPIRY_AFTER (dispatch sets it to the
	// operator's actual approval-expiry-after when tool_approvals=hold) rather
	// than a bare literal, so a tool call waits the SAME ceiling the server
	// will actually hold its approval to — an operator who raises the ceiling
	// past 24h no longer has this gate give up early on a still-PENDING
	// approval. -deadline still overrides either way.
	deadline := fs.Duration("deadline", deadlineDefault(), "give up (deny) after this long (default: $WARDYN_APPROVAL_EXPIRY_AFTER, else 24h)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *base == "" {
		return fmt.Errorf("no -base and no HTTP_PROXY in the environment")
	}

	g := &gate{base: strings.TrimRight(*base, "/"), poll: *poll, deadline: *deadline,
		client: directClient(), stderr: errOut}
	return g.serve(in, out)
}

// deadlineDefault reads WARDYN_APPROVAL_EXPIRY_AFTER (a Go duration string,
// e.g. "24h0m0s") and returns it, falling back to defaultDeadline when the
// var is unset, empty or unparseable — never fail the gate over its own
// default.
func deadlineDefault() time.Duration {
	v := os.Getenv("WARDYN_APPROVAL_EXPIRY_AFTER")
	if v == "" {
		return defaultDeadline
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return defaultDeadline
	}
	return d
}

// directClient builds the gate's control-plane HTTP client.
//
// Proxy: nil, not http.DefaultTransport (B11a-F13). -base defaults to
// $HTTP_PROXY because the gate's control plane IS the run's own wardyn-proxy —
// a known on-segment address — and DefaultTransport would send that request
// BACK through whatever $HTTP_PROXY names. With the default proxy URL those are
// the same address and nothing shows; when an operator sets
// `--proxy-url http://<other-host>:3128` the sandbox's HTTP_PROXY names a
// different host, every permission request was forwarded to it down the egress
// lane, and every tool call denied. The git helper has set Proxy: nil for this
// reason since it was written; this client and internal/sidecar's had not.
func directClient() *http.Client {
	var rt http.RoundTripper = &http.Transport{Proxy: nil}
	// The credential dispatch gave THIS harness (an agent-owned file its launch
	// read into this process tree's environment): the proxy names the harness
	// of a call from it, never from the body. Absent, the call carries no
	// harness and the proxy holds it for a human.
	if cred := os.Getenv("WARDYN_TOOLGATE_CREDENTIAL"); cred != "" {
		rt = bearerTransport{base: rt, token: cred}
	}
	return &http.Client{Transport: rt, Timeout: 30 * time.Second}
}

// bearerTransport adds the harness credential to every request to the proxy.
type bearerTransport struct {
	base  http.RoundTripper
	token string
}

func (t bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+t.token)
	return t.base.RoundTrip(r)
}

type gate struct {
	base     string
	poll     time.Duration
	deadline time.Duration
	client   *http.Client
	// stderr receives poll-failure diagnostics (F159); nil (the zero value used
	// by every existing test literal) falls back to io.Discard via errOut(), so
	// this is purely additive and never nil-panics.
	stderr io.Writer
}

// errOut returns g.stderr, defaulting to io.Discard so a gate constructed
// without one (every pre-F159 call site, including tests) never nil-panics on
// a poll-failure log line.
func (g *gate) errOut() io.Writer {
	if g.stderr == nil {
		return io.Discard
	}
	return g.stderr
}

// rpcMsg is the subset of JSON-RPC 2.0 the MCP stdio transport uses:
// newline-delimited messages, requests carrying an id, notifications without.
type rpcMsg struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
}

// serve answers one request at a time: a second tool call raised while the
// first waits for a person is read, and asked about, once the first is decided.
func (g *gate) serve(in io.Reader, out io.Writer) error {
	// A tools/call carrying a large Write or Edit is one line, of any size: a
	// line limit here would end the gate, and with it every later approval.
	rd := bufio.NewReader(in)
	enc := json.NewEncoder(out)

	for {
		line, readErr := rd.ReadBytes('\n')
		if readErr != nil && readErr != io.EOF {
			return readErr
		}
		if line = bytes.TrimSpace(line); len(line) == 0 {
			if readErr == io.EOF {
				return nil
			}
			continue
		}
		var msg rpcMsg
		if err := json.Unmarshal(line, &msg); err != nil {
			continue // not ours to diagnose — the client retries or dies loudly
		}
		if len(msg.ID) == 0 {
			continue // notification (notifications/initialized etc.) — nothing to answer
		}
		var result any
		switch msg.Method {
		case "initialize":
			result = g.initializeResult(msg.Params)
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{
				"name":        "approve",
				"description": "Ask the Wardyn operator to approve this tool use",
				"inputSchema": map[string]any{"type": "object", "additionalProperties": true},
			}}}
		case "tools/call":
			result = g.decide(msg.Params)
		default:
			// Answer anything else with an empty result rather than an error:
			// hanging the client over an optional method it probes for
			// (ping, resources/list) would hang the agent.
			result = map[string]any{}
		}
		if err := enc.Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": result}); err != nil {
			return err
		}
	}
}

func (g *gate) initializeResult(params json.RawMessage) any {
	// Echo the client's protocol version — this gate has no version-dependent
	// behavior to negotiate.
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(params, &p)
	if p.ProtocolVersion == "" {
		p.ProtocolVersion = "2024-11-05"
	}
	return map[string]any{
		"protocolVersion": p.ProtocolVersion,
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo":      map[string]any{"name": "gate", "version": "0.1.0"},
	}
}

// callArgs is what claude sends the permission-prompt tool (pinned live,
// 2.1.234): the gated tool's name and its full input.
type callArgs struct {
	ToolName  string          `json:"tool_name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
}

// decide raises the approval and blocks until it resolves. Every failure path
// returns deny — a gate that cannot reach its control plane must hold the
// door, not open it.
func (g *gate) decide(params json.RawMessage) any {
	var p struct {
		Arguments callArgs `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.Arguments.ToolName == "" {
		return permissionResult(deny("malformed permission request"))
	}
	a := p.Arguments

	id, err := g.create(a)
	if d, ok := err.(decidedError); ok {
		// The run's own tool_rules decided it; no human was asked and no
		// approval row exists. Same terminal handling as a polled decision, so
		// there is exactly one place that maps a state onto a behaviour.
		return g.resultFor(d.state, a, "policy")
	}
	if err != nil {
		return permissionResult(deny("could not raise the approval: " + err.Error()))
	}

	// consecutivePollFailures distinguishes "no human decided in time" (a real
	// PENDING held to the deadline) from "the control plane was unreachable the
	// whole time" (F159): the two were denied with the identical deadline
	// message, misattributing every proxy/control-plane outage to a slow human
	// with zero diagnostics anywhere (contrast wardyn-git-helper's
	// poll-approval logging for the same condition).
	consecutivePollFailures := 0
	end := time.Now().Add(g.deadline)
	for time.Now().Before(end) {
		state, err := g.state(id)
		if err == nil {
			consecutivePollFailures = 0
			if res, terminal := g.resultForTerminal(state, a, "the Wardyn operator"); terminal {
				return res
			}
		} else {
			consecutivePollFailures++
			// First failure, then every 30th (rate-limited so a persistent
			// outage doesn't spam stderr for up to 24h at the default -poll).
			if consecutivePollFailures == 1 || consecutivePollFailures%30 == 0 {
				fmt.Fprintf(g.errOut(), "wardyn-toolgate: poll approval %s: %v (retrying, %d consecutive failures)\n",
					id, err, consecutivePollFailures)
			}
		}
		// PENDING, or a transient poll error: keep waiting. The proxy route is
		// the sandbox's own approval, so a persistent error ends at deadline.
		time.Sleep(g.poll)
	}
	// Final poll: the loop above can exit with up to one full -poll interval
	// unchecked (its last sleep runs past `end` before the condition is
	// re-tested), so a decision landing in that window would otherwise be
	// missed and denied despite having actually resolved in time. One last
	// check before giving up catches it.
	if state, err := g.state(id); err == nil {
		consecutivePollFailures = 0
		if res, terminal := g.resultForTerminal(state, a, "the Wardyn operator"); terminal {
			return res
		}
	} else {
		consecutivePollFailures++
	}
	// The gate is giving up either way below — tell the control plane so the
	// row moves to EXPIRED now, not up to one sweep interval later (#811): a
	// row left PENDING here is still approvable in the console for that whole
	// window, after this gate has already returned deny to Claude Code for it.
	// The answer is the row's final state: an operator approval that landed
	// after the final poll wins the CAS and is honoured here. EXPIRED, or no
	// answer at all, falls through to the deny below.
	if state := g.expire(id); state != "EXPIRED" {
		if res, terminal := g.resultForTerminal(state, a, "the Wardyn operator"); terminal {
			return res
		}
	}
	if consecutivePollFailures > 0 {
		return permissionResult(deny(fmt.Sprintf(
			"approval gate could not reach the control plane (%d consecutive poll failures) — denied", consecutivePollFailures)))
	}
	return permissionResult(deny("approval wait deadline reached — denied"))
}

// expire tells the control plane this gate is done waiting on id, so the row
// moves straight to EXPIRED instead of sitting PENDING until the periodic
// sweep catches up to it (#811). It returns the row's final state, or "" when
// the control plane gave no readable answer — a failure only gets one stderr
// line, the same treatment a poll failure gets above.
func (g *gate) expire(id string) string {
	resp, err := g.client.Post(g.base+"/wardyn/v1/approvals/"+id+"/expire", "application/json", nil)
	if err != nil {
		fmt.Fprintf(g.errOut(), "wardyn-toolgate: expire approval %s: %v\n", id, err)
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	var ap struct {
		State string `json:"state"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&ap) != nil {
		return ""
	}
	return ap.State
}

// create POSTs the tool_call approval through the brokered route and returns
// the approval id.
func (g *gate) create(a callArgs) (string, error) {
	payload := map[string]any{"tool": a.ToolName, "cmd": summarize(a.ToolName, a.Input)}
	// The whole input too, so the proxy can ask a person about an MCP call with its exact
	// arguments. Over the cap it is left out, never cut: the proxy then leaves the question to
	// the MCP broker, which refuses a call it cannot show whole.
	if len(a.Input) > 0 && len(a.Input) <= maxInputBytes {
		payload["input"] = a.Input
	}
	body, _ := json.Marshal(map[string]any{"kind": "tool_call", "payload": payload})
	resp, err := g.client.Post(g.base+"/wardyn/v1/approvals", "application/json", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, maxCreateReply))
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("approval create: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var out struct {
		ID string `json:"id"`
		// State without an id is the run's own tool_rules deciding this call:
		// the proxy answered terminally and created no approval row, so there is
		// nothing to poll. A created row carries an id AND "state":"PENDING", so
		// the id is read first — a state beside an id is the row's, not a
		// decision.
		State string `json:"state"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return "", fmt.Errorf("approval create: unreadable response")
	}
	if out.ID != "" {
		return out.ID, nil
	}
	if out.State != "" {
		return "", decidedError{state: out.State}
	}
	return "", fmt.Errorf("approval create: no id in response")
}

// decidedError carries a terminal state the PROXY already decided from the run's
// tool_rules. It is an error only in the control-flow sense — create returns no
// id because no approval was created.
//
// Deliberately a distinct type rather than a sentinel string: the caller must
// not confuse "policy decided this" with "the create failed", because the two
// have opposite fail-safe directions — a failure denies, and a policy decision
// might allow.
type decidedError struct{ state string }

func (e decidedError) Error() string { return "decided by policy: " + e.state }

// state polls GET /wardyn/v1/approvals/{id} — the existing brokered read the
// egress WAIT flow already uses — and returns the approval's state string.
func (g *gate) state(id string) (string, error) {
	resp, err := g.client.Get(g.base + "/wardyn/v1/approvals/" + id)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var ap struct {
		State string `json:"state"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&ap); err != nil {
		return "", err
	}
	return ap.State, nil
}

// summarize renders the gated tool's input as the one-line decision context a
// human reads on the approval row. Bash gets its literal command; every other
// tool gets its compact input JSON, a "command" field included, since the allow
// echoes every field. The command is read from the
// key named exactly "command", the one the harness runs: a struct tag would also
// match "Command" and take whichever of the two came last.
func summarize(tool string, input json.RawMessage) string {
	var fields map[string]json.RawMessage
	var cmd string
	s := ""
	if tool == "Bash" && json.Unmarshal(input, &fields) == nil && json.Unmarshal(fields["command"], &cmd) == nil && cmd != "" {
		s = cmd
	} else {
		s = string(input)
	}
	if len(s) > maxCmdBytes {
		s = s[:maxCmdBytes] + truncatedMark
	}
	return s
}

// truncatedMark ends a summary cut at maxCmdBytes, and takes it over the proxy's cap.
const truncatedMark = " …[truncated]"

func deny(msg string) map[string]any {
	return map[string]any{"behavior": "deny", "message": msg}
}

// permissionResult wraps a PermissionResult as the MCP tool result claude
// parses: JSON, stringified, in the first text content block.
func permissionResult(body map[string]any) any {
	b, _ := json.Marshal(body)
	return map[string]any{"content": []any{map[string]any{"type": "text", "text": string(b)}}}
}

// resultFor maps a state the caller KNOWS is terminal onto a permission result.
func (g *gate) resultFor(state string, a callArgs, by string) any {
	res, terminal := g.resultForTerminal(state, a, by)
	if !terminal {
		// Unreachable for the two callers, and a deny if it ever is: an
		// unrecognised state must never read as permission.
		return permissionResult(deny("unrecognised approval state " + state + " — denied"))
	}
	return res
}

// resultForTerminal maps an approval state onto a permission result, reporting
// whether the state was terminal at all.
//
// One place decides what a state MEANS, so the policy path and the polled path
// cannot drift — an allow that echoes the input in one and not the other would
// silently turn an approval into a rewrite.
func (g *gate) resultForTerminal(state string, a callArgs, by string) (any, bool) {
	switch state {
	case "APPROVED":
		// updatedInput must echo the input for the action to proceed unchanged —
		// an allow with no input is treated as a rewrite.
		return permissionResult(map[string]any{"behavior": "allow", "updatedInput": a.Input}), true
	case "DENIED":
		return permissionResult(deny("denied by " + by)), true
	case "EXPIRED":
		return permissionResult(deny("approval expired undecided — denied")), true
	case "CANCELLED":
		// Terminal. The fallthrough below means "not terminal, keep waiting", so
		// a state missing from this switch makes the gate wait forever: a run
		// killed while a tool call was held would hang the agent instead of
		// telling it the run has ended.
		return permissionResult(deny("the run ended before this was decided — denied")), true
	}
	return nil, false
}
