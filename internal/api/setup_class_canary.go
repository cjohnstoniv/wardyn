// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// classCanaryPlace is one place's canary verdict on a pinned class's own nodes.
type classCanaryPlace struct {
	where string
	check runner.NetPolCheck
}

// classCanaryRows are setup status's per-class egress rows, k8s_class_egress_containment:<class>: one row per
// pinned class, from wardynd's own Kubernetes substrate (local) and each connected runner's caps. A row
// takes the worst verdict across those places. An offline runner is left out, as classPoolRows leaves it
// out; an older runner, which checks no class, never says.
func (s *Server) classCanaryRows(ctx context.Context, local []runner.ClassNetPolCheck) []SetupCheck {
	byClass := map[types.ConfinementClass][]classCanaryPlace{}
	add := func(checks []runner.ClassNetPolCheck, where string) {
		for _, c := range checks {
			byClass[c.Class] = append(byClass[c.Class], classCanaryPlace{where: where, check: c.NetPolCheck})
		}
	}
	add(local, "this server's cluster")
	s.runnerStreams.subsMu.Lock()
	ids := slices.SortedFunc(maps.Keys(s.runnerStreams.subs), func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	eps := make([]runnerEndpoint, 0, len(ids))
	for _, id := range ids {
		eps = append(eps, s.runnerStreams.subs[id])
	}
	s.runnerStreams.subsMu.Unlock()
	for i, ep := range eps {
		if _, err := ep.sub.Classes(ctx); err != nil { // offline, or no caps yet
			continue
		}
		if c, ok := ep.sub.Caps(); ok {
			add(c.Support.ClassNetworkPolicyChecks, "runner "+ids[i].String())
		}
	}
	var rows []SetupCheck
	for _, c := range slices.Sorted(maps.Keys(byClass)) {
		if chk, ok := classCanaryCheck(c, byClass[c]); ok {
			rows = append(rows, chk)
		}
	}
	return rows
}

// classCanaryCheck words one class's row from its places: the worst verdict, and where it holds. A place with
// no verdict is a first check not finished. Never Blocking: the other classes keep starting.
func classCanaryCheck(class types.ConfinementClass, places []classCanaryPlace) (SetupCheck, bool) {
	if len(places) == 0 {
		return SetupCheck{}, false
	}
	var worst runner.NetPolCheck
	for _, p := range places {
		worst = runner.WorseNetPolCheck(worst, p.check)
	}
	pending := slices.ContainsFunc(places, func(p classCanaryPlace) bool { return !runner.KnownNetPolVerdict(p.check.Verdict) })
	if pending && (worst.Verdict == "" || worst.Verdict == runner.NetPolEnforced) {
		worst = runner.NetPolCheck{}
	}
	var where []string
	for _, p := range places {
		if p.check.Verdict == worst.Verdict || worst.Verdict == "" && !runner.KnownNetPolVerdict(p.check.Verdict) {
			where = append(where, p.where)
		}
	}
	places3 := strings.Join(where[:min(3, len(where))], ", ")
	if len(where) > 3 {
		places3 += fmt.Sprintf(" and %d more", len(where)-3)
	}
	cc := string(class)
	at := worst.At.UTC().Format("2006-01-02 15:04") + " UTC"
	id, label := "k8s_class_egress_containment:"+cc, cc+" egress containment"
	switch worst.Verdict {
	case runner.NetPolNotProven, runner.NetPolRefused:
		return SetupCheck{ID: id, Label: label, Status: "fail",
			Detail: "Withdrawn. The canary on the " + cc + " nodes, run under that class's RuntimeClass, has not proved that a deny-all " +
				"NetworkPolicy blocks egress there (" + worst.Verdict + ", checked " + at + "), so " + cc + " is not offered and its new " +
				"sandboxes are refused. Other classes keep starting, and runs already going keep going. Where: " + places3 + ".",
			Fix: "Check that the " + cc + " nodes can start the wardyn-proxy image under that RuntimeClass, and that the cluster's CNI " +
				"enforces NetworkPolicy on those nodes. Wardyn checks again every 10 minutes, and a restart checks at once."}, true
	case runner.NetPolUnenforced:
		return SetupCheck{ID: id, Label: label, Status: "fail",
			Detail: "Not enforcing. The check at " + at + " showed that a deny-all NetworkPolicy does not block egress on the " + cc +
				" nodes. The operator accepted that risk with WARDYN_K8S_ALLOW_UNENFORCED_NETPOL=1 (helm: env.WARDYN_K8S_ALLOW_UNENFORCED_NETPOL), " +
				"so new " + cc + " sandboxes are still created with egress unconfined. Where: " + places3 + ".",
			Fix: "Unset WARDYN_K8S_ALLOW_UNENFORCED_NETPOL (helm: env.WARDYN_K8S_ALLOW_UNENFORCED_NETPOL) and fix the cluster's " +
				"CNI/NetworkPolicy support on the " + cc + " nodes."}, true
	case runner.NetPolAcknowledged:
		return SetupCheck{ID: id, Label: label, Status: "warn",
			Detail: "Acknowledged, not proven. On the " + cc + " nodes the canary failed in the shape of an ambient default-deny " +
				"NetworkPolicy, which the operator acknowledged with WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY=1. Where: " + places3 + ".",
			Fix: "Exempt Wardyn's own pods from the platform's ambient policy so the canary can run its deny-all test, then unset " +
				"WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY (helm: env.WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY)."}, true
	case runner.NetPolEnforced:
		return SetupCheck{ID: id, Label: label, Status: "ok",
			Detail: "Enforcing · NetworkPolicy on the " + cc + " nodes. A canary pod under that class's RuntimeClass showed that a deny-all " +
				"policy blocks egress there. Last confirmed " + at + "; checked again every 10 minutes."}, true
	}
	return SetupCheck{ID: id, Label: label, Status: "warn",
		Detail: "Not checked yet. The first canary on the " + cc + " nodes has not finished; a new " + cc + " sandbox waits for it. " +
			"Where: " + places3 + ".",
		Fix: "Nothing to do unless this row stays: the check can take a few minutes while those nodes start the canary pod."}, true
}

// classWithdrawnNote is what a confinement_class_unsupported refusal adds when the class is pinned but withdrawn
// because its canary did not prove NetworkPolicy enforced on its own nodes; "" otherwise.
func classWithdrawnNote(checks []runner.ClassNetPolCheck, class types.ConfinementClass) string {
	var worst runner.NetPolCheck
	for _, c := range checks {
		if c.Class == class && (c.Verdict == runner.NetPolNotProven || c.Verdict == runner.NetPolRefused) {
			worst = runner.WorseNetPolCheck(worst, c.NetPolCheck)
		}
	}
	if worst.Verdict == "" {
		return ""
	}
	return fmt.Sprintf("; %s is withdrawn: the NetworkPolicy canary on its own nodes reads %s (checked %s), and other classes keep starting",
		class, worst.Verdict, worst.At.UTC().Format(time.RFC3339))
}
