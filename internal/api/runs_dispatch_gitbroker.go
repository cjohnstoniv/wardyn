// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"log/slog"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/domainmatch"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The dispatch-time half of "a brokered forge is single-lane": which forges the
// git broker serves, which egress entries belong to them, and what a brokered run
// therefore loses — the managed host names and the forge's SSH endpoint
// (confineGitBrokerEgress), plus the ssh_key / git_pat CREDENTIALS themselves
// (dropBrokeredGrants), audited so neither withholding is silent. Split out of
// runs_dispatch.go for the file-size gate; behaviour is unchanged and the
// policy-write half still lives in policy.go (validateGrantLaneExclusivity),
// reading the SAME gitBrokerForges list.

// gitBrokerForges are the forges Option C's git-broker serves. Distinct from
// gitBrokerManagedHosts on purpose: that list is the set of host NAMES the
// /wardyn/gh/ route actually re-originates to, and ssh.github.com is not one of
// them — the broker speaks smart-HTTP, never SSH. Keep it meaning exactly that.
// (Both lists now feed promoteSkipHosts, so that consumer no longer distinguishes
// them; the route it names is what does.) This list is the input to
// gitBrokerSSHEndpoints, and to the policy-write refusal
// (validateGrantLaneExclusivity, policy.go), so both halves of the single-lane
// rule read from ONE place. The broker is github.com-only in v1.
var gitBrokerForges = []string{"github.com"}

// gitBrokerSSHEndpoints returns the SSH-over-443 endpoints of the brokered forges
// ("ssh.github.com:443"), via sshOver443Endpoint so the forge→endpoint mapping
// lives in exactly one place.
func gitBrokerSSHEndpoints() []string {
	out := make([]string, 0, len(gitBrokerForges))
	for _, f := range gitBrokerForges {
		if ep, ok := sshOver443Endpoint(f); ok {
			out = append(out, ep)
		}
	}
	return out
}

// gitBrokerSSHHosts is gitBrokerSSHEndpoints with the ":443" stripped
// ("ssh.github.com"). Every consumer wants the BARE host — the deny must cover
// every port (confineGitBrokerEgress), and the promotion skip map keys on a bare
// host (promoteSkipHosts, record.go) — so strip it once, here.
func gitBrokerSSHHosts() []string {
	out := gitBrokerSSHEndpoints()
	for i, ep := range out {
		out[i] = egressEntryHost(ep)
	}
	return out
}

// confineGitBrokerEgress makes the git-broker route the ONLY route to a brokered
// forge: it strips every gitBrokerManagedHosts entry AND each brokered forge's
// SSH-over-443 endpoint from the allowlist, denies all of them outright, and
// returns what it removed (nil = nothing to do: no brokered repo, no broker route).
// The SSH deny is the BARE host so it covers every port; a ":443"-only deny would
// leave ssh.github.com:22 reachable under allow_all_egress. The SSH lane is closed
// on purpose, do not restore it: an ssh_key run would hold an uninspectable second
// push route. validateGrantLaneExclusivity (policy.go) refuses new policies with both
// lanes; this is the fail-closed half for stored ones. git_pat's CREDENTIAL is withheld
// too (dropBrokeredGrants). The deny is the load-bearing half: deny beats allow AND
// allow_all_egress. "Only route" is the only CONVENIENT route, not the only conceivable
// one: NAME-based denies do not bind an IP LITERAL (docs/POLICIES.md); never restate it without that.
func confineGitBrokerEgress(policy *types.RunPolicySpec, gitGrants map[string]uuid.UUID) []string {
	// Denying the forge does not break the broker: handleGitBroker re-originates to it through the proxy transport
	// after vetURL (the SSRF/private-IP guard), never through the policy evaluator.
	if len(gitGrants) == 0 {
		return nil
	}
	sshHosts := gitBrokerSSHHosts()                             // bare, so the deny covers every port
	kept, dropped := policy.AllowedDomains[:0:0], []string(nil) // :0:0 — never alias the caller's array
	for _, d := range policy.AllowedDomains {
		if gitBrokerManaged(d) || slices.Contains(sshHosts, egressEntryHost(d)) {
			dropped = append(dropped, d)
			continue
		}
		kept = append(kept, d)
	}
	policy.AllowedDomains = kept
	// Keyed on the RAW entry, NOT egressEntryHost(d) — do not "tidy" this now that
	// the helper exists. A policy that already denies "github.com:443" must still
	// get the stronger bare-host deny added: normalizing the key would suppress it
	// as a duplicate and leave github.com:22 reachable under allow_all_egress. The
	// whole suite passes with that one-token edit except TestConfineGitBrokerEgress'
	// pre-existing-:443-deny case, which exists to catch exactly it.
	denied := map[string]bool{}
	for _, d := range policy.DeniedDomains {
		denied[strings.ToLower(strings.TrimSpace(d))] = true
	}
	add := []string(nil)
	for _, h := range append(append([]string(nil), gitBrokerManagedHosts...), sshHosts...) {
		if !denied[h] {
			add = append(add, h)
		}
	}
	if len(add) > 0 {
		policy.DeniedDomains = append(append([]string(nil), policy.DeniedDomains...), add...)
		dropped = append(dropped, add...)
	}
	return dropped
}

// gitBrokerManaged reports whether ONE egress-allowlist entry names a host the
// git-broker manages — an exact host, a "*." wildcard entry the broker's own
// wildcard covers, or either carrying a ":port" qualifier. Normalization mirrors
// proxy.CompilePolicy (lowercase, trailing dot stripped) so what is subtracted is
// exactly what the proxy would otherwise have allowed.
func gitBrokerManaged(entry string) bool {
	h := egressEntryHost(entry)
	for _, m := range gitBrokerManagedHosts {
		if suffix, wild := strings.CutPrefix(m, "*"); wild {
			if strings.HasSuffix(h, suffix) {
				return true
			}
			continue
		}
		if h == m {
			return true
		}
	}
	return false
}

// egressEntryHost normalizes ONE egress-list entry to its bare host: lowercased,
// ":port" qualifier and trailing dot stripped. An entry with at most one ":" (DNS
// name, IPv4, "*." wildcard) is cut at that ":". This is NOT domainmatch.Classify,
// which honours only ports 1..65535: "github.com:0" yields "github.com" here and
// matches nothing there; proxy.ValidDomainEntry rejects it at policy write.
// More than one ":" is an IPv6 literal, never cut at a colon. Brackets are dropped
// and the rest goes through domainmatch.Classify, so "[addr]:port" sheds only a valid
// port and the address is keyed on the canonical form the proxy derives
// ("2001:0DB8::0001" and "[2001:db8::1]:443" are both "2001:db8::1"). A spelling
// net.ParseIP cannot read, such as "fe80::1%eth0", stays verbatim.
// ui/src/app/lib/capabilities.ts mirrors this rule; the shared CAP_MATCH_CASES
// table pins both.
func egressEntryHost(entry string) string {
	h := strings.ToLower(strings.TrimSpace(entry))
	if strings.Count(h, ":") > 1 {
		if inner, ok := strings.CutPrefix(h, "["); ok && strings.HasSuffix(inner, "]") {
			h = strings.TrimSuffix(inner, "]") // "[2001:db8::1]" -> "2001:db8::1"
		}
		exact, wild, _ := domainmatch.Classify(h)
		if wild != "" {
			return "*" + wild
		}
		return exact
	}
	if host, _, ok := strings.Cut(h, ":"); ok { // "github.com:443" -> "github.com"
		h = host
	}
	return strings.TrimSuffix(h, ".")
}

// auditBrokeredGrantDrop warns + records the audit event for one kind's withheld
// hosts, and is a no-op when nothing was withheld. Both drops route through here
// so neither can ever become the silent one: the operator asked for a credential
// and is not getting it, so the run says which kind, which hosts, and why.
func (s *Server) auditBrokeredGrantDrop(ctx context.Context, runID uuid.UUID, kind, action string, hosts []string, note string) {
	if len(hosts) == 0 {
		return
	}
	slog.WarnContext(ctx, "wardynd: brokered run — withholding "+kind+" grant(s) for the brokered forge; a brokered forge is single-lane, push through the git broker",
		slog.String("run_id", runID.String()), slog.Any("hosts", hosts))
	s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", action,
		runID.String(), "failure", mustJSON(map[string]any{"reason": "brokered_forge", "dropped_hosts": hosts, "note": note})))
}

// dropBrokeredGrants withholds the {host: grant_id} entries whose host belongs
// to a BROKERED forge, returning the survivors (never the caller's map, which
// other phases still read) and the hosts dropped, sorted; nil when there is nothing
// to drop. brokeredHost is the per-kind same-forge test (brokeredForgeSSHHost for
// ssh_key, brokeredForgeHost for git_pat). The credential goes, not just the lane:
// a stored policy can still hold both grants (validateGrantLaneExclusivity refuses
// new writes only), so the run would export WARDYN_SSH_GRANTS and the mint route
// would serve the key (isBrokeredGitGrant matches github_token ids only): a key
// resident in a sandbox that cannot reach its forge, re-mintable all run (docs/POLICIES.md:
// "the agent process can re-mint the same private key for itself at any point in the run").
// git_pat is the same liability, and "brokered" is a RUN-time fact (augmentGitBrokerGrants),
// so this runs at dispatch; non-brokered forges and non-brokered runs are untouched.
func dropBrokeredGrants(grants map[string]string, gitGrants map[string]uuid.UUID, brokeredHost func(string) bool) (map[string]string, []string) {
	if len(grants) == 0 || len(gitGrants) == 0 {
		return grants, nil
	}
	kept, dropped := map[string]string{}, []string(nil)
	for host, grantID := range grants {
		if brokeredHost(host) {
			dropped = append(dropped, host)
			continue
		}
		kept[host] = grantID
	}
	slices.Sort(dropped)
	return kept, dropped
}

// brokeredForgeSSHHost is the ssh_key same-forge test: sshOver443Endpoint folds
// "github.com" and "ssh.github.com" onto one endpoint, compared against
// gitBrokerSSHEndpoints.
func brokeredForgeSSHHost(host string) bool {
	ep, ok := sshOver443Endpoint(host)
	return ok && slices.Contains(gitBrokerSSHEndpoints(), ep)
}

// brokeredForgeHost is the git_pat/HTTPS same-forge test: the host IS a brokered
// forge or a subdomain of one. Derived from gitBrokerForges so both halves of the
// single-lane rule still read from ONE list, and deliberately the same shape as
// wardyn-git-helper's isGitHubHost ("github.com" or "*.github.com") — the helper's
// refusal and this withholding must cover the same hosts or one of them is a
// credential path the other thinks is closed.
func brokeredForgeHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	for _, f := range gitBrokerForges {
		if h == f || strings.HasSuffix(h, "."+f) {
			return true
		}
	}
	return false
}
