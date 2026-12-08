// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A remote MCP tool whose rule is approve_each is enforced here, for every harness and every
// process that reaches the broker: the call waits on its open request for a person to approve
// that call with its exact arguments, then the broker sends exactly what was approved, once.
// The approval is keyed by types.MCPCallKey (server, RAW tool name, canonical arguments and
// extra params), so two tools that share a display name, or a call with other arguments, never
// spend each other's approval. The spend table lives in this proxy only: a new proxy asks again.
// A call with an operation key is also sent at most once in its run's namespace, by a record the
// control plane keeps (mcp_operation_key.go), so a new proxy answers a retry of it with that send.

const (
	// maxSeenTools and maxSeenToolName bound the raw tool names remembered per server.
	maxSeenTools    = 256
	maxSeenToolName = 256
	// maxMCPCallsWaiting bounds calls held open at once; each holds a goroutine and a connection.
	maxMCPCallsWaiting = 16
	// maxMCPCallKeys bounds the distinct calls one run's proxy remembers.
	maxMCPCallKeys = 1024
	// defaultMCPCallWindow is the window, in seconds, of a harness with no entry of its own:
	// under Codex CLI's 60-second default tool timeout.
	defaultMCPCallWindow = 45

	// Rule sources of a tool-approval route answer for an approve_each call, with no row of its own
	// except the approval a raise made.
	ruleSourceToolApproveEach           = "policy:tool-approve-each"
	ruleSourceToolApproveEachUnroutable = "policy:tool-approve-each-unroutable"
	ruleSourceToolApproveEachDeclined   = "policy:tool-approve-each-declined"

	mcpBatchCode    = -32002
	mcpBatchMessage = "Send this tool call on its own: it needs a person's approval"
)

// mcpCallWindows are the default windows by harness, in seconds: Claude Code's idle timer for a
// network MCP server is 300 s, so it waits 240; Codex CLI times a tool out at 60 s.
var mcpCallWindows = map[string]int{"claude-code": 240, "codex-cli": defaultMCPCallWindow}

// mcpApproveEachSecond is what one second of a window lasts. A var only so a test of a window
// need not wait real seconds.
var mcpApproveEachSecond = time.Second

// What the agent reads when its call was not sent.
const (
	mcpCallWaitingText  = "Wardyn is waiting for a person to approve this call (request %s). It was not sent. Call the tool again with the same arguments to keep waiting, or to send it once it is approved. A call with different arguments asks again."
	mcpCallDeclinedText = "A person declined this call, so Wardyn did not send it. This request and identical retries are refused; a call with different arguments asks again."
	mcpCallClosedText   = "The request for this call closed without a decision, so Wardyn did not send it. Call the tool again to ask again."
	mcpCallTooLargeText = "This call's arguments are larger than Wardyn can show a person (32 KiB), so it was not sent."
	mcpCallBusyText     = "Too many calls are already waiting for a person in this run. Try again later."
	mcpCallKeysText     = "This run has asked about too many different calls; no more will be asked about."
	mcpCallRepeatText   = "This call repeats a key in its arguments, so Wardyn cannot show it exactly. It was not sent."
	mcpCallNoAskText    = "Wardyn could not ask a person about this call, so it was not sent. Call the tool again to ask again."
	mcpCallRefusedText  = "Wardyn refused the request for a person's approval of this call (%d), so it was not sent."
)

// mcpCallTakenTogetherText is what the agent reads for a keyed call (its own operation key, or the one send once
// makes) that waited on the same request as an identical call under the same key, which took the approval: the
// other call is the only one that may send this operation, and this one is not asked about again.
const mcpCallTakenTogetherText = "An identical call that waited at the same time took this call's approval, under request %s, so Wardyn did not send this one or ask a person again."

// setApproveEach takes the sealed config's windows and send-once switch; nil keeps the defaults.
func (b *mcpBroker) setApproveEach(c *MCPApproveEachConfig) {
	if b == nil || c == nil {
		return
	}
	b.windows, b.sendOnce = c.Windows, c.SendOnce
}

// window is how long, in seconds, harness's call waits for a person.
func (b *mcpBroker) window(harness string) int {
	if w, ok := b.windows[harness]; ok {
		return w
	}
	if w, ok := mcpCallWindows[harness]; ok {
		return w
	}
	return defaultMCPCallWindow
}

// mcpCalls is the per-proxy approve_each state. The zero value is ready to use.
type mcpCalls struct {
	mu     sync.Mutex
	byKey  map[string]*mcpCallKey
	active int
	// seen is each server's raw tool names the broker has been called with (noteTool); the
	// gate reads it to tell which raw tool a display name stands for.
	seen map[string]*seenTools
	// done is, by call hash, the last occurrence of a call under a key made from it that was
	// recorded as sent or answered as sent (mcp_send_once.go).
	done map[string]int
	// declined is, by call hash, the approval a person declined for the call. A decline holds for
	// the run whatever operation key the call is sent with next, so a new key does not ask again.
	declined map[string]uuid.UUID
	// decideHook, when set, runs just before every admission (admit, admitKept, admitCall) or claimCall takes
	// mu, with the approval being claimed (uuid.Nil for an admission). Tests only, to record a decline exactly
	// before the decision; nil in a running proxy.
	decideHook func(claiming uuid.UUID)
}

// mcpCallKey is one call key's state: its current approval, if any, and the approvals already
// spent on it. A spent approval is never spent again: its id stays in spent while any call of
// the key is still waiting, since that call may yet read a delayed answer naming it. A gate call in
// flight counts the same: its raise may be answered late with an approval already spent. Once no
// call of the key waits and no gate call is in flight, no answer can arrive, so the set is dropped.
// It also holds the rows its calls raised for themselves (own); a no from any of them is the key's for the run (update).
type mcpCallKey struct {
	id    uuid.UUID     // the current approval; uuid.Nil when there is none
	state approvalState // what id came to: apPending, apApproved or apDenied
	// own is the other approvals a call of this key raised for itself (install), by what the proxy has read of
	// each: apPending until an answer is read, apApproved once a yes is read (its raiser's to claim, once). A row
	// leaves only on an answer the proxy read: a no for the run (it becomes key's), a claimed yes, a spent once-no,
	// or a close. An undecided row outlives its waiter (tidy), and no yes of key is sent until it is read
	// (unreadOther).
	own map[uuid.UUID]approvalState
	// raising is the raises of this key in flight, each holding room for one own row (reserve).
	raising int
	live    int // calls of this key holding a waiting slot
	gates   int // gate calls of this key in flight (gateEnter), which hold no waiting slot
	spent   map[uuid.UUID]bool
}

// admit files key and takes a waiting slot. A call whose current approval is approved spends it
// here, in the same step, and comes back apApproved to send; a declined one comes back apDenied.
// Neither takes a slot. One that cannot wait comes back with why. A pending call comes back with
// the approval to rejoin; one with no current approval with none. Another approval of key still undecided
// keeps an approved one from being spent or passed here: the call takes a waiting slot like a pending one and
// comes back with that approval to rejoin, so its poll reads the others before it is sent.
func (c *mcpCalls) admit(key string) (uuid.UUID, approvalState, string) {
	return c.admitAs(key, "", true)
}

// admitKept is admit for a table whose answers hold for the run (host rule holds, host_call_hold.go):
// an approved key is passed without being spent, so it stays approved.
func (c *mcpCalls) admitKept(key string) (uuid.UUID, approvalState, string) {
	return c.admitAs(key, "", false)
}

// admitCall is admit for an approve_each MCP call whose hash is hash: a call a person declined for the run
// comes back apDenied with that decline, decided in the same step that spends an approved key, so a decline
// recorded before the decision always holds.
func (c *mcpCalls) admitCall(key, hash string) (uuid.UUID, approvalState, string) {
	return c.admitAs(key, hash, true)
}

// claimCall is claimAs for an approve_each MCP call whose hash is hash, decided in one step with the call's
// run-wide decline: a call a person declined is refused with that decline's id and spends nothing; else
// claimLocked's answer.
func (c *mcpCalls) claimCall(key, hash string, id uuid.UUID, read map[uuid.UUID]bool) (uuid.UUID, mcpVerdict) {
	c.beforeDecide(id)
	c.mu.Lock()
	defer c.mu.Unlock()
	if did, ok := c.declined[hash]; ok && hash != "" {
		return did, verdictNo
	}
	return c.claimLocked(key, id, read)
}

// beforeDecide runs decideHook, when set.
func (c *mcpCalls) beforeDecide(claiming uuid.UUID) {
	if c.decideHook != nil {
		c.decideHook(claiming)
	}
}

func (c *mcpCalls) admitAs(key, hash string, spendApproved bool) (uuid.UUID, approvalState, string) {
	c.beforeDecide(uuid.Nil)
	c.mu.Lock()
	defer c.mu.Unlock()
	if id, ok := c.declined[hash]; ok && hash != "" {
		return id, apDenied, ""
	}
	k := c.byKey[key]
	switch {
	case k != nil && k.id != uuid.Nil && k.state == apApproved && !unreadOther(k, nil, k.id):
		id := k.id
		if spendApproved {
			c.spend(key, k)
		}
		return id, apApproved, ""
	case k != nil && k.id != uuid.Nil && k.state == apDenied:
		return k.id, k.state, ""
	case k == nil && len(c.byKey) >= maxMCPCallKeys:
		return uuid.Nil, apNone, mcpCallKeysText
	case c.active >= maxMCPCallsWaiting:
		return uuid.Nil, apNone, mcpCallBusyText
	}
	if k == nil {
		if c.byKey == nil {
			c.byKey = map[string]*mcpCallKey{}
		}
		k = &mcpCallKey{}
		c.byKey[key] = k
	}
	c.active++
	k.live++
	return k.id, apPending, ""
}

// leave gives back key's waiting slot.
func (c *mcpCalls) leave(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.active--
	if k := c.byKey[key]; k != nil {
		k.live--
		c.tidy(key, k)
	}
}

// tidy drops the spent set once no call of key waits or is in the gate, and with it every own row whose yes was
// read (nobody is left to claim it). An undecided own row stays, and so does key while it has one: a no on it
// must still be read. Key goes once nothing is left of it.
func (c *mcpCalls) tidy(key string, k *mcpCallKey) {
	if k.live > 0 || k.gates > 0 {
		return
	}
	k.spent = nil
	for id, st := range k.own {
		if st != apPending {
			delete(k.own, id)
		}
	}
	if k.id == uuid.Nil && len(k.own) == 0 {
		delete(c.byKey, key)
	}
}

// spend uses key's current approval: it is remembered as spent while a call of key waits, and
// key has no current approval after it. The caller holds c.mu.
func (c *mcpCalls) spend(key string, k *mcpCallKey) {
	if k.spent == nil {
		k.spent = map[uuid.UUID]bool{}
	}
	k.spent[k.id] = true
	k.id, k.state = uuid.Nil, apNone
	c.tidy(key, k)
}

// install files a newly raised approval and returns it, the one the caller waits on: as key's current
// approval when key has none, else as the caller's own beside the current one, so a call never waits on or
// spends a row another call raised. uuid.Nil when id was already spent (a raise answered late with a row
// that was since used), so the caller asks again.
func (c *mcpCalls) install(key string, id uuid.UUID) uuid.UUID {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := c.byKey[key]
	switch {
	case k == nil || id == uuid.Nil || k.spent[id]:
		return uuid.Nil
	case k.id == uuid.Nil:
		k.id, k.state = id, apPending
		delete(k.own, id) // a row filed as own that becomes current leaves own
	case k.id != id:
		if k.own == nil {
			k.own = map[uuid.UUID]approvalState{}
		}
		k.own[id] = apPending
	}
	return id
}

// update stores what an approval of key came to. A no from any row of key (its current one, or one a call
// raised for itself) becomes key's for the run, over a yes or a pending row, and nothing displaces a no: every
// later call of key is refused naming it, and the own rows are dropped. For an own row, a yes is recorded as
// read (its raiser's to claim) and a close drops it. For the current row, apNone (closed undecided) clears it,
// so the next call asks again. A yes for the run is kept by keep. An answer about any other id changes nothing.
func (c *mcpCalls) update(key string, id uuid.UUID, state approvalState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := c.byKey[key]
	switch {
	case k == nil || id == uuid.Nil || k.state == apDenied:
		return
	case state == apDenied && (k.id == id || k.own[id] != apNone): // a no from any row of key is key's, over a yes
		k.id, k.state, k.own = id, apDenied, nil
	case k.id != id:
		switch {
		case k.own[id] == apNone:
		case state == apNone:
			delete(k.own, id)
		case state == apApproved:
			k.own[id] = apApproved
		}
	case state == apNone:
		k.id, k.state = uuid.Nil, apNone
	default:
		k.state = state
	}
	c.tidy(key, k)
}

// decline remembers that a person declined approval id for the call whose hash is hash.
func (c *mcpCalls) decline(hash string, id uuid.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.declined == nil {
		c.declined = map[string]uuid.UUID{}
	}
	c.declined[hash] = id
}

// declinedAs is the approval a person declined for the call whose hash is hash, and false when
// none was declined.
func (c *mcpCalls) declinedAs(hash string) (uuid.UUID, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	id, ok := c.declined[hash]
	return id, ok
}

// approveEachCall is one approve_each call read for asking and sending.
type approveEachCall struct {
	id    json.RawMessage
	tool  string // the raw tool name, as the server lists it
	scope types.MCPCallScope
	body  []byte // the request the broker sends once the call is approved
	// occurrence is which occurrence of its call a key made from the call counts this one as; 0
	// when the call has no such key (mcp_send_once.go).
	occurrence int
}

// holdApproveEach answers or forwards a POST holding an approve_each call, and reports whether
// it did. A body with none is left to forward unchanged.
func (x *mcpExchange) holdApproveEach(w http.ResponseWriter, body []byte) bool {
	msgs, batch, err := parseMCPMessages(body)
	if err == nil {
		for _, m := range msgs {
			x.p.mcp.calls.noteTool(x.server.key, m.tool)
		}
	}
	if err != nil || !slices.ContainsFunc(msgs, func(m mcpMessage) bool {
		return m.tool != "" && x.p.mcpCallEffect(x.harness, x.server.key, m.tool) == types.ToolApproveEach
	}) {
		return false
	}
	if batch || msgs[0].id == nil {
		// One call per request, so its answer is the person's; a notification has no answer.
		x.record(egress.Deny, ruleSourceMCPApprovalRefused, uuid.Nil, "an approve_each call sent in a batch or as a notification")
		var out []map[string]any
		for _, m := range msgs {
			if m.id != nil {
				out = append(out, jsonRPCError(m.id, mcpBatchCode, mcpBatchMessage))
			}
		}
		if len(out) == 0 {
			w.WriteHeader(http.StatusAccepted)
		} else {
			writeJSONRPC(w, out)
		}
		return true
	}
	call, text, err := x.readCall(msgs[0])
	switch {
	case err != nil:
		x.record(egress.Deny, ruleSourceMCPApprovalRefused, uuid.Nil, "an approve_each call Wardyn could not read")
		writeJSONRPC(w, jsonRPCError(msgs[0].id, -32700, "Wardyn could not read this MCP request: "+err.Error()))
	case text != "":
		x.record(egress.Deny, ruleSourceMCPApprovalRefused, uuid.Nil, text)
		writeToolError(w, msgs[0].id, text)
	default:
		x.awaitCall(w, call)
	}
	return true
}

// readCall builds the call's scope and the body sent once it is approved. The approved object is
// params without name and _meta: the arguments (absent reads as {}) and every other key (extra),
// each canonical. text is the agent's sentence for a call that cannot be shown exactly.
func (x *mcpExchange) readCall(m mcpMessage) (approveEachCall, string, error) {
	// A repeated key at any depth: two parsers could read the call two ways.
	if _, err := types.CanonicalJSON(m.params); err != nil {
		if errors.Is(err, types.ErrCanonicalRepeatedKey) {
			return approveEachCall{}, mcpCallRepeatText, nil
		}
		return approveEachCall{}, "", err
	}
	params, err := exactKeys(m.params, "name", "arguments", "_meta")
	if err != nil {
		return approveEachCall{}, "", err
	}
	var progress json.RawMessage
	var opKey string
	if meta, ok := params["_meta"]; ok && string(meta) != "null" {
		mo, err := exactKeys(meta, "progressToken", types.MCPOperationKeyMeta)
		if err != nil {
			return approveEachCall{}, "", fmt.Errorf("_meta: %w", err)
		}
		progress = mo["progressToken"]
		if raw, keyed := mo[types.MCPOperationKeyMeta]; keyed {
			if opKey, keyed = operationKeyOf(raw); !keyed {
				return approveEachCall{}, mcpCallOperationKeyText, nil
			}
			if strings.HasPrefix(opKey, derivedKeyPrefix) { // the form of a key the proxy makes (mcp_send_once.go)
				return approveEachCall{}, mcpCallOperationKeyMadeText, nil
			}
		}
	}
	args := params["arguments"]
	rest := map[string]json.RawMessage{}
	for k, v := range params {
		if k != "name" && k != "arguments" && k != "_meta" {
			rest[k] = v
		}
	}
	var extra json.RawMessage
	if len(rest) > 0 {
		if extra, err = json.Marshal(rest); err != nil {
			return approveEachCall{}, "", err
		}
	}
	scope, err := x.p.callScope(x.server, x.harness, m.tool, args, extra)
	if errors.Is(err, types.ErrMCPCallTooLarge) {
		return approveEachCall{}, mcpCallTooLargeText, nil
	} else if err != nil {
		return approveEachCall{}, "", err
	}
	var occurrence int
	scope.OperationKey, occurrence = x.p.mcp.operationKey(opKey, scope.CallSHA256)
	canon := func(raw []byte) []byte { out, _ := types.CanonicalJSON(raw); return out } // checked above
	return approveEachCall{id: m.id, tool: m.tool, scope: scope, body: buildMCPCall(m.id, canon(params["name"]), scope, canon(progress)), occurrence: occurrence}, "", nil
}

// callScope is the scope of one call of srv's raw tool with the given arguments and extra params
// (absent arguments read as {}): the one the broker raises and the gate raises, so both hash to
// the same key. harness is named on a run whose agents each hold a credential.
func (p *Proxy) callScope(srv *mcpServer, harness, raw string, args, extra json.RawMessage) (types.MCPCallScope, error) {
	key, err := types.MCPCallKey(srv.key, raw, args, extra)
	if err != nil {
		return types.MCPCallScope{}, err
	}
	shown := claudeToolName(raw)
	scope := types.MCPCallScope{Tool: "mcp__" + srv.key + "__" + shown, MCPServer: srv.key, MCPHost: srv.host, CallSHA256: key}
	if shown != raw {
		scope.MCPTool = raw
	}
	if len(p.harnessCreds) > 0 {
		scope.Harness = harness
	}
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage(`{}`)
	}
	canon := func(b []byte) []byte { out, _ := types.CanonicalJSON(b); return out } // checked by MCPCallKey
	scope.Arguments = canon(args)
	if extra != nil {
		if ext := canon(extra); string(ext) != "{}" {
			scope.Extra = ext
		}
	}
	return scope, nil
}

// buildMCPCall is the request sent for an approved call: the broker's own envelope around the
// canonical arguments and extra params the person saw, and of _meta only the progress token. The id is the
// client's own text (1.0 stays 1.0), so the server answers with the id the client sent.
func buildMCPCall(id, name []byte, s types.MCPCallScope, progress []byte) []byte {
	var b bytes.Buffer
	b.WriteString(`{"jsonrpc":"2.0","id":`)
	b.Write(id)
	b.WriteString(`,"method":"tools/call","params":{"name":`)
	b.Write(name)
	b.WriteString(`,"arguments":`)
	b.Write(s.Arguments)
	if len(s.Extra) > 2 { // a canonical object: its members follow the arguments
		b.WriteByte(',')
		b.Write(s.Extra[1 : len(s.Extra)-1])
	}
	if len(progress) > 0 {
		b.WriteString(`,"_meta":{"progressToken":`)
		b.Write(progress)
		b.WriteByte('}')
	}
	b.WriteString(`}}`)
	return b.Bytes()
}

// awaitCall spends an approved call, refuses a declined one, or asks (or rejoins the request
// pending for it) and waits on the open request up to the harness's window.
func (x *mcpExchange) awaitCall(w http.ResponseWriter, c approveEachCall) {
	calls, key := &x.p.mcp.calls, mcpTableKey(c.scope)
	id, state, why := calls.admitCall(key, c.scope.CallSHA256)
	switch {
	case state == apApproved: // admit spent it for this call
		x.forwardApproved(w, c, id)
		return
	case state == apDenied:
		x.record(egress.Deny, ruleSourceMCPApprovalDenied, id, "a declined call, refused for the run")
		writeToolError(w, c.id, mcpCallDeclinedText)
		return
	case why != "":
		x.record(egress.Deny, ruleSourceMCPApprovalRefused, uuid.Nil, why)
		writeToolError(w, c.id, why)
		return
	}
	defer calls.leave(key)
	if x.p.approval == nil {
		x.record(egress.Deny, ruleSourceMCPApprovalRefused, uuid.Nil, "this proxy has no way to ask")
		writeToolError(w, c.id, mcpCallNoAskText)
		return
	}
	window := x.p.mcp.window(x.harness)
	c.scope.HoldSeconds = window
	ctx, cancel := context.WithTimeout(x.r.Context(), time.Duration(window)*mcpApproveEachSecond)
	defer cancel()
	if id != uuid.Nil {
		// A retry rejoining the pending request: the console reads it as held for this window too.
		x.raise(ctx, c.scope, id)
	} else if id = x.ask(ctx, w, c); id == uuid.Nil {
		return
	}
	settle := calls.settler(key, c.scope.CallSHA256, false)
	tick := time.NewTicker(holdPollInterval)
	defer tick.Stop()
	for {
		// Polled at once as well as on each tick: a request decided while nobody waited is
		// answered without a delay.
		if ar, ok := x.p.approval.fetch(ctx, id); ok {
			switch ar.State {
			case types.ApprovalApproved:
				calls.update(key, id, apApproved)
				did, v := calls.claimCall(key, c.scope.CallSHA256, id, x.p.readOthers(ctx, calls, key, id, settle))
				if v == verdictSend {
					x.forwardApproved(w, c, id)
					return
				}
				if v == verdictNo { // a no for the run came first
					x.record(egress.Deny, ruleSourceMCPApprovalDenied, did, "a declined call, refused for the run")
					writeToolError(w, c.id, mcpCallDeclinedText)
					return
				}
				if v == verdictUnread {
					break // another approval of this call could not be read: read it again on the next tick
				}
				if c.scope.OperationKey != "" {
					// A keyed call (its own key, or send once's): the call that took it holds this call's key and is
					// the only one that may send this operation; asking again would put a person in front of a call
					// its record then answers as sent.
					x.record(egress.Deny, ruleSourceMCPApprovalSent, id, "an identical call waiting at the same time took the approval")
					writeToolError(w, c.id, fmt.Sprintf(mcpCallTakenTogetherText, id))
					return
				}
				// Another call spent it: this one asks again, in its own window.
				if id = x.ask(ctx, w, c); id == uuid.Nil {
					return
				}
			case types.ApprovalDenied:
				calls.update(key, id, apDenied)
				calls.decline(c.scope.CallSHA256, id)
				x.record(egress.Deny, ruleSourceMCPApprovalDenied, id, "declined by a person")
				writeToolError(w, c.id, mcpCallDeclinedText)
				return
			case types.ApprovalExpired, types.ApprovalCancelled:
				calls.update(key, id, apNone)
				x.record(egress.Deny, ruleSourceMCPApprovalClosed, id, "closed without a decision")
				writeToolError(w, c.id, mcpCallClosedText)
				return
			}
		}
		select {
		case <-ctx.Done():
			if x.r.Context().Err() != nil {
				return // the client went away; the request stays pending for a retry
			}
			x.record(egress.Pending, ruleSourceMCPApprovalWait, id, "waiting for a person")
			writeToolError(w, c.id, fmt.Sprintf(mcpCallWaitingText, id))
			return
		case <-tick.C:
		}
	}
}

// ask raises the call's approval and returns the one to wait on (install); uuid.Nil when it could
// not, the refusal already answered. A raise answered with an approval already spent asks once more.
func (x *mcpExchange) ask(ctx context.Context, w http.ResponseWriter, c approveEachCall) uuid.UUID {
	calls, key := &x.p.mcp.calls, mcpTableKey(c.scope)
	if no, ok := x.p.reserveRow(ctx, calls, key, calls.settler(key, c.scope.CallSHA256, false)); !ok {
		if no != uuid.Nil { // a read of the full key's rows found a no for the run
			x.record(egress.Deny, ruleSourceMCPApprovalDenied, no, "a declined call, refused for the run")
			writeToolError(w, c.id, mcpCallDeclinedText)
			return uuid.Nil
		}
		x.record(egress.Deny, ruleSourceMCPApprovalRefused, uuid.Nil, mcpCallBusyText)
		writeToolError(w, c.id, mcpCallBusyText)
		return uuid.Nil
	}
	defer calls.release(key)
	for range 2 {
		id, err := x.raise(ctx, c.scope, uuid.Nil)
		var refused *raiseRefusedError
		var sent *operationSentError
		switch {
		case errors.As(err, &sent): // a keyed call whose key the control plane has a send for
			x.refuseSent(w, c, sent)
			return uuid.Nil
		case errors.As(err, &refused):
			x.record(egress.Deny, ruleSourceMCPApprovalRefused, uuid.Nil, fmt.Sprintf("the request for an approval was refused (%d)", refused.status))
			writeToolError(w, c.id, fmt.Sprintf(mcpCallRefusedText, refused.status))
			return uuid.Nil
		case err != nil:
			x.record(egress.Deny, ruleSourceMCPApprovalRefused, uuid.Nil, "the request for an approval could not be raised")
			writeToolError(w, c.id, mcpCallNoAskText)
			return uuid.Nil
		}
		if got := x.p.mcp.calls.install(mcpTableKey(c.scope), id); got != uuid.Nil {
			return got
		}
		if c.scope.OperationKey != "" {
			// A keyed call whose raise named an approval already spent: the call that spent it holds this call's key
			// and is the only one that may send this operation, so asking again would put a second request in front
			// of a person for an operation that is already sent.
			x.record(egress.Deny, ruleSourceMCPApprovalSent, id, "an identical call waiting at the same time took the approval")
			writeToolError(w, c.id, fmt.Sprintf(mcpCallTakenTogetherText, id))
			return uuid.Nil
		}
	}
	x.record(egress.Deny, ruleSourceMCPApprovalRefused, uuid.Nil, "the request for an approval named one already used")
	writeToolError(w, c.id, mcpCallNoAskText)
	return uuid.Nil
}

// raise posts the call's tool_call approval, or rejoins the pending one when rejoin is set.
func (x *mcpExchange) raise(ctx context.Context, scope types.MCPCallScope, rejoin uuid.UUID) (uuid.UUID, error) {
	return x.p.raiseMCPCall(ctx, scope, rejoin)
}

// raiseMCPCall is the one raise of an MCP call's approval, for the broker and the gate alike.
func (p *Proxy) raiseMCPCall(ctx context.Context, scope types.MCPCallScope, rejoin uuid.UUID) (uuid.UUID, error) {
	var rejoinID *uuid.UUID
	if rejoin != uuid.Nil {
		rejoinID = &rejoin
	}
	body, err := json.Marshal(struct {
		Kind           types.ApprovalKind `json:"kind"`
		RequestedScope types.MCPCallScope `json:"requested_scope"`
		RejoinID       *uuid.UUID         `json:"rejoin_id,omitempty"`
	}{types.ApprovalToolCall, scope, rejoinID})
	if err != nil {
		return uuid.Nil, err
	}
	return p.approval.raiseBytes(ctx, body)
}

// forwardApproved sends the approved call; its row names the approval. A keyed call is sent only once
// the control plane has recorded its send (forwardKeyed). The tool's pin is checked again here: its list entry
// may have changed while the call waited for the approval.
func (x *mcpExchange) forwardApproved(w http.ResponseWriter, c approveEachCall, id uuid.UUID) {
	if x.refuseChangedTools(w, []mcpMessage{{id: c.id, tool: c.tool}}, false) {
		return
	}
	if c.scope.OperationKey != "" {
		x.forwardKeyed(w, c, id)
		return
	}
	x.approvalID = &id
	x.forward(w, c.body)
}

// record writes one approve_each row.
func (x *mcpExchange) record(decision egress.Decision, ruleSource string, id uuid.UUID, cause string) {
	if x.p.sink == nil {
		return
	}
	d := decisionLog(x.req, decision, ruleSource)
	if id != uuid.Nil {
		d.ApprovalID = &id
	}
	d.Cause = cause
	x.p.sink.emit(d)
}

// writeToolError answers a call with a tool result marked isError, so the model reads why its
// call was not sent.
func writeToolError(w http.ResponseWriter, id json.RawMessage, text string) {
	writeJSONRPC(w, map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{
		"content": []map[string]any{{"type": "text", "text": text}}, "isError": true}})
}

// seenTools are the raw tool names one server's calls have carried, up to maxSeenTools of them.
// Past that it is full and says nothing, so the gate leaves every such question to the broker.
type seenTools struct {
	names map[string]bool
	full  bool
}

// noteTool remembers raw as a tool name server key was called with.
func (c *mcpCalls) noteTool(server, raw string) {
	if raw == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.seen[server]
	if st == nil {
		if c.seen == nil {
			c.seen = map[string]*seenTools{}
		}
		st = &seenTools{names: map[string]bool{}}
		c.seen[server] = st
	}
	switch {
	case st.names[raw]:
	case len(raw) > maxSeenToolName || len(st.names) >= maxSeenTools:
		st.full = true
	default:
		st.names[raw] = true
	}
}

// rawTool is the raw tool name of server that shown stands for, and false when it cannot be
// told. It is the one raw name seen for it; with none seen, shown itself (a name that is its own
// display form); with two or more, or a full list, none: the broker raises for the name that
// arrives.
func (c *mcpCalls) rawTool(server, shown string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var found []string
	if st := c.seen[server]; st != nil {
		if st.full {
			return "", false
		}
		for raw := range st.names {
			if claudeToolName(raw) == shown {
				found = append(found, raw)
			}
		}
	}
	switch {
	case len(found) == 1:
		return found[0], true
	case len(found) == 0 && shown != "" && claudeToolName(shown) == shown:
		return shown, true
	}
	return "", false
}

// gateEnter files key for a gate call before it looks or raises, and holds it until gateLeave:
// the key and its spent set stay while the call is in flight, so a raise answered late with an
// approval the broker already used finds it spent. It takes no waiting slot, since a gate call
// holds no connection open. False when key is new and the table has no room for it.
func (c *mcpCalls) gateEnter(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := c.byKey[key]
	if k == nil {
		if len(c.byKey) >= maxMCPCallKeys {
			return false
		}
		if c.byKey == nil {
			c.byKey = map[string]*mcpCallKey{}
		}
		k = &mcpCallKey{}
		c.byKey[key] = k
	}
	k.gates++
	return true
}

// gateLeave ends a gateEnter.
func (c *mcpCalls) gateLeave(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if k := c.byKey[key]; k != nil {
		k.gates--
		c.tidy(key, k)
	}
}

// look is key's current approval as the gate reads it.
func (c *mcpCalls) look(key string) (id uuid.UUID, state approvalState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if k := c.byKey[key]; k != nil {
		return k.id, k.state
	}
	return uuid.Nil, apNone
}

// file records an approval a gate call raised and returns the one to answer: the new one when key
// has no current approval, else the current one. uuid.Nil when id was already spent. The caller
// is between gateEnter and gateLeave, so key and its spent set are there.
func (c *mcpCalls) file(key string, id uuid.UUID) uuid.UUID {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := c.byKey[key]
	if k == nil || k.spent[id] {
		return uuid.Nil
	}
	if k.id == uuid.Nil {
		k.id, k.state = id, apPending
	}
	return k.id
}

// splitMCPTool reads a display name mcp__<server>__<tool>. A server key never holds two
// underscores in a row, so the first pair ends it.
func splitMCPTool(name string) (server, shown string, ok bool) {
	rest, ok := strings.CutPrefix(name, "mcp__")
	i := strings.Index(rest, "__")
	if !ok || i < 1 {
		return "", "", false
	}
	return rest[:i], rest[i+2:], true
}

// gateApproveEach answers the permission tool for a call whose rule is approve_each. The gated
// lane then waits as long as it does for any tool, and the broker spends the approval when the
// call arrives with the same arguments: one prompt. Nothing the gate answers is looser than the
// broker, which enforces the rule on every call whatever the gate said.
//   - A tool of no attached remote server: DENIED, since nothing could ask with the arguments.
//   - No usable input, a raw tool the display name does not settle, or a call the broker will
//     refuse: APPROVED with no row, and the broker asks.
//   - A call whose operation key was already sent: APPROVED with no row, and the broker answers
//     it with that send.
//   - A declined call: DENIED for the rest of the run.
//   - Else the call's approval is raised (or the open one answered) and its id handed back.
func (p *Proxy) gateApproveEach(w http.ResponseWriter, r *http.Request, tool, matched string, input json.RawMessage) {
	server, shown, ok := splitMCPTool(tool)
	var srv *mcpServer
	if ok {
		srv = p.mcp.server(server)
	}
	if srv == nil {
		p.emitGateDecision(r, egress.Deny, ruleSourceToolApproveEachUnroutable, tool, matched, nil)
		writeToolDecision(w, "DENIED")
		return
	}
	passOn := func() {
		p.emitGateDecision(r, egress.Allow, ruleSourceToolApproveEach, tool, matched, nil)
		writeToolDecision(w, "APPROVED")
	}
	scope, ok := p.gateScope(srv, r, shown, input)
	if !ok || p.approval == nil {
		passOn()
		return
	}
	calls, key := &p.mcp.calls, mcpTableKey(scope) // the broker's key for the same call, so it spends this approval
	if id, declined := calls.declinedAs(scope.CallSHA256); declined {
		p.emitGateDecision(r, egress.Deny, ruleSourceToolApproveEachDeclined, tool, matched, &id)
		writeToolDecision(w, "DENIED")
		return
	}
	if !calls.gateEnter(key) {
		passOn() // no room to remember another call: the broker refuses or asks
		return
	}
	defer calls.gateLeave(key)
	id, state := calls.look(key)
	if id != uuid.Nil {
		// A person may have decided since: learn it, so a declined call is refused here and a
		// closed one asks again.
		if ar, ok := p.approval.fetch(r.Context(), id); ok {
			switch ar.State {
			case types.ApprovalApproved:
				calls.update(key, id, apApproved)
			case types.ApprovalDenied:
				calls.update(key, id, apDenied)
				calls.decline(scope.CallSHA256, id)
			case types.ApprovalExpired, types.ApprovalCancelled:
				calls.update(key, id, apNone)
			}
		}
		id, state = calls.look(key)
	}
	switch {
	case id != uuid.Nil && state == apDenied:
		p.emitGateDecision(r, egress.Deny, ruleSourceToolApproveEachDeclined, tool, matched, &id)
		writeToolDecision(w, "DENIED")
		return
	case id != uuid.Nil:
		writeGateRow(w, http.StatusOK, id)
		return
	}
	id, err := p.raiseMCPCall(r.Context(), scope, uuid.Nil)
	var refused *raiseRefusedError
	var sent *operationSentError
	switch {
	case errors.As(err, &sent): // its key was already sent: the broker answers the call with that send
		passOn()
		return
	case errors.As(err, &refused):
		p.emitGateDecision(r, egress.Deny, ruleSourceMCPApprovalRefused, tool, matched, nil)
		writeToolDecision(w, "DENIED")
		return
	case err != nil:
		p.httpError(w, "raise tool approval", err, http.StatusBadGateway)
		return
	}
	if id = calls.file(key, id); id == uuid.Nil {
		passOn()
		return
	}
	p.emitGateDecision(r, egress.Allow, ruleSourceApprovals, tool, matched, &id)
	writeGateRow(w, http.StatusCreated, id)
}

// gateScope is the scope of the call the permission tool asks about, and false when the gate
// cannot build the one the broker will: no object input, a raw tool the display name does not
// settle, or arguments the broker cannot show (a repeated key, over 32 KiB).
func (p *Proxy) gateScope(srv *mcpServer, r *http.Request, shown string, input json.RawMessage) (types.MCPCallScope, bool) {
	input = bytes.TrimSpace(input)
	if len(input) == 0 || input[0] != '{' {
		return types.MCPCallScope{}, false
	}
	raw, ok := p.mcp.calls.rawTool(srv.key, shown)
	if !ok {
		return types.MCPCallScope{}, false
	}
	scope, err := p.callScope(srv, p.harnessOf(r), raw, input, nil)
	if err != nil {
		return types.MCPCallScope{}, false
	}
	// The key the broker gives the same call (mcp_send_once.go): the permission tool has no _meta.
	scope.OperationKey, _ = p.mcp.operationKey("", scope.CallSHA256)
	return scope, true
}

// writeGateRow answers the toolgate with the approval to poll.
func writeGateRow(w http.ResponseWriter, status int, id uuid.UUID) {
	writeJSONStatus(w, status, "application/json", map[string]string{"id": id.String(), "state": "PENDING"})
}

// emitGateDecision is emitToolDecision with the approval a row stands behind.
func (p *Proxy) emitGateDecision(r *http.Request, decision egress.Decision, ruleSource, tool, matched string, approvalID *uuid.UUID) {
	if p.sink == nil {
		return
	}
	host, port, _ := hostPortFromURL(p.controlPlaneURL)
	log := decisionLog(p.reqOf(r, host, port), decision, ruleSource)
	log.Cause = "tool " + strconv.Quote(tool)
	log.MatchedRule = matched
	log.ApprovalID = approvalID
	p.sink.emit(log)
}
