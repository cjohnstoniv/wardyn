// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// runner_resident ssh_key and git_pat (design 0.9 §7.4, §6): neither has a
// sandbox field to carry a placeholder. The sandbox mints both through its
// proxy, the ssh key into a 0400 file at clone time and the PAT through the git
// credential helper; for a resident grant the runner's proxy answers that mint
// from ProxyConfig.ResidentMints, whose Token the runner fills from its
// keystore, and never past ExpiresAt.

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/broker"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// residentPATBrokered is the refusal of a runner_resident git_pat while the PAT
// broker is on: the broker would mint that PAT proxy-side, so it is never also
// resident. Create, dispatch and revive refuse with it.
const residentPATBrokered = "a git_pat is brokered proxy-side while WARDYN_GIT_PAT_BROKER is on"

// authorResidentMints authors the run's runner_resident ssh_key and git_pat
// grants onto spec.ProxyConfig.ResidentMints and adds their values to resident,
// for deliverResident. false means the run has been failed.
//
//   - A resident git_pat with the PAT broker on refuses the run; it is never
//     dropped silently (the broker-off flag was bound at admission).
//   - A grant is authored only when its id is in the post-drop map dispatch
//     wrote into spec's env (WARDYN_SSH_GRANTS, WARDYN_GIT_PAT_GRANTS), so a
//     forge brokered by the GitHub App keeps its single lane.
//   - Each value is read from the namespace localGrantOrigin proved, with no
//     owner fallback, audited and masked (readResidentValue); a value that
//     cannot be read skips its grant, as today's skip rules do, and the proxy
//     then relays the mint, which the control plane refuses for a grant not
//     recorded own.
//   - ExpiresAt is the not_after a delivery now would carry, counted on the same clock deliverResident counts it on
//     (boundNow). A stored PAT or key has no expiry of its own, so nothing earlier applies, and the delivery's own
//     not_after, a moment later, is never earlier than it.
func (s *Server) authorResidentMints(ctx context.Context, run types.AgentRun, rows []types.CredentialGrant,
	patBroker bool, spec *runner.SandboxSpec, resident *[]residentValue) bool {
	var mints []proxy.ResidentMint
	var at time.Time // the database's now (boundNow), read at the first mint only: most dispatches author none
	sorted := slices.SortedFunc(slices.Values(rows), func(a, b types.CredentialGrant) int { return strings.Compare(a.ID.String(), b.ID.String()) })
	for _, row := range sorted {
		kind := row.Spec.Kind
		if row.Delivery != types.GrantDeliveryResident || (kind != types.GrantSSHKey && kind != types.GrantGitPAT) {
			continue
		}
		if kind == types.GrantGitPAT && patBroker {
			s.refuseResidentDispatch(ctx, run, row.ID, residentPATBrokered)
			return false
		}
		env := "WARDYN_SSH_GRANTS"
		if kind == types.GrantGitPAT {
			env = "WARDYN_GIT_PAT_GRANTS"
		}
		if !grantMapNames(cmp.Or(spec.Env[env], spec.SecretEnv[env]), row.ID) {
			continue
		}
		host, secretName, knownHostsRef, _, err := storedSecretGrantPairing(row.Spec)
		if err != nil {
			s.skipResidentMint(ctx, run, row, "the grant's scope names no stored secret")
			continue
		}
		if at.IsZero() {
			at = s.boundNow(ctx)
		}
		mint := proxy.ResidentMint{GrantID: row.ID, Kind: kind, Token: placement.ResidentPlaceholder(row.ID), ExpiresAt: residentNotAfter(run, at)}
		if kind == types.GrantSSHKey {
			_, _, user, _, _ := sshKeyScopeFields(row.Spec.Scope)
			mint.Username, mint.Host = user, host
			if mint.Username == "" {
				mint.Username = "git" // as the broker answers: github.com and ssh.dev.azure.com both take "git"
			}
			if knownHostsRef != "" {
				kh, ok := s.readResidentKnownHosts(ctx, run, row, knownHostsRef)
				if !ok {
					s.skipResidentMint(ctx, run, row, "its known_hosts secret could not be read")
					continue
				}
				mint.KnownHosts = kh
			}
		} else {
			sc, _ := types.DecodeGitPATScope(row.Spec.Scope)
			mint.Username = broker.GitPATUsername(host, sc.Username)
		}
		v, err := s.readResidentValue(ctx, run, row, secretName)
		if err != nil {
			s.skipResidentMint(ctx, run, row, "its stored secret could not be read")
			continue
		}
		mints = append(mints, mint)
		*resident = append(*resident, v)
	}
	spec.ProxyConfig.ResidentMints = mints
	return true
}

// grantMapNames reports whether a {host: grant_id} sandbox map names id.
func grantMapNames(raw string, id uuid.UUID) bool {
	var m map[string]uuid.UUID
	if raw == "" || json.Unmarshal([]byte(raw), &m) != nil {
		return false
	}
	for _, v := range m {
		if v == id {
			return true
		}
	}
	return false
}

// readResidentKnownHosts reads a resident ssh_key's paired known_hosts from the
// namespace its key is read from, recorded as secret.read with purpose
// runner-resident. It is public host-key material, so it goes inline on the
// mint and is not masked; a read that fails skips the grant, as the broker's
// mint fails without it. A name the value sinks refuse (nameSinkReservedSecret)
// is refused before the read, as readResidentValue refuses one.
func (s *Server) readResidentKnownHosts(ctx context.Context, run types.AgentRun, row types.CredentialGrant, name string) (string, bool) {
	if s.cfg.Secrets == nil || run.RunnerID == nil || nameSinkReservedSecret(name) || (row.Spec.OwnerOnlyFor(name) && !run.OperatorOwned) {
		return "", false
	}
	data := map[string]any{"purpose": string(secretstore.PurposeRunnerResident), "grant_id": row.ID, "runner_id": *run.RunnerID,
		"delivery": placement.ClassSSHKey, "owner": "", "known_hosts": true}
	rctx, srow := secretstore.SiteAudited(ctx)
	val, err := s.cfg.Secrets.For("").Get(rctx, name)
	if err == nil && len(val) == 0 {
		err = secretstore.ErrNotFound
	}
	data = withStoreRow(data, srow)
	if err != nil {
		_, data["reason"], _ = storeReadRefusal(name, err)
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "secret.read", name, "failure", mustJSON(data)))
		return "", false
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "secret.read", name, "success", mustJSON(data)))
	return string(val), true
}

// refuseResidentDispatch fails the run before any lease or create, with a
// run.dispatch failure row {reason, grant_id, runner_id}, the shape a refused
// delivery takes (deliverResident).
func (s *Server) refuseResidentDispatch(ctx context.Context, run types.AgentRun, grantID uuid.UUID, detail string) {
	s.refuseLocalDispatch(ctx, run, grantID, "This run was not launched on your own runner: "+detail)
}

// refuseLocalDispatch is refuseResidentDispatch with the whole failure hint: a via_org run's runner may be an
// organisation's, which is not the person's own.
func (s *Server) refuseLocalDispatch(ctx context.Context, run types.AgentRun, grantID uuid.UUID, hint string) {
	data := map[string]any{"reason": placement.ReasonPlacementCredential, "grant_id": grantID}
	if run.RunnerID != nil {
		data["runner_id"] = *run.RunnerID
	}
	bg := context.WithoutCancel(ctx)
	s.failAndRevoke(bg, run.ID, types.RunStarting, hint)
	s.recordAudit(bg, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.dispatch", run.ID.String(), "failure", mustJSON(data)))
}

// skipResidentMint records a resident ssh_key or git_pat grant that dispatch
// authors no mint for: the clone then meets a refusal at the proxy, and this
// row names the grant and why. The run is not failed.
func (s *Server) skipResidentMint(ctx context.Context, run types.AgentRun, row types.CredentialGrant, reason string) {
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.resident_mint.skip", row.ID.String(), "failure",
		mustJSON(map[string]any{"grant_id": row.ID, "kind": row.Spec.Kind, "reason": reason})))
}

// residentRunnerTooOld is the refusal of a resident run whose runner does not
// advertise Caps.Resident.
const residentRunnerTooOld = "the runner does not hold runner_resident credentials; upgrade wardyn-runnerd to 0.9.3 or later"

// beginValueResolution opens the run's masking manifest, then refuses a
// resident run whose runner cannot hold its values: both before dispatch
// resolves any value. false means the run has been failed.
func (s *Server) beginValueResolution(ctx context.Context, run types.AgentRun) bool {
	return s.beginMaskManifest(ctx, run) && s.residentRunnerReady(ctx, run)
}

// residentRunnerReady refuses a local run with a runner_resident grant whose
// runner does not advertise Caps.Resident, before dispatch reads any resident
// value or authors any mint; false means the run has been failed.
func (s *Server) residentRunnerReady(ctx context.Context, run types.AgentRun) bool {
	if run.Placement != types.PlacementLocal || run.RunnerID == nil {
		return true
	}
	rows, err := s.cfg.Store.ListGrantsByRun(ctx, run.ID)
	if err != nil {
		s.refuseResidentDispatch(ctx, run, uuid.Nil, "its grants could not be read to check its runner holds runner_resident credentials")
		return false
	}
	i := slices.IndexFunc(rows, func(g types.CredentialGrant) bool { return g.Delivery == types.GrantDeliveryResident })
	if i < 0 {
		return true
	}
	if c, ok := s.runnerEndpoint(*run.RunnerID).sub.Caps(); ok && c.Resident {
		return true
	}
	s.refuseResidentDispatch(ctx, run, rows[i].ID, residentRunnerTooOld)
	return false
}

// viaOrgADORunnerReady refuses a local run with a via_org Azure DevOps grant whose runner does not advertise
// Caps.ViaOrgADO, or whose organisation's proxy image names a release before viaOrgADORelease. It runs once the
// lane has recorded its grants (authorADOEntraLane), which is after residentRunnerReady's read of the grants;
// false means the run has been failed.
func (s *Server) viaOrgADORunnerReady(ctx context.Context, run types.AgentRun) bool {
	if run.Placement != types.PlacementLocal || run.RunnerID == nil {
		return true
	}
	rows, err := s.cfg.Store.ListGrantsByRun(ctx, run.ID)
	if err != nil {
		s.refuseLocalDispatch(ctx, run, uuid.Nil, "This run was not launched: its grants could not be read to check its runner reaches Azure DevOps via the organisation")
		return false
	}
	i := slices.IndexFunc(rows, viaOrgADOLaneGrant)
	if i < 0 {
		return true
	}
	// The runner row is read only for a runner that already advertises the capability.
	if c, ok := s.runnerEndpoint(*run.RunnerID).sub.Caps(); ok && c.ViaOrgADO && !s.proxyImageBeforeViaOrgADO(s.runnerRowOf(ctx, *run.RunnerID)) {
		return true
	}
	s.refuseLocalDispatch(ctx, run, rows[i].ID, viaOrgADORunnerTooOld)
	return false
}

// viaOrgADORunnerTooOld is the refusal of a run with a via_org Azure DevOps grant whose runner does not advertise
// Caps.ViaOrgADO, or whose organisation's proxy image is older than the release that forwards /wardyn/git/.
const viaOrgADORunnerTooOld = "This run was not launched: its runner cannot reach Azure DevOps via the organisation; update wardyn-runnerd and the proxy image to 0.10.1 or later"

// viaOrgADORelease is the first release whose runner proxy forwards /wardyn/git/ to the organisation: its first
// release candidate, as the sibling floors name theirs (readbackRelease), so a 0.10.1-rc.N image passes.
const viaOrgADORelease = "0.10.1-rc.1"

// viaOrgADOLaneGrant reports whether g is an Azure DevOps lane grant recorded via_org.
func viaOrgADOLaneGrant(g types.CredentialGrant) bool {
	if g.Delivery != types.GrantDeliveryViaOrg || g.Spec.Kind != types.GrantAPIKey {
		return false
	}
	rule, err := injectionRuleFromScope(g.Spec.Scope)
	return err == nil && isADOLaneRule(rule)
}

// runnerRowOf is the runner's row, or nil when the store cannot read it or it is unreadable.
func (s *Server) runnerRowOf(ctx context.Context, id uuid.UUID) *types.Runner {
	rs, ok := s.cfg.Store.(runnerGetter)
	if !ok {
		return nil
	}
	row, err := rs.GetRunner(ctx, id)
	if err != nil {
		return nil
	}
	return &row
}

// proxyImageBeforeViaOrgADO reports whether the proxy image rn runs names a release older than viaOrgADORelease: the
// image the organisation names for rn's architecture, else the global one (runnerProxyImage). With no row (nil) the
// fallback is the global image, s.cfg.ProxyImage. An image that names no release (a digest, a development tag) is not
// evidence, so it passes.
func (s *Server) proxyImageBeforeViaOrgADO(rn *types.Runner) bool {
	image := s.cfg.ProxyImage
	if rn != nil {
		image = s.runnerProxyImage(*rn)
	}
	tag := proxyImageRelease(image)
	return tag != "" && releaseBefore(tag, viaOrgADORelease)
}
