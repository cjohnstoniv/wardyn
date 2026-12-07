// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/assistant"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// assistantRunTask is the label of an assistant run, and what marks it for the sandbox's WARDYN_ASSISTANT.
const assistantRunTask = "Assistant session"

// assistantRunLifetimeSec is how long an assistant run lives: the session's lifetime. The relay ends it
// sooner after fifteen idle minutes.
const assistantRunLifetimeSec = 7200

// assistantScanBytes is the scanner's span for an assistant run: the default span, spelled out, and above
// every cap on what a first message and a tool answer carry.
const assistantScanBytes = 1 << 20

// assistantRunPolicy is the policy Wardyn writes for an assistant run, taken from no template and no draft:
// no mounts, no workspace, no repositories, no grants, no SSH, and an empty allow-list (dispatch adds the
// provider's endpoint). Prompt inspection is forced to block with no gateway deferral, and every field is set.
func assistantRunPolicy(cc types.ConfinementClass) types.RunPolicySpec {
	return types.RunPolicySpec{
		MinConfinementClass: cc,
		AllowedDomains:      []string{},
		AutoStopAfterSec:    assistantRunLifetimeSec,
		LLMInspection: &types.LLMInspectionSpec{
			Mode:                  "block",
			DetectSecrets:         true,
			DetectSecretPatterns:  true,
			DetectEntropy:         false, // lockfile integrity hashes in build files would block every repository draft
			DetectPII:             false, // a visibility signal, never a control; letters cover names
			OnScannerError:        "block",
			RequireInspectableLLM: true,
			InterceptTLS:          true, // only TLS interception inspects an opaque CONNECT
			BlockMinSeverity:      "low",
			MaxScanBytes:          assistantScanBytes,
		},
	}
}

// runIsAssistant reports whether a live or ended session row holds the run. Only a store that keeps no
// sessions, or a read that finds no row, means it is not one; a read that fails is returned, so the seal refuses.
func (s *Server) runIsAssistant(ctx context.Context, run uuid.UUID) (bool, error) {
	ss, ok := s.cfg.Store.(store.AssistantSessionStore)
	if !ok {
		return false, nil
	}
	ids, err := ss.AssistantRunIDs(ctx, []uuid.UUID{run})
	if err != nil {
		return false, err
	}
	return len(ids) == 1, nil
}

// assistantLaunch is an assistant run created but not yet dispatched, with what dispatch needs: policy is the
// one assistantBoundPolicy made.
type assistantLaunch struct {
	run    types.AgentRun
	token  string
	cc     types.ConfinementClass
	dc     dispatchCeiling
	model  string
	policy types.RunPolicySpec
}

// assistantBoundPolicy is the policy an assistant run dispatches under: the one Wardyn writes, met with the
// organisation's rules for the agent it runs (stepRunAgent) and held inside the boundary by recordBoundPolicy,
// the calculation a workspace record session's claude-code run takes. It only narrows, and a rule it cannot meet
// refuses the start as it refuses a run. The assistant keeps its own prompt inspection whatever a rule says; its
// model is pinned at dispatch (assistantModelPin).
func (s *Server) assistantBoundPolicy(ctx context.Context, ceiling governanceCeiling, cc types.ConfinementClass, caps runner.Capabilities) (types.RunPolicySpec, error) {
	own := assistantRunPolicy(cc)
	policy, err := s.recordBoundPolicy(ctx, ceiling, own, cc, caps)
	if err != nil {
		return policy, err
	}
	policy.LLMInspection = own.LLMInspection
	return policy, nil
}

// assistantNewRun creates the run of a session, pending. It is launchSourceScanRun's shape: the host-capacity
// door, the person's ceiling, placement, the strongest confinement class at or above their floor, and the
// limits axis, where max_concurrent_runs binds. Nothing is dispatched: the caller writes the session row with
// the run id first.
func (s *Server) assistantNewRun(ctx context.Context, actor string, binding types.AssistantBinding) (assistantLaunch, error) {
	if herr := s.admitHostCapacity(ctx, actor, "assistant", true); herr != nil {
		return assistantLaunch{}, herr
	}
	ctx = context.WithoutCancel(ctx)
	dc, ceiling, err := s.resolveDispatchCeiling(ctx)
	if err != nil {
		return assistantLaunch{}, err
	}
	if ref := s.placementDeniedRefusal(ctx, types.PlacementRemote, ceiling); ref != nil {
		return assistantLaunch{}, &placementDeniedError{ref}
	}
	if s.cfg.Runner == nil {
		return assistantLaunch{}, errors.New("api: no runner is configured")
	}
	caps, err := s.cfg.Runner.Capabilities(ctx)
	if err != nil {
		return assistantLaunch{}, fmt.Errorf("runner capabilities unavailable: %w", err)
	}
	cc := strongestAdvertisedAtOrAbove(caps.ConfinementClasses, ceilingFloorClass(ceiling))
	policy, err := s.assistantBoundPolicy(ctx, ceiling, cc, caps)
	if err != nil {
		return assistantLaunch{}, err
	}
	// The revoke is owed before the identity exists, so no identity is minted without a record that outlives
	// this server: a start whose record cannot be written is refused before the mint. The record is due only
	// after assistantMintGrace. The start's deadline (assistantMintAndInsertWithin, half the grace) is armed
	// before the record is written, and the mint is refused at or past it, so a start that stalled, a replica
	// suspended included, never mints after the run watcher may have taken its record. The record is deleted once
	// the run row is stored, the run then owning its identity.
	gov := stepRunGoverned(ceiling, false, true)
	gov.mintBy = s.cfg.Now().Add(assistantMintAndInsertWithin)
	lctx, cancel := context.WithTimeout(ctx, assistantMintAndInsertWithin)
	defer cancel()
	runID := uuid.New()
	pr, owes := s.cfg.Store.(store.PendingIdentityRevokes)
	if owes {
		if err := boundedStep(lctx, assistantRevokeWithin, func(c context.Context) error {
			return pr.AddPendingIdentityRevoke(c, runID, assistantMintGrace)
		}); err != nil {
			return assistantLaunch{}, fmt.Errorf("record the assistant run's owed identity revoke: %w", err)
		}
	}
	run, token, err := s.newStepRun(lctx, runID, actor, assistantRunTask, cc, gov, func(run *types.AgentRun) {
		run.ModelProviderID = binding.ProviderID
		run.AutoStopAfterSec = assistantRunLifetimeSec
	})
	if err != nil {
		// A refusal before the mint, or a mint that failed part way: the record stays, and the run watcher
		// revokes whatever it names once its grace ends.
		return assistantLaunch{}, err
	}
	created, err := s.createRun(lctx, run)
	if err != nil {
		// The insert's error can come from a commit that landed with its reply lost, so the identity newStepRun
		// minted is settled by whether the row was stored; ctx is already detached from the request.
		s.settleRefusedRunIdentity(ctx, run, err)
		return assistantLaunch{}, fmt.Errorf("create assistant run: %w", s.stepRunInsertRefusal(ctx, ceiling, err))
	}
	if owes {
		if err := boundedStep(ctx, assistantRevokeWithin, func(c context.Context) error {
			return pr.DeletePendingIdentityRevoke(c, runID)
		}); err != nil {
			slog.WarnContext(ctx, "wardynd: deleting a stored assistant run's owed identity revoke failed; the run watcher deletes it",
				slog.String("run_id", runID.String()), slog.Any("err", err))
		}
	}
	return assistantLaunch{run: created, token: token, cc: cc, dc: dc, model: binding.Model, policy: policy}, nil
}

const (
	// assistantRevokeWithin bounds each step of the record and the release of a launch's identity.
	assistantRevokeWithin = 10 * time.Second
	// assistantMintAndInsertWithin is a launch's deadline, armed before its owed revoke is written: it bounds the
	// record, the mint and the run insert together, and no mint starts at or past it.
	assistantMintAndInsertWithin = time.Minute
	// assistantMintGrace is how long the owed revoke of a launch waits before the run watcher takes it: twice
	// assistantMintAndInsertWithin, so a row past it names a launch that can no longer mint, the other half
	// covering the gap between the server's clock and the database's.
	assistantMintGrace = 2 * assistantMintAndInsertWithin
)

// boundedStep runs f with a bound of its own under ctx.
func boundedStep(ctx context.Context, within time.Duration, f func(context.Context) error) error {
	bctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	return f(bctx)
}

// settleRefusedRunIdentity settles the identity minted for run once its insert answered ierr. A run insert returns
// its commit's own error, and a commit whose reply was lost can still have landed, so the row is read back first, on
// a bound of its own. With no row at the read, the identity is released (releaseUnheldIdentity; a commit still in
// flight that lands afterwards leaves the run to finalizeUndispatchedRuns, as before), as it is when the read fails
// on a store that keeps no owed revoke. A stored row owns it: that run, which no session will hold, is failed with
// its revoke cascade (failAndRevoke), and its owed revoke is deleted. A read that fails decides nothing here: the
// owed revoke is made due, and the run watcher revokes the identity only when no run row exists
// (sweepPendingIdentityRevokes); a stored run is then ended by finalizeUndispatchedRuns.
func (s *Server) settleRefusedRunIdentity(ctx context.Context, run types.AgentRun, ierr error) {
	err := boundedStep(ctx, assistantRevokeWithin, func(c context.Context) error {
		_, gerr := s.cfg.Store.GetRun(c, run.ID)
		return gerr
	})
	pr, owed := s.cfg.Store.(store.PendingIdentityRevokes)
	switch {
	case errors.Is(err, store.ErrNotFound), err != nil && !owed:
		s.releaseUnheldIdentity(ctx, run)
	case err != nil:
		slog.WarnContext(ctx, "wardynd: reading back a refused assistant run failed; the run watcher settles its identity",
			slog.String("run_id", run.ID.String()), slog.Any("err", err), slog.Any("insert_err", ierr))
		if derr := boundedStep(ctx, assistantRevokeWithin, func(c context.Context) error {
			return pr.DuePendingIdentityRevoke(c, run.ID, run.SPIFFEID)
		}); derr != nil {
			slog.WarnContext(ctx, "wardynd: making a refused run's owed identity revoke due failed; the run watcher takes it once its grace ends",
				slog.String("run_id", run.ID.String()), slog.Any("err", derr))
		}
	default:
		slog.WarnContext(ctx, "wardynd: an assistant run's insert answered an error but its row was stored; the run is failed",
			slog.String("run_id", run.ID.String()), slog.Any("insert_err", ierr))
		s.failAndRevoke(ctx, run.ID, types.RunPending, "the assistant session could not start")
		if !owed {
			return
		}
		if derr := boundedStep(ctx, assistantRevokeWithin, func(c context.Context) error {
			return pr.DeletePendingIdentityRevoke(c, run.ID)
		}); derr != nil {
			slog.WarnContext(ctx, "wardynd: deleting a stored assistant run's owed identity revoke failed; the run watcher deletes it",
				slog.String("run_id", run.ID.String()), slog.Any("err", derr))
		}
	}
}

// releaseUnheldIdentity revokes the identity minted for run, whose row was refused. Its owed revoke, written
// before the mint (store.PendingIdentityRevokes), is made due at once and deleted once the revoke succeeds, so a
// revoke that fails, or a server that stops before it, is retried by the run watcher (sweepPendingIdentityRevokes).
// A row that could not be made due is still taken once its grace ends. Each step has its own bound.
func (s *Server) releaseUnheldIdentity(ctx context.Context, run types.AgentRun) {
	logged := func(what string, err error) {
		slog.WarnContext(ctx, "wardynd: "+what, slog.String("run_id", run.ID.String()), slog.Any("err", err))
	}
	pr, owed := s.cfg.Store.(store.PendingIdentityRevokes)
	if owed {
		if err := boundedStep(ctx, assistantRevokeWithin, func(c context.Context) error {
			return pr.DuePendingIdentityRevoke(c, run.ID, run.SPIFFEID)
		}); err != nil {
			logged("making a refused run's owed identity revoke due failed; the run watcher takes it once its grace ends", err)
		}
	}
	if err := boundedStep(ctx, assistantRevokeWithin, func(c context.Context) error { return s.cfg.Identity.RevokeRun(c, run.ID) }); err != nil {
		logged("revoking a refused run's identity failed; the run watcher retries it", err)
		return
	}
	if owed {
		if err := boundedStep(ctx, assistantRevokeWithin, func(c context.Context) error {
			return pr.DeletePendingIdentityRevoke(c, run.ID)
		}); err != nil {
			logged("deleting a refused run's owed identity revoke failed; the run watcher revokes it again", err)
		}
	}
}

const (
	// pendingRevokeBatch is how many owed identity revokes one watcher tick claims.
	pendingRevokeBatch = 5
	// pendingRevokeEach bounds one claimed row: its revoke and its delete.
	pendingRevokeEach = 2 * time.Second
	// pendingRevokePassWithin bounds the whole pass, the claim included, so the watcher's later passes are late
	// by at most this.
	pendingRevokePassWithin = 5 * time.Second
)

// sweepPendingIdentityRevokes settles the owed identity revokes that are due, on every watcher tick of every
// replica. The claim holds each row off for longer after each try, so a provider that keeps failing is asked less
// often, and a replica skips the rows another one is taking. The claimed rows are settled side by side, each
// within pendingRevokeEach, so every row claimed gets its whole try inside the pass's bound; rows not claimed stay
// due for the next tick. A row whose run row exists is deleted without a revoke: the run owns its identity, and
// its end revokes it. Any other row is deleted once its revoke succeeds, an entry already gone counting as one.
func (s *Server) sweepPendingIdentityRevokes(ctx context.Context) error {
	pr, ok := s.cfg.Store.(store.PendingIdentityRevokes)
	if !ok || s.cfg.Identity == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, pendingRevokePassWithin)
	defer cancel()
	due, err := pr.ClaimPendingIdentityRevokes(ctx, pendingRevokeBatch)
	if err != nil {
		return err
	}
	errs := make([]error, len(due))
	var wg sync.WaitGroup
	for i, p := range due {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = boundedStep(ctx, pendingRevokeEach, func(c context.Context) error {
				if !p.RunStored {
					if err := s.cfg.Identity.RevokeRun(c, p.RunID); err != nil {
						return fmt.Errorf("revoke run %s identity (try %d): %w", p.RunID, p.Attempts, err)
					}
				}
				return pr.DeletePendingIdentityRevoke(c, p.RunID)
			})
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// assistantModelPin holds the run's proxy to the session's one model: the allowed-models list dispatch hands it
// (recordAllowedModels keeps it on the run) is that model alone. The binding check already requires the model to
// be on any list the person's unit sets, so this only ever narrows, and a call for the admin's harness model, or
// any other, is refused. The relay names the same model on the first turn.
func assistantModelPin(dc dispatchCeiling, model string) dispatchCeiling {
	dc.modelLimit.models = []string{model}
	return dc
}

// assistantDispatchArgs is what assistantDispatch hands dispatch: the ceiling with the model pinned, and the
// launch's bound policy.
func (s *Server) assistantDispatchArgs(l assistantLaunch) (dispatchCeiling, dispatchParams) {
	return assistantModelPin(l.dc, l.model), dispatchParams{
		RunToken: l.token,
		Image:    agentImage("claude-code", s.cfg.AgentImages),
		Policy:   l.policy,
	}
}

// assistantDispatch dispatches a created run under its bound policy, held to the session's model. A
// deferring provider is refused again where the gateway route is sealed (takeProviderGatewayRoute).
func (s *Server) assistantDispatch(ctx context.Context, l assistantLaunch) types.AgentRun {
	ctx = context.WithoutCancel(ctx)
	dc, p := s.assistantDispatchArgs(l)
	return s.dispatchAndSettle(ctx, l.run, dc, p)
}

// assistantRunLimited reports whether err is max_concurrent_runs refusing the run.
func assistantRunLimited(err error) bool { return errors.Is(err, errRecordCeilingLimit) }

// assistantStopAttempts bounds stopAssistantRun's kills that lose the state race to a dispatch step.
const assistantStopAttempts = 3

// stopAssistantRun stops the run of a session, as DELETE /runs/{id} does, unless it already ended or no longer
// exists. A kill that loses the state race to a dispatch step reads the run again, at most three times.
func (s *Server) stopAssistantRun(ctx context.Context, runID uuid.UUID) error {
	for range assistantStopAttempts {
		run, err := s.cfg.Store.GetRun(ctx, runID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read assistant run: %w", err)
		}
		if run.State.IsTerminal() {
			return nil
		}
		applied, _, err := s.killRunCascade(ctx, run, types.ActorSystem, "wardynd", map[string]any{"reason": "the assistant session ended"})
		if err != nil {
			return fmt.Errorf("stop assistant run: %w", err)
		}
		if applied {
			return nil
		}
	}
	return fmt.Errorf("stop assistant run %s: the run kept changing state", runID)
}

// stopUnusedAssistantRun stops sess's run unless a newer live session uses it. A read of the run's live session
// that fails stops the run, unless failClosed is set: then it returns the error and stops nothing, for a caller
// whose session may have been replaced and whose run may be the replacement's.
func (s *Server) stopUnusedAssistantRun(ctx context.Context, ss store.AssistantSessionStore, sess types.AssistantSession, failClosed bool) error {
	if sess.RunID == nil {
		return nil
	}
	live, err := ss.LiveAssistantSessionForRun(ctx, *sess.RunID)
	switch {
	case err == nil && live.ID != sess.ID:
		return nil
	case err != nil && !errors.Is(err, store.ErrNotFound) && failClosed:
		return fmt.Errorf("read the assistant run's live session: %w", err)
	}
	return s.stopAssistantRun(ctx, *sess.RunID)
}

// assistantTokens sums the run's counted model tokens: input and output.
func (s *Server) assistantTokens(ctx context.Context, run *uuid.UUID) (in, out int64) {
	mu, ok := s.cfg.Store.(store.ModelUsageStore)
	if !ok || run == nil {
		return 0, 0
	}
	sum, err := mu.RunModelUsage(ctx, *run)
	if err != nil {
		return 0, 0
	}
	for _, g := range sum.Groups {
		in += g.Input
		out += g.Output
	}
	return in, out
}

// assistantAuditActor is who an assistant row is written as: the session's person, so audit sealing and erasure
// reach them; an erased session's rows name no one.
func assistantAuditActor(sess types.AssistantSession, reason string) (types.ActorType, string) {
	if reason == types.AssistantEndErased || assistantNoPerson(assistantSnapshotOfSession(sess)) {
		return types.ActorSystem, "wardynd"
	}
	return types.ActorHuman, sess.Principal
}

// assistantEndAudit writes assistant.session.end: why it ended, how many turns, and the run's counted tokens.
func (s *Server) assistantEndAudit(ctx context.Context, ss store.AssistantSessionStore, sess types.AssistantSession, reason string) {
	turns, _ := ss.AssistantTurnCount(ctx, sess.ID)
	tin, tout := s.assistantTokens(ctx, sess.RunID)
	at, actor := assistantAuditActor(sess, reason)
	s.recordAudit(ctx, s.auditEvent(sess.RunID, at, actor, assistantSessionEndAction, sess.ID.String(), "success",
		mustJSON(map[string]any{"end_reason": reason, "turns": turns, "input_tokens": tin, "output_tokens": tout})))
}

// endAssistantSession ends sess once, writes assistant.session.end, and stops its run when stopRun is set and
// no newer live session uses it. The run is the one the ended row held, which a confirmation may have attached
// after sess was read. It reports whether this call ended it, and the error of an end or a stop that failed.
func (s *Server) endAssistantSession(ctx context.Context, ss store.AssistantSessionStore, sess types.AssistantSession, reason string, stopRun bool) (bool, error) {
	ctx = context.WithoutCancel(ctx)
	ended, run, err := ss.EndAssistantSession(ctx, sess.ID, reason)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: could not end an assistant session", slog.String("session", sess.ID.String()), slog.Any("err", err))
		return false, err
	}
	if !ended {
		return false, nil
	}
	sess.RunID = run
	s.assistantChanged(sess.ID, sess.RunID)
	s.assistantEndAudit(ctx, ss, sess, reason)
	if !stopRun {
		return true, nil
	}
	if err := s.stopUnusedAssistantRun(ctx, ss, sess, false); err != nil {
		slog.WarnContext(ctx, "wardynd: could not stop an assistant run", slog.String("session", sess.ID.String()), slog.Any("err", err))
		return true, err
	}
	return true, nil
}

// assistantRunsOf is the distinct run ids of the sessions, for a caller that stops them.
func assistantRunsOf(runs []uuid.UUID) []uuid.UUID {
	out := slices.Clone(runs)
	slices.SortFunc(out, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
	return slices.Compact(out)
}

// assistantRecordsEvent is the payload of the state event that carries the records a session began with, stored so
// the first turn sends exactly what the preview showed and nothing is rebuilt later.
func assistantRecordsEvent(prep *assistantPrep, turn string, session uuid.UUID) map[string]any {
	m := map[string]any{"state": "records", "digest": prep.digest, "records": prep.payload.Sections}
	if turn != "" {
		m["turn"], m["session_id"] = turn, session
	}
	return m
}

// assistantSuggestionTools bounds how many tool names one suggestion row carries.
const assistantSuggestionTools = 100

// assistantTurnDigests are a completed turn's digests and tool names, read in bounded pieces and never from
// seq 0 as a whole: the prompt is the turn's records and person text (assistantTurnPrompt), turn being the seq the
// turn_end names; the output is the text and proposal since the turn_end before it, hashed a page at a time; the
// tools are the server's own tool_record names since then, never the relay's tool_call events.
func (s *Server) assistantTurnDigests(ctx context.Context, ss store.AssistantSessionStore, id uuid.UUID, turnEnd, turn int64) (promptDigest, outputDigest string, tools []string, err error) {
	records, text, err := s.assistantTurnPrompt(ctx, ss, id, turnEnd, turn)
	if err != nil {
		return "", "", nil, err
	}
	after, err := assistantLastSeq(ctx, ss, id, types.AssistantEventTurnEnd, turnEnd)
	if err != nil {
		return "", "", nil, err
	}
	out := assistant.NewOutputHash()
	var proposal []byte
	tools = []string{}
	for {
		evs, err := ss.FindAssistantEvents(ctx, id, store.AssistantEventFilter{After: after, Before: turnEnd,
			Kinds: []string{types.AssistantEventText, types.AssistantEventProposal, types.AssistantEventToolRecord}, Limit: assistantEventsPage})
		if err != nil {
			return "", "", nil, err
		}
		for _, e := range evs {
			var p struct {
				Text string `json:"text"`
				Name string `json:"name"`
			}
			_ = json.Unmarshal(e.Payload, &p)
			switch e.Kind {
			case types.AssistantEventText:
				out.Text(p.Text)
			case types.AssistantEventProposal:
				proposal = e.Payload
			case types.AssistantEventToolRecord:
				if len(tools) < assistantSuggestionTools {
					tools = append(tools, p.Name)
				}
			}
			after = e.Seq
		}
		if len(evs) < assistantEventsPage {
			break
		}
	}
	return assistant.PromptDigest(assistant.RecordBytes(records) + text), out.Sum(proposal), tools, nil
}

// assistantTurnPrompt is the records and person text a turn was asked with, as the relay was handed them
// (assistantTurnOf). turn is the person's message or reset the turn_end names: the message's own text with the
// records the session began with, or a reset's own records and no text, so a message waiting behind it is never
// the one hashed. A turn_end that names none, stored before ends named their turn, keeps its earlier reading: the
// records the session began with and the newest person message before turnEnd.
func (s *Server) assistantTurnPrompt(ctx context.Context, ss store.AssistantSessionStore, id uuid.UUID, turnEnd, turn int64) ([]types.AssistantSection, string, error) {
	records, err := s.assistantStoredRecords(ctx, ss, id)
	if err != nil {
		return nil, "", err
	}
	f := store.AssistantEventFilter{Before: turnEnd, Kinds: []string{types.AssistantEventUserMessage}, Limit: 1, Newest: true}
	if turn > 0 {
		f = store.AssistantEventFilter{After: turn - 1, Before: turn + 1, Limit: 1}
	}
	evs, err := ss.FindAssistantEvents(ctx, id, f)
	if err != nil || len(evs) != 1 {
		return records, "", err
	}
	var p struct {
		Turn    string                   `json:"turn"`
		Records []types.AssistantSection `json:"records"`
	}
	_ = json.Unmarshal(evs[0].Payload, &p)
	if evs[0].Kind == types.AssistantEventState {
		if p.Records != nil {
			records = p.Records
		}
		return records, "", nil
	}
	return records, p.Turn, nil
}

// assistantEndTurn is the turn a turn_end names in turn_seq, or 0 for one stored before ends named their turn.
func assistantEndTurn(turnEnd types.AssistantEvent) int64 {
	return store.AssistantTurnSeq(turnEnd.Payload)
}

// assistantSuggestionNS keys a turn's suggestion row: its id comes from the session and the turn_end's seq, and its
// time is the turn_end's, so a retry is a replay the audit table keeps once.
var assistantSuggestionNS = uuid.MustParse("3b0c8f4e-5d21-5a7e-9f63-1c2d4e6a8b90")

// errAssistantSuggestionNotDurable is a suggestion row that was neither written nor spooled, or had no recorder.
var errAssistantSuggestionNotDurable = errors.New("api: the assistant suggestion row was not recorded")

// assistantOwedTurns is the session's turn_end events with no suggestion event, oldest first: the turns whose
// assistant.suggestion.create row may still be owed. A suggestion names its turn_end's seq; one written before
// suggestions did settles the newest turn_end before it.
func assistantOwedTurns(ctx context.Context, ss store.AssistantSessionStore, id uuid.UUID) ([]types.AssistantEvent, error) {
	var owed []types.AssistantEvent
	settled := map[int64]bool{}
	var after, lastEnd int64
	for {
		evs, err := ss.FindAssistantEvents(ctx, id, store.AssistantEventFilter{After: after,
			Kinds: []string{types.AssistantEventTurnEnd, types.AssistantEventSuggestion}, Limit: store.AssistantEventsReadMax})
		if err != nil {
			return nil, err
		}
		for _, e := range evs {
			after = e.Seq
			if e.Kind == types.AssistantEventTurnEnd {
				owed, lastEnd = append(owed, e), e.Seq
				continue
			}
			var p struct {
				TurnEnd *int64 `json:"turn_end"`
			}
			_ = json.Unmarshal(e.Payload, &p)
			if p.TurnEnd != nil {
				settled[*p.TurnEnd] = true
			} else {
				settled[lastEnd] = true
			}
		}
		if len(evs) < store.AssistantEventsReadMax {
			break
		}
	}
	return slices.DeleteFunc(owed, func(e types.AssistantEvent) bool { return settled[e.Seq] }), nil
}

// assistantSettleSuggestions writes what each owed turn of sess still lacks, trying every one and returning the
// first failure. A turn_end is acknowledged, and an ended session swept, only once this returns nil.
func (s *Server) assistantSettleSuggestions(ctx context.Context, ss store.AssistantSessionStore, sess types.AssistantSession) error {
	ctx = context.WithoutCancel(ctx)
	owed, err := assistantOwedTurns(ctx, ss, sess.ID)
	if err != nil {
		return fmt.Errorf("read the owed assistant turns: %w", err)
	}
	var first error
	for _, turnEnd := range owed {
		if err := s.assistantSuggestion(ctx, ss, sess, turnEnd); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// assistantSuggestionEventID is the id of the suggestion row for the turn that ended at seq.
func assistantSuggestionEventID(sessID uuid.UUID, seq int64) uuid.UUID {
	return sha1ID(assistantSuggestionNS, []byte(fmt.Sprintf("%s/%d", sessID, seq)))
}

// assistantSuggestion is the audit row of a completed turn, then the suggestion event that marks it written. No
// row carries prompt or output text, only digests; the person is the row's actor. The row is keyed by the turn and
// recorded as a replay, so a retry after the event failed adds no second row; an ended session takes no event, and
// its row alone settles the turn.
func (s *Server) assistantSuggestion(ctx context.Context, ss store.AssistantSessionStore, sess types.AssistantSession, turnEnd types.AssistantEvent) error {
	promptDigest, outputDigest, tools, err := s.assistantTurnDigests(ctx, ss, sess.ID, turnEnd.Seq, assistantEndTurn(turnEnd))
	if err != nil {
		return fmt.Errorf("read assistant turn %d: %w", turnEnd.Seq, err)
	}
	at, actor := assistantAuditActor(sess, "")
	ev := s.auditEvent(sess.RunID, at, actor, assistantSuggestionAction, sess.ID.String(), "success",
		mustJSON(map[string]any{"purpose": sess.Purpose, "provider_id": sess.Binding.ProviderID, "model": sess.Binding.Model,
			"prompt_digest": promptDigest, "output_digest": outputDigest, "tools": tools, "target_kind": sess.TargetKind, "target_key": sess.TargetKey}))
	ev.ID = assistantSuggestionEventID(sess.ID, turnEnd.Seq)
	if !turnEnd.CreatedAt.IsZero() {
		ev.Time = turnEnd.CreatedAt
	}
	// recordAuditDurably answers true with no recorder at all; this receipt is owed, so no recorder stores none.
	if s.cfg.Audit == nil || !s.recordAuditDurably(store.WithAuditReplay(ctx), ev) {
		return errAssistantSuggestionNotDurable
	}
	body, _ := json.Marshal(map[string]any{"prompt_digest": promptDigest, "output_digest": outputDigest, "tools": tools, "turn_end": turnEnd.Seq})
	_, err = ss.AppendAssistantEvent(ctx, sess.ID, types.AssistantEventSuggestion, body)
	switch {
	case errors.Is(err, store.ErrAssistantSessionEnded), errors.Is(err, store.ErrNotFound):
		return nil
	case err != nil:
		return fmt.Errorf("append assistant suggestion: %w", err)
	}
	s.assistantChanged(sess.ID, sess.RunID)
	return nil
}
