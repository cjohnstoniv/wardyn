// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The rows a held call raised for itself beside its key's current one (install), and the one rule every yes of
// the key passes: no call is sent on a yes while the key holds a no for the run, or while another approval of
// the key is undecided and was not read for this decision. A door reads those rows (readOthers) inside its
// waiting slot, one at a time, under one approvalCallTimeout, and decides under c.mu (keep, claimLocked).

// maxMCPOwnRows bounds a key's own rows, with the raises in flight that may add one (reserve).
const maxMCPOwnRows = 64

// mcpVerdict is what a locked decision on a yes came to.
type mcpVerdict int

const (
	verdictLost   mcpVerdict = iota // not this caller's to spend (spent, or never filed): it asks again
	verdictSend                     // the caller sends, under the approval it decided on
	verdictNo                       // key holds a no for the run: the caller is refused naming it
	verdictUnread                   // another approval of key is undecided and was not read: read again next tick
)

// reserve holds room for one more own row of key before a raise is sent, so a raise answered with a new row
// always fits: false, and nothing raised, once key's own rows and the raises in flight reach maxMCPOwnRows. A
// key holding a no for the run returns that no and reserves nothing, so nobody is asked again. Rows read
// approved count too: they leave only once no call of key waits (tidy), which keeps a busy key bounded. The
// caller holds a waiting slot, so key is filed, and releases the room once its raise is filed or failed.
func (c *mcpCalls) reserve(key string) (uuid.UUID, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := c.byKey[key]
	switch {
	case k != nil && k.state == apDenied:
		return k.id, false
	case k == nil || len(k.own)+k.raising >= maxMCPOwnRows:
		return uuid.Nil, false
	}
	k.raising++
	return uuid.Nil, true
}

// release gives back the room reserve held.
func (c *mcpCalls) release(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if k := c.byKey[key]; k != nil && k.raising > 0 {
		k.raising--
	}
}

// reserveRow is reserve for a door about to raise, inside its waiting slot and window. When key's rows are full
// it reads them once (readOthers, one approvalCallTimeout), so rows the control plane has since closed leave,
// and reserves again. It returns key's no for the run when reserve finds one, on either attempt, which the
// caller refuses with.
// On true the caller releases the room once its raise is filed or failed.
func (p *Proxy) reserveRow(ctx context.Context, calls *mcpCalls, key string, settle func(uuid.UUID, types.ApprovalRequest)) (uuid.UUID, bool) {
	if no, ok := calls.reserve(key); ok || no != uuid.Nil {
		return no, ok
	}
	p.readOthers(ctx, calls, key, uuid.Nil, settle)
	return calls.reserve(key)
}

// settler is the settle a door's reads hand their answers to: once for a host hold's table; hash, when set, is
// an MCP call's, whose no for the run is also recorded for the call whatever its operation key (decline).
func (c *mcpCalls) settler(key, hash string, once bool) func(uuid.UUID, types.ApprovalRequest) {
	return func(id uuid.UUID, ar types.ApprovalRequest) {
		if c.settle(key, id, ar, once) && hash != "" {
			c.decline(hash, id)
		}
	}
}

// unreadOther reports whether k has an approval other than self that is undecided as far as this proxy knows and
// is not among read: an own row, or the current one while it is pending. A row filed after read was built is not
// among it. The caller holds c.mu.
func unreadOther(k *mcpCallKey, read map[uuid.UUID]bool, self uuid.UUID) bool {
	if k.id != uuid.Nil && k.id != self && k.state == apPending && !read[k.id] {
		return true
	}
	for id, st := range k.own {
		if id != self && st == apPending && !read[id] {
			return true
		}
	}
	return false
}

// pendingOthers is the approvals unreadOther would wait on for self, none once key holds a no.
func (c *mcpCalls) pendingOthers(key string, self uuid.UUID) []uuid.UUID {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := c.byKey[key]
	if k == nil || k.state == apDenied {
		return nil
	}
	var ids []uuid.UUID
	if k.id != uuid.Nil && k.id != self && k.state == apPending {
		ids = append(ids, k.id)
	}
	for id, st := range k.own {
		if id != self && st == apPending {
			ids = append(ids, id)
		}
	}
	return ids
}

// claimLocked spends approval id on key, which the caller has read is approved, once every other undecided
// approval of key is in read: verdictSend for exactly one caller. Only key's current approval, or one a call
// raised for itself (install), can be claimed, each once. While key holds a no for the run nothing is claimed,
// and that no is returned. The caller holds c.mu.
func (c *mcpCalls) claimLocked(key string, id uuid.UUID, read map[uuid.UUID]bool) (uuid.UUID, mcpVerdict) {
	k := c.byKey[key]
	switch {
	case k == nil || id == uuid.Nil:
		return uuid.Nil, verdictLost
	case k.state == apDenied:
		return k.id, verdictNo
	case k.spent[id] || k.id != id && k.own[id] == apNone:
		return uuid.Nil, verdictLost
	case unreadOther(k, read, id):
		return uuid.Nil, verdictUnread
	}
	c.take(key, k, id)
	return uuid.Nil, verdictSend
}

// claimAs is claimLocked under c.mu.
func (c *mcpCalls) claimAs(key string, id uuid.UUID, read map[uuid.UUID]bool) (uuid.UUID, mcpVerdict) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.claimLocked(key, id, read)
}

// take spends approval id of key, its current one or an own row. The caller holds c.mu.
func (c *mcpCalls) take(key string, k *mcpCallKey, id uuid.UUID) {
	delete(k.own, id)
	if k.id == id {
		c.spend(key, k)
		return
	}
	if k.spent == nil {
		k.spent = map[uuid.UUID]bool{}
	}
	k.spent[id] = true
}

// claim spends approval id of key without the checks a yes needs, for a no decided once (host): true for exactly
// one caller.
func (c *mcpCalls) claim(key string, id uuid.UUID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := c.byKey[key]
	if k == nil || id == uuid.Nil || k.state == apDenied || k.spent[id] || k.id != id && k.own[id] == apNone {
		return false
	}
	c.take(key, k, id)
	return true
}

// keep makes approval id, a yes for the run, key's kept answer, so admitKept passes later requests on it, once
// every other undecided approval of key is in read; the same step reports whether the caller may send. Only key's
// current approval or one of its own rows can be kept, so keep only swaps rows and never grows own.
func (c *mcpCalls) keep(key string, id uuid.UUID, read map[uuid.UUID]bool) (uuid.UUID, mcpVerdict) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := c.byKey[key]
	switch {
	case k == nil || id == uuid.Nil:
		return uuid.Nil, verdictLost
	case k.state == apDenied:
		return k.id, verdictNo
	case k.id != id && k.own[id] == apNone:
		return uuid.Nil, verdictLost
	case unreadOther(k, read, id):
		return uuid.Nil, verdictUnread
	}
	if k.id != uuid.Nil && k.id != id {
		k.own[k.id] = k.state // the row it displaces stays its calls' own
	}
	delete(k.own, id)
	k.id, k.state = id, apApproved
	return uuid.Nil, verdictSend
}

// readYes records that own row id of key was read approved: its raiser's to claim, and dropped (tidy) once no
// call of key waits. The current row is left to its waiters.
func (c *mcpCalls) readYes(key string, id uuid.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if k := c.byKey[key]; k != nil && k.own[id] == apPending {
		k.own[id] = apApproved
		c.tidy(key, k)
	}
}

// settle feeds an answer read for another approval of key into the table: a no for the run becomes key's
// (update), a no decided once (a host hold's, when once is set) is spent on nobody, a yes on an own row is
// recorded as read, and a closed row leaves. It reports a no for the run.
func (c *mcpCalls) settle(key string, id uuid.UUID, ar types.ApprovalRequest, once bool) bool {
	switch {
	case ar.State == types.ApprovalDenied && once && ar.DecisionScope == types.ScopeOnce:
		c.claim(key, id)
	case ar.State == types.ApprovalDenied:
		c.update(key, id, apDenied)
		return true
	case ar.State == types.ApprovalApproved:
		c.readYes(key, id)
	case ar.State == types.ApprovalExpired || ar.State == types.ApprovalCancelled:
		c.update(key, id, apNone)
	}
	return false
}

// readOthers reads, outside the table's lock, each approval of key other than self that is undecided, one at a
// time and all under one approvalCallTimeout, and hands every answer it read to settle. It returns the rows it
// read; one that could not be read is left out, so the decision after it does not send.
func (p *Proxy) readOthers(ctx context.Context, calls *mcpCalls, key string, self uuid.UUID, settle func(uuid.UUID, types.ApprovalRequest)) map[uuid.UUID]bool {
	ids := calls.pendingOthers(key, self)
	if len(ids) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, approvalCallTimeout)
	defer cancel()
	read := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		if ar, ok := p.approval.fetch(ctx, id); ok {
			settle(id, ar)
			read[id] = true
		}
	}
	return read
}
