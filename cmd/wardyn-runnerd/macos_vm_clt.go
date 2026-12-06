// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package main

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
)

// The Command Line Tools retry: a ready base whose tools update found no Tools offer withholds every harness,
// and softwareupdate's offer comes back by itself. While serving, the runner asks for a tools update again on a
// doubling wait, from derivedRetryMin up to derivedRetryMax, and never gives up. The update is an automatic one:
// the helper runs it because macvm.NeedsBaseToolsUpdate does not hold a harness the Tools withheld.

// cltWithheldLine is `macos-vm status`'s line for a ready base whose harnesses the Command Line Tools withheld.
const cltWithheldLine = "withheld: every harness, until Apple's Command Line Tools install. While serving, and only on AC power, the runner tries a tools update again by itself, waiting 1 to 30 minutes between tries. To try now, run `wardyn-runnerd macos-vm update-tools`."

// cltNow is checkCLT's clock (tests).
var cltNow = time.Now

// cltWait is the wait before the next tools update after fails tries that found no Tools.
func cltWait(fails int) time.Duration {
	if fails >= 5 {
		return derivedRetryMax
	}
	return min(derivedRetryMin<<fails, derivedRetryMax)
}

// cltKey is the retry's key for the base whose manifest is man: Standard as that prepare made it (a new prepare
// is another base), and the pinned tools version.
func cltKey(man macvm.Manifest) string {
	v := -1
	if t, err := macvm.ShippedTooling(); err == nil {
		v = t.Version
	}
	return macvm.StandardBase + " " + man.CreatedAt.UTC().Format(time.RFC3339Nano) + " tools " + strconv.Itoa(v)
}

// cltWithheld says whether the tools record rec withholds a harness because the Command Line Tools did not
// install.
func cltWithheld(rec macvm.ToolsRecord) bool {
	for _, w := range rec.Withheld {
		if strings.HasPrefix(w.Reason, macvm.CLTFailurePrefix) {
			return true
		}
	}
	return false
}

// checkCLT is the Command Line Tools trigger for the ready base whose manifest is man. While its tools record
// withholds a harness for the Tools, it asks for a tools update once the wait is over: Fails tries asked so
// far, and Due counted from the last ask. A try that again finds no Tools leaves the record, TriedAt and all, as
// it was (macvm's CLTRetry), so the wait does not run from that try's end; the record's TriedAt counts only when
// it is later. Restart resets the backoff. The next eligible check retries once at least one minute has passed
// since the last recorded try. It
// asks only while serving, while no prepare, tools update or edit of this runner lives, one at a time, and on AC
// power: on battery the update would hold a VM slot while it waits for AC, so the ask waits instead, and uses no
// try. Nothing is held while it waits. A base whose guest agent drifted is left to checkAgent's update until that
// update has started; once it has ended with the Tools still withheld, the retry goes on. The state resets when the
// Tools install, or the base or its pins change.
func (m *macOSVMs) checkCLT(man macvm.Manifest) {
	m.mu.Lock()
	driftPending := man.AgentVersion != "" && man.AgentVersion != m.version && m.drift.started != man.AgentVersion
	m.mu.Unlock()
	if driftPending {
		return // checkAgent's update installs the Tools too
	}
	rec, err := macvm.ReadToolsRecord(m.layout.BaseDir(0))
	if err != nil || !cltWithheld(rec) {
		m.mu.Lock()
		m.clt = derivedBackoff{}
		m.mu.Unlock()
		return
	}
	key := cltKey(man)
	m.mu.Lock()
	serving := m.ctx != nil
	bo := m.clt
	if bo.Key != key {
		bo = derivedBackoff{Key: key}
	}
	if end := rec.TriedAt.Add(cltWait(bo.Fails)); end.After(bo.Due) {
		bo.Due = end
	}
	m.clt = bo
	m.mu.Unlock()
	if !serving || cltNow().Before(bo.Due) || m.jobBusy() || !m.onAC() {
		return
	}
	now := cltNow()
	m.mu.Lock()
	m.clt = derivedBackoff{Key: key, Fails: bo.Fails + 1, Due: now.Add(cltWait(bo.Fails + 1))}
	m.mu.Unlock()
	slog.Warn("macOS VM base: the Command Line Tools did not install, so every harness is withheld; a tools update tries again", "tries", bo.Fails+1)
	if m.toolsUpdate != nil {
		m.toolsUpdate(man, true)
	}
}

// onAC says the Mac is on AC power (m.power, else pmset); a read that fails counts as battery, as a tools
// update's own wait has it.
func (m *macOSVMs) onAC() bool {
	p := m.power
	if p == nil {
		p = macvm.PmsetPower{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ac, err := p.OnAC(ctx)
	return err == nil && ac
}
