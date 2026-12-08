// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Tool descriptor pinning: the first entry a run's proxy reads for each tool of a brokered MCP server is the
// tool's pinned descriptor (an admin's pin when the component carries one, else the first digest the control
// plane holds for the run). A later list whose entry for the tool differs leaves the entry out, and a call
// naming the tool is refused, until a list shows the pinned entry again.

const (
	// maxPinnedTools is the most tool names one server's first-seen cache keeps for a run, as at the control plane.
	maxPinnedTools = 512

	mcpDescriptorChangedMessage = "Wardyn refused this call: the tool's description changed since this run first listed it"
	mcpPastPinLimitMessage      = "Wardyn refused this call: the tool is past the limit of tools this run pins for the server"

	// maxToolDigestsAnswer bounds what the proxy reads of the control plane's answer to a record call.
	maxToolDigestsAnswer = 256 << 10
)

// toolDigest is one tool of a record call: the SHA-256 of its name in lower-case hex, and its descriptor digest.
type toolDigest struct {
	nameSHA256 string
	digest     string
}

// toolPin is what the proxy holds of one tool name: the digest it compares against and the newest verdict.
type toolPin struct {
	first      string // the pinned digest; empty until a list gave a readable entry
	recorded   bool   // first is the control plane's answer (or an admin pin), not only this proxy's memory
	admin      bool   // first is the admin's pin; such an entry does not count toward maxPinnedTools
	changed    bool   // the newest list's entry differs from first, had no digest, or was past the cap
	lastDigest string // the newest list's digest, empty when the entry had none
}

// toolPinCache is one server's tool pins for the run, keyed by the tool's own name.
type toolPinCache struct {
	mu     sync.Mutex
	byName map[string]*toolPin
	owned  int // entries that are not admin pins
}

// nameHash is the SHA-256 of a tool name in lower-case hex; the control plane never sees the name.
func nameHash(name string) string {
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:])
}

// digestLabel is "sha256:" and the first 12 hex digits of d, or "unreadable" for an entry with no digest.
func digestLabel(d string) string {
	hexDigits, ok := strings.CutPrefix(d, "sha256:")
	if !ok || hexDigits == "" {
		return "unreadable"
	}
	return "sha256:" + hexDigits[:min(12, len(hexDigits))]
}

// toolDescriptorsChanged is the verdict for one tool list message: changed[i] is true when entries[i], named
// names[i], must not reach the model, and pastLimit[i] is true when that is only because the server already has
// maxPinnedTools names pinned and this one is not among them. The first entry of a name decides the name's verdict
// and its recorded digest; every later entry of that name is changed whatever it holds. An admin's pin wins;
// otherwise the run's first-seen digest does, asked of the control plane once for all names not yet recorded.
func (x *mcpExchange) toolDescriptorsChanged(entries []json.RawMessage, names []string) (changed, pastLimit []bool) {
	s := x.server
	changed = make([]bool, len(entries))
	pastLimit = make([]bool, len(entries))
	digests := make([]string, len(entries))
	firstOf := make(map[string]int, len(entries))
	var send []toolDigest
	s.seen.mu.Lock()
	if s.seen.byName == nil {
		s.seen.byName = map[string]*toolPin{}
	}
	for i, e := range entries {
		name := names[i]
		if _, dup := firstOf[name]; dup {
			changed[i] = true
			continue
		}
		firstOf[name] = i
		d, err := types.MCPToolDescriptorDigest(e)
		if err != nil {
			d = ""
		}
		digests[i] = d
		pin, pinned := s.pins[name]
		tp := s.seen.byName[name]
		if tp == nil {
			if !pinned && s.seen.owned >= maxPinnedTools {
				changed[i], pastLimit[i] = true, true // past the cap: fail closed, with no entry to keep
				continue
			}
			tp = &toolPin{}
			s.seen.byName[name] = tp
			if !pinned {
				s.seen.owned++
			}
		}
		if pinned {
			tp.first, tp.recorded, tp.admin = pin, true, true
		} else if tp.first == "" && d != "" {
			tp.first = d
		}
		if !pinned && !tp.recorded && tp.first != "" {
			send = append(send, toolDigest{nameSHA256: nameHash(name), digest: tp.first})
		}
	}
	s.seen.mu.Unlock()

	var answered map[string]string
	if len(send) > 0 && x.p.approval != nil {
		answered, _ = x.p.approval.recordToolDigests(x.r.Context(), s.key, send)
	}

	s.seen.mu.Lock()
	defer s.seen.mu.Unlock()
	for name, i := range firstOf {
		tp := s.seen.byName[name]
		if tp == nil {
			continue
		}
		if first, ok := answered[nameHash(name)]; ok && !tp.admin {
			tp.first, tp.recorded = first, true
		}
		tp.lastDigest = digests[i]
		tp.changed = digests[i] == "" || digests[i] != tp.first
		changed[i] = tp.changed
	}
	return changed, pastLimit
}

// changedTool is the first and the newest digest of the tool named, and whether its newest list entry changed.
// A name with no entry while the server's cache is full is treated as changed, with pastLimit set: a list past
// the cap hides such names, and keeps no entry for them.
func (s *mcpServer) changedTool(name string) (first, now string, changed, pastLimit bool) {
	s.seen.mu.Lock()
	defer s.seen.mu.Unlock()
	tp := s.seen.byName[name]
	switch {
	case tp != nil && tp.changed:
		return tp.first, tp.lastDigest, true, false
	case tp == nil && s.seen.owned >= maxPinnedTools:
		return "", "", true, true
	}
	return "", "", false, false
}

// refuseChangedTools answers a body carrying a tools/call to a tool whose newest list entry changed, and reports
// whether it did. The whole body is refused, as refuseBlockedCalls refuses a batch with a blocked call. A call to
// a tool this proxy has no verdict for passes.
func (x *mcpExchange) refuseChangedTools(w http.ResponseWriter, msgs []mcpMessage, batch bool) bool {
	for _, m := range msgs {
		if m.tool == "" {
			continue
		}
		first, now, changed, pastLimit := x.server.changedTool(m.tool)
		switch {
		case pastLimit:
			x.record(egress.Deny, ruleSourceMCPDescriptorChanged, uuid.Nil,
				fmt.Sprintf("the tool is past the per-server pin limit of %d tools, so this run never listed it", maxPinnedTools))
			slog.WarnContext(x.r.Context(), "wardyn-proxy: MCP call refused, the tool is past the per-server pin limit",
				slog.String("run_id", x.p.runID.String()), slog.String("mcp_server", x.server.key))
			answerMCPRefused(w, msgs, batch, mcpPastPinLimitMessage)
			return true
		case changed:
			x.record(egress.Deny, ruleSourceMCPDescriptorChanged, uuid.Nil,
				fmt.Sprintf("the tool's description changed since this run first listed it: first %s, now %s",
					digestLabel(first), digestLabel(now)))
			answerMCPRefused(w, msgs, batch, mcpDescriptorChangedMessage)
			return true
		}
	}
	return false
}

// recordToolDigests posts one server's tools to the control plane and answers the first digest it holds for each
// name it kept, by name hash. Only a 200 is an answer; any other leaves the names unrecorded.
func (a *approvalClient) recordToolDigests(ctx context.Context, server string, seen []toolDigest) (map[string]string, error) {
	type tool struct {
		NameSHA256 string `json:"name_sha256"`
		Digest     string `json:"digest"`
	}
	req := struct {
		Server string `json:"server"`
		Tools  []tool `json:"tools"`
	}{Server: server, Tools: make([]tool, 0, len(seen))}
	for _, t := range seen {
		req.Tools = append(req.Tools, tool{NameSHA256: t.nameSHA256, Digest: t.digest})
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, approvalCallTimeout)
	defer cancel()
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost,
		controlPlaneEndpoint(a.base, "/api/v1/internal/mcp/tool-digests"), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("Authorization", "Bearer "+a.token.Get())
	resp, err := a.client.Do(hr)
	if err != nil {
		return nil, fmt.Errorf("record mcp tool digests: %w", err)
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("record mcp tool digests: status %d", resp.StatusCode)
	}
	var ans struct {
		Tools []struct {
			NameSHA256 string `json:"name_sha256"`
			First      string `json:"first"`
		} `json:"tools"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxToolDigestsAnswer)).Decode(&ans); err != nil {
		return nil, fmt.Errorf("decode mcp tool digests: %w", err)
	}
	sent := make(map[string]bool, len(seen))
	for _, t := range seen {
		sent[t.nameSHA256] = true
	}
	out := make(map[string]string, len(ans.Tools))
	for _, t := range ans.Tools {
		if sent[t.NameSHA256] && strings.HasPrefix(t.First, "sha256:") {
			out[t.NameSHA256] = t.First
		}
	}
	return out, nil
}
