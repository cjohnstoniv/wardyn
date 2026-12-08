// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"sync"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Vars, not consts, only so tests can shorten them.
var (
	// classCanaryWaitTimeout is each phase's wait for a pinned class's canary, longer than canaryWaitTimeout:
	// a sandboxed pod starts slower (a Kata guest boots its own kernel, gVisor starts its sentry), and a
	// class's pool may first need a node. It never delays boot, which checks no class: the re-check loop
	// runs the class checks at once after boot, and a create of a class not yet checked waits for its check.
	// Fixed, not a setting, as the general canary's wait is.
	classCanaryWaitTimeout = 5 * time.Minute
)

// pinnedCanaryClasses are the classes a class canary can run for: those a RuntimeClass is pinned to.
var pinnedCanaryClasses = []types.ConfinementClass{types.CC2, types.CC3}

// classKey names one pinned class in one runs namespace.
type classKey struct {
	class types.ConfinementClass
	ns    string
}

// classVerdict is one pinned class's live verdict in one runs namespace. It moves by the namespace
// verdict's rules (advanceVerdict); reason is what the last check that proved nothing showed.
type classVerdict struct {
	nsVerdict
	reason string
}

// classVerdicts is every pinned class's live verdict. Replaced whole, never changed in place. A key with no
// entry is a class whose first check in that namespace has not finished.
type classVerdicts struct {
	byKey map[classKey]classVerdict
}

// classCheckLocks keep the checks of one class from overlapping: the re-check loop's, and the first check a
// create runs when none has finished. Each class has a one-slot semaphore a waiter takes under its own ctx, so a
// create never waits on another check past its own deadline. publish serializes the write of a result into
// classNetPol, which two classes' checks share. The zero value is ready.
type classCheckLocks struct {
	once    sync.Once
	sems    [2]chan struct{}
	publish sync.Mutex
}

func (l *classCheckLocks) sem(c types.ConfinementClass) chan struct{} {
	l.once.Do(func() {
		for i := range l.sems {
			l.sems[i] = make(chan struct{}, 1)
		}
	})
	if c == types.CC3 {
		return l.sems[1]
	}
	return l.sems[0]
}

// acquire takes c's slot, or reports false once ctx ends first.
func (l *classCheckLocks) acquire(ctx context.Context, c types.ConfinementClass) bool {
	select {
	case l.sem(c) <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (l *classCheckLocks) release(c types.ConfinementClass) { <-l.sem(c) }

// classVerdict is the live verdict of k, and whether a check of it has finished.
func (d *Driver) classVerdict(k classKey) (classVerdict, bool) {
	cur := d.classNetPol.Load()
	if cur == nil {
		return classVerdict{}, false
	}
	v, ok := cur.byKey[k]
	return v, ok
}

// canaryClasses are the pinned classes to check: CC2 and CC3 where WARDYN_CONFINEMENT_MAP pins a RuntimeClass
// that resolves as a create resolves it (resolveRuntimeClassName). A pin that does not resolve is not offered
// and refuses every create already, so there is nothing to check.
func (d *Driver) canaryClasses(ctx context.Context) []canaryTarget {
	var out []canaryTarget
	for _, c := range pinnedCanaryClasses {
		if d.cfg.ConfinementRuntimes[c] == "" {
			continue
		}
		if name, _, err := d.resolveRuntimeClassName(ctx, c); err == nil && name != "" {
			out = append(out, canaryTarget{class: c, runtimeClass: name})
		}
	}
	return out
}

// recheckClasses runs each pinned class's canary in each runs namespace. first runs only the checks that no
// create has run yet.
func (d *Driver) recheckClasses(ctx context.Context, first bool) {
	for _, t := range d.canaryClasses(ctx) {
		for _, ns := range d.cfg.Namespaces {
			if ctx.Err() != nil {
				return
			}
			d.checkClass(ctx, ns, t, first)
		}
	}
}

// checkClass runs t's canary in ns and publishes the result; onlyFirst skips a class already checked there.
// A check cut short by ctx is no evidence and changes nothing.
func (d *Driver) checkClass(ctx context.Context, ns string, t canaryTarget, onlyFirst bool) {
	if !d.classLocks.acquire(ctx, t.class) {
		return // ctx ended before the class's other check did; no verdict follows, so the caller refuses
	}
	defer d.classLocks.release(t.class)
	key := classKey{class: t.class, ns: ns}
	if _, done := d.classVerdict(key); onlyFirst && done {
		return
	}
	verdict, err := d.runEgressCanaryOn(ctx, ns, t)
	if ctx.Err() != nil {
		return
	}
	now := d.now()
	d.classLocks.publish.Lock() // another class's check may publish between this load and store
	next := &classVerdicts{byKey: map[classKey]classVerdict{}}
	if cur := d.classNetPol.Load(); cur != nil {
		maps.Copy(next.byKey, cur.byKey)
	}
	prev, seen := next.byKey[key]
	v := classVerdict{nsVerdict: advanceVerdict(prev.nsVerdict, verdict, now), reason: classCheckReason(verdict, err)}
	next.byKey[key] = v
	d.classNetPol.Store(next)
	d.classLocks.publish.Unlock()

	attrs := []any{slog.String("class", string(t.class)), slog.String("runtime_class", t.runtimeClass), slog.String("namespace", ns),
		slog.String("result", stateOf(verdict).String()), slog.String("verdict", v.state.String()), slog.Time("checked_at", now)}
	if err != nil {
		attrs = append(attrs, slog.String("error", err.Error()))
	}
	switch {
	case (!seen || v.state != prev.state) && d.refuses(v.state):
		slog.Error("wardynd: k8s egress canary on a confinement class's own nodes does not prove NetworkPolicy enforced; that class is withdrawn "+
			"and its new sandboxes are refused, other classes keep starting, running sandboxes keep running", attrs...)
	case !seen || v.state != prev.state:
		slog.Info("wardynd: k8s egress canary on a confinement class's own nodes set its NetworkPolicy verdict", attrs...)
	case v.strikes > 0:
		attrs = append(attrs, slog.Int("failed_checks", v.strikes), slog.Int("of", canaryRecheckStrikes))
		slog.Warn("wardynd: k8s egress canary on a confinement class's own nodes proved nothing either way; the verdict moves only after repeated such checks", attrs...)
	}
	if !seen || v.state != prev.state || !v.verdictAt.Equal(prev.verdictAt) {
		if f := d.netPolChanged.Load(); f != nil {
			(*f)()
		}
	}
}

// classCheckReason says what one class check showed when it proved nothing, for the refusal; "" on proof.
func classCheckReason(verdict canaryVerdict, err error) string {
	switch verdict {
	case canaryEnforced:
		return ""
	case canaryUnenforced:
		return "the canary pod connected through a deny-all NetworkPolicy"
	case canaryAcknowledged:
		return "phase A failed in the shape of an ambient default-deny NetworkPolicy, which the operator acknowledged; nothing was proven"
	}
	if err != nil {
		return err.Error()
	}
	return "the check could not tell"
}

// classOffered reports whether Classes offers c: no runs namespace has a finished check of c that refuses new
// sandboxes. A namespace whose first check has not finished does not withdraw it: a create there waits for
// that check (classNetPolRefusal), so no sandbox starts on an unchecked class.
func (d *Driver) classOffered(c types.ConfinementClass) bool {
	for _, ns := range d.cfg.Namespaces {
		if v, done := d.classVerdict(classKey{class: c, ns: ns}); done && d.refuses(v.state) {
			return false
		}
	}
	return true
}

// classNetPolChecks are the verdicts of classes, as health reads them: each class's worst namespace, with the
// time of the check behind it. A class with a namespace not yet checked and nothing worse elsewhere reads
// with no verdict.
func (d *Driver) classNetPolChecks(classes []types.ConfinementClass) []runner.ClassNetPolCheck {
	var out []runner.ClassNetPolCheck
	for _, c := range classes {
		chk := runner.ClassNetPolCheck{Class: c}
		pending := false
		for _, ns := range d.cfg.Namespaces {
			v, done := d.classVerdict(classKey{class: c, ns: ns})
			if !done {
				pending = true
				continue
			}
			chk.NetPolCheck = runner.WorseNetPolCheck(chk.NetPolCheck, runner.NetPolCheck{Verdict: d.wireVerdict(v.state), At: v.verdictAt})
		}
		if pending && (chk.Verdict == "" || chk.Verdict == runner.NetPolEnforced) {
			chk.NetPolCheck = runner.NetPolCheck{}
		}
		out = append(out, chk)
	}
	return out
}

// classNetPolRefusal says why a new sandbox of class may not start in ns, or nil. CC1, and a class with no
// pin, is the general canary's (netPolRefusal). A pinned class not yet checked in ns is checked now, bounded
// by ctx, so a create right after boot waits for the check rather than starting unchecked.
func (d *Driver) classNetPolRefusal(ctx context.Context, ns string, class types.ConfinementClass) error {
	rc := d.cfg.ConfinementRuntimes[class]
	if (class != types.CC2 && class != types.CC3) || rc == "" {
		return nil
	}
	key := classKey{class: class, ns: ns}
	if _, done := d.classVerdict(key); !done {
		d.checkClass(ctx, ns, canaryTarget{class: class, runtimeClass: rc}, true)
	}
	v, done := d.classVerdict(key)
	if !done {
		cause := context.Cause(ctx)
		if cause == nil {
			cause = errors.New("it did not run")
		}
		return fmt.Errorf("k8s: refusing a new %s sandbox in namespace %q: %w on that class's own nodes (RuntimeClass %q): the class check did not finish: %w",
			class, ns, errNetPolNotProven, rc, cause)
	}
	if !d.refuses(v.state) {
		return nil
	}
	why := ""
	if v.reason != "" {
		why = "; the last check: " + v.reason
	}
	return fmt.Errorf("k8s: refusing a new %s sandbox in namespace %q: %w on that class's own nodes (RuntimeClass %q: %s, checked %s%s). "+
		"%s is withdrawn until a check proves it; other classes keep starting, and running sandboxes keep running",
		class, ns, errNetPolNotProven, rc, v.state, v.verdictAt.UTC().Format(time.RFC3339), why, class)
}

// classReady reports, without running a check, whether a new pod of class may be created in ns now: the
// warm pools' test, which never waits for a check.
func (d *Driver) classReady(ns string, class types.ConfinementClass) bool {
	if (class != types.CC2 && class != types.CC3) || d.cfg.ConfinementRuntimes[class] == "" {
		return true
	}
	v, done := d.classVerdict(classKey{class: class, ns: ns})
	return done && !d.refuses(v.state)
}
