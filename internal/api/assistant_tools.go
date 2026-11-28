// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/assistant"
	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// assistantToolArgsMax is the largest tool call body: the proxy caps the call at the same 256 KiB.
const assistantToolArgsMax = 256 << 10

// assistantToolResultMax is the largest tool result sent back, under the scanner span the run's inspection
// reads; a larger one is cut and says so.
const assistantToolResultMax = 64 << 10

// assistantToolLimiter is the tools' own bucket, per person: thirty at once, one a second after. The person
// routes /assistant/checks and /assistant/replay spend from it too.
// ponytail: process-wide, keyed by person, as assistantMessageLimiter.
var assistantToolLimiter = &principalLimiter{rate: 1, burst: 30, max: preflightLimiterMaxPeople}

// assistantToolRateRefused spends one of person's tool tokens and answers 429 when none is left.
func (s *Server) assistantToolRateRefused(w http.ResponseWriter, r *http.Request, person string) bool {
	if person == "" || assistantToolLimiter.allow(person, s.cfg.Now()) {
		return false
	}
	assistantToolRateLimited().write(w, r)
	return true
}

// assistantToolRateLimited is the 429 of an empty tool bucket.
func assistantToolRateLimited() *assistantRefusal {
	return &assistantRefusal{custom: func(w http.ResponseWriter, _ *http.Request) bool {
		w.Header().Set("Retry-After", "1")
		writeErrorReason(w, http.StatusTooManyRequests, reasonAssistantRateLimited, "Too many checks. Wait a moment.") // PROPOSED
		return true
	}}
}

// assistantToolEnv is one tool call: the session, the request on the person's capped tool context, the
// session's target as that person may read it now, and the call's arguments.
type assistantToolEnv struct {
	r    *http.Request
	ss   store.AssistantSessionStore
	sess types.AssistantSession
	snap assistantSnapshot
	sc   types.SiteConfig
	rt   assistantTarget
	args json.RawMessage
}

func (e *assistantToolEnv) ctx() context.Context { return e.r.Context() }

// assistantToolFunc runs one tool and returns its result, or the refusal the call answers.
type assistantToolFunc func(s *Server, e *assistantToolEnv) (any, *assistantRefusal)

// assistantToolRegistry is every tool by name. The tool list, the dispatcher and the no-write test all read it.
func assistantToolRegistry() map[string]assistantToolFunc {
	return map[string]assistantToolFunc{
		types.AssistantToolRead:           (*Server).assistantToolRead,
		types.AssistantToolValidate:       (*Server).assistantToolValidate,
		types.AssistantToolDiff:           (*Server).assistantToolDiff,
		types.AssistantToolNarrowingCheck: (*Server).assistantToolExplain,
		types.AssistantToolGrade:          (*Server).assistantToolGrade,
		types.AssistantToolImpact:         (*Server).assistantToolImpact,
		types.AssistantToolSimulate:       (*Server).assistantToolSimulate,
		types.AssistantToolExplain:        (*Server).assistantToolExplain,
		types.AssistantToolDraft:          (*Server).assistantToolDraft,
		types.AssistantToolBuildFiles:     (*Server).assistantToolBuildFiles,
	}
}

// assistantToolRefusedInReview reports a tool a review session is never offered: it proposes a draft, or it reads
// the build files of a repository draft, which a review never has.
func assistantToolRefusedInReview(purpose types.AssistantPurpose, name string) bool {
	return purpose == types.AssistantReview && (name == types.AssistantToolDraft || name == types.AssistantToolBuildFiles)
}

// assistantReviewRefusal is the 403 of a tool a review session called anyway.
func assistantReviewRefusal(name string) *assistantRefusal {
	if name == types.AssistantToolBuildFiles {
		return assistantRefusalFor(http.StatusForbidden, reasonAssistantToolRefused, "A review session has no build files.") // PROPOSED
	}
	return assistantRefusalFor(http.StatusForbidden, reasonAssistantToolRefused, "A review session cannot propose a draft.") // PROPOSED
}

// assistantToolList is the tools a purpose is offered, each with its schema. It is never empty.
func assistantToolList(purpose types.AssistantPurpose) []types.AssistantToolSpec {
	return slices.DeleteFunc(types.AssistantToolSpecs(), func(t types.AssistantToolSpec) bool {
		return assistantToolRefusedInReview(purpose, t.Name)
	})
}

// handleAssistantToolList is GET /internal/assistant/tools: the session the run's token speaks for, found by
// the token's run id as the turn poll finds it, and the tools its purpose is offered. A run with no session is 404.
func (s *Server) handleAssistantToolList(w http.ResponseWriter, r *http.Request) {
	_, sess, ok := s.assistantRunSession(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, assistantToolList(sess.Purpose))
}

// handleAssistantToolCall is POST /internal/assistant/tools/{name}. In order: the run's session by its token's
// run id (404 when none); the call names that live session (409 otherwise); a known tool (404), one the
// purpose is offered (403) and the tool bucket (429); the person's capped context (403 when sign-in would now
// refuse them, ending the session); the session still available (409, ending the session); the target read again
// as that person. The tool then runs under a dry run, its strings pass the session's letters, and the result is
// cut at 64 KiB. Every call that names the live session leaves one tool_record event, refused or not.
func (s *Server) handleAssistantToolCall(w http.ResponseWriter, r *http.Request) {
	ss, sess, ok := s.assistantRunSession(w, r)
	if !ok {
		return
	}
	body, ok := readCappedBody(w, r, assistantToolArgsMax, "tool call")
	if !ok {
		return
	}
	var call types.AssistantToolCall
	if err := decodeStrictJSON(body, &call); err != nil {
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidRequestBody, "The tool call is not valid.") // PROPOSED
		return
	}
	if !sess.Live() || call.SessionID != sess.ID {
		writeErrorReason(w, http.StatusConflict, reasonAssistantSessionNotFound, "That session is not the live one.") // PROPOSED
		return
	}
	name := chi.URLParam(r, "name")
	result, ref := s.assistantRunTool(r, ss, sess, name, call.Args)
	if types.AssistantToolNameValid(name) {
		s.assistantToolRecord(r.Context(), ss, sess, name, ref == nil)
	}
	if ref != nil {
		ref.write(w, r)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// assistantRunTool is the call's checks after the session match, then the tool. It returns the encoded result.
func (s *Server) assistantRunTool(r *http.Request, ss store.AssistantSessionStore, sess types.AssistantSession, name string, args json.RawMessage) (json.RawMessage, *assistantRefusal) {
	fn, known := assistantToolRegistry()[name]
	if !known {
		return nil, assistantRefusalFor(http.StatusNotFound, reasonAssistantToolUnknown, "There is no such tool.") // PROPOSED
	}
	if assistantToolRefusedInReview(sess.Purpose, name) {
		return nil, assistantReviewRefusal(name)
	}
	if !assistantToolLimiter.allow(sess.Principal, s.cfg.Now()) {
		return nil, assistantToolRateLimited()
	}
	snap := assistantSnapshotOfSession(sess)
	tctx, release, err := s.assistantToolCtx(r, snap)
	if err != nil {
		if errors.Is(err, errAssistantRoleDenied) {
			s.endAssistantSession(r.Context(), ss, sess, types.AssistantEndRoleDenied, true)
		}
		return nil, s.assistantToolCtxRefusal(err)
	}
	defer release()
	tctx = audit.WithDryRun(tctx)
	if ref := s.assistantStillAvailable(tctx, ss, sess); ref != nil {
		return nil, ref
	}
	tr := r.WithContext(tctx)
	rt, ref := s.assistantResolveTarget(tr, types.AssistantTarget{Kind: sess.TargetKind, ID: sess.TargetKey}, snap)
	if ref != nil {
		return nil, ref
	}
	if rt.Kind == types.AssistantTargetUnit && rt.unit == nil {
		if ref := s.assistantUnitTier(tctx); ref != nil {
			return nil, ref
		}
	}
	sc, err := s.cfg.Store.GetSiteConfig(tctx)
	if err != nil {
		return nil, assistantRefusalFor(http.StatusInternalServerError, "", "Could not read the settings.") // PROPOSED
	}
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	out, ref := fn(s, &assistantToolEnv{r: tr, ss: ss, sess: sess, snap: snap, sc: sc, rt: rt, args: args})
	if ref != nil {
		return nil, ref
	}
	return assistantToolResult(out, assistant.LettersFromMap(sess.PersonLetters))
}

// assistantToolResult is v encoded with every string passed through letters, cut to assistantToolResultMax.
func assistantToolResult(v any, letters *assistant.Letters) (json.RawMessage, *assistantRefusal) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, assistantRefusalFor(http.StatusInternalServerError, "", "Could not encode the result.") // PROPOSED
	}
	var tree any
	if err := json.Unmarshal(raw, &tree); err != nil {
		return nil, assistantRefusalFor(http.StatusInternalServerError, "", "Could not encode the result.") // PROPOSED
	}
	raw, err = json.Marshal(assistantLettered(tree, letters))
	if err != nil {
		return nil, assistantRefusalFor(http.StatusInternalServerError, "", "Could not encode the result.") // PROPOSED
	}
	return assistantCapped(raw), nil
}

// assistantLettered is a decoded JSON value with every string value replaced through letters. Keys are the
// schema's own names and are left alone.
func assistantLettered(v any, letters *assistant.Letters) any {
	switch x := v.(type) {
	case string:
		return letters.Apply(x)
	case []any:
		for i := range x {
			x[i] = assistantLettered(x[i], letters)
		}
		return x
	case map[string]any:
		for k := range x {
			x[k] = assistantLettered(x[k], letters)
		}
		return x
	}
	return v
}

// assistantCapped is raw when it fits in assistantToolResultMax, else the leading part of it as text, marked
// truncated. The cut text is never parsed again, so a cut inside a string or a number is harmless.
func assistantCapped(raw json.RawMessage) json.RawMessage {
	if len(raw) <= assistantToolResultMax {
		return raw
	}
	keep := raw[:assistantToolResultMax-256]
	for len(keep) > 0 && keep[len(keep)-1]&0xC0 == 0x80 {
		keep = keep[:len(keep)-1] // never cut inside a UTF-8 sequence
	}
	if len(keep) > 0 && keep[len(keep)-1] >= 0xC0 {
		keep = keep[:len(keep)-1]
	}
	out, _ := json.Marshal(map[string]any{"truncated": true, "partial": string(keep)})
	return out
}

// assistantUnitTier is the unit tier POST /governance/units sits behind (requireUnitScope), asked of a session
// on a new unit before any tool composes it: a security caller passes, a caller holding a unit admin grant
// passes (the parent is checked against their scope when the draft is built), and anyone else is refused.
func (s *Server) assistantUnitTier(ctx context.Context) *assistantRefusal {
	if s.isSecurityOperator(ctx) {
		return nil
	}
	grants, err := s.callerUnitGrants(ctx)
	if err != nil {
		return assistantRefusalFor(http.StatusInternalServerError, "", "Could not read your unit admin grants.") // PROPOSED
	}
	if len(grants) == 0 {
		return assistantRefusalFor(http.StatusForbidden, string(authz.ReasonUnitScopeDenied), "A new unit needs a unit admin or a security admin.") // PROPOSED
	}
	return nil
}

// assistantToolRecord appends the call's tool_record event: the one list the turn's suggestion row names.
func (s *Server) assistantToolRecord(ctx context.Context, ss store.AssistantSessionStore, sess types.AssistantSession, name string, ok bool) {
	payload, _ := json.Marshal(map[string]any{"name": name, "ok": ok, "dry_run": true, "at": s.cfg.Now().UTC().Format(time.RFC3339Nano)})
	if _, err := ss.AppendAssistantEvent(ctx, sess.ID, types.AssistantEventToolRecord, payload); err == nil {
		s.assistantChanged(sess.ID, sess.RunID)
	}
}

// assistantDraftArgsOf reads a check tool's arguments: the target kind must be the session's own.
func assistantDraftArgsOf(e *assistantToolEnv) (types.AssistantDraftArgs, *assistantRefusal) {
	var a types.AssistantDraftArgs
	if err := decodeStrictJSON(e.args, &a); err != nil || a.TargetKind != e.sess.TargetKind {
		return a, assistantRefusalFor(http.StatusBadRequest, reasonInvalidRequestBody, "The arguments do not fit this tool or this session's target.") // PROPOSED
	}
	return a, nil
}

// assistantConfirmedFiles are the build files the person confirmed for the session: the files section of the
// records the session sends, read back. A session with no repository has none.
func (s *Server) assistantConfirmedFiles(ctx context.Context, e *assistantToolEnv) ([]assistant.File, error) {
	if e.sess.WorkspaceID == nil {
		return nil, nil
	}
	records, err := s.assistantStoredRecords(ctx, e.ss, e.sess.ID)
	if err != nil {
		return nil, err
	}
	return assistant.FilesOf(records), nil
}

// assistantBuildFilesResult is build_files' answer: the confirmed files, named and with their text, which is
// untrusted data.
type assistantBuildFilesResult struct {
	Untrusted bool                     `json:"untrusted"`
	Files     []assistantBuildFileText `json:"files"`
}

type assistantBuildFileText struct {
	Name string `json:"name"`
	Text string `json:"text"`
}

// assistantToolBuildFiles is build_files: the files the person confirmed, and nothing beyond them. A review
// session has none, and a session that was never given a repository answers an empty list.
func (s *Server) assistantToolBuildFiles(e *assistantToolEnv) (any, *assistantRefusal) {
	if assistantToolRefusedInReview(e.sess.Purpose, types.AssistantToolBuildFiles) {
		return nil, assistantReviewRefusal(types.AssistantToolBuildFiles)
	}
	var a types.AssistantBuildFilesArgs
	if err := decodeStrictJSON(e.args, &a); err != nil {
		return nil, assistantRefusalFor(http.StatusBadRequest, reasonInvalidRequestBody, "This tool takes no arguments.") // PROPOSED
	}
	files, err := s.assistantConfirmedFiles(e.ctx(), e)
	if err != nil {
		return nil, assistantRefusalFor(http.StatusInternalServerError, "", "Could not read the build files.") // PROPOSED
	}
	out := assistantBuildFilesResult{Untrusted: true, Files: []assistantBuildFileText{}}
	for _, f := range files {
		out.Files = append(out.Files, assistantBuildFileText{Name: f.Name, Text: f.Text})
	}
	return out, nil
}

// assistantMarkBuildFiles sets from_build_file on the proposal's parts: true only when every string in a part's
// value is found as a whole token in a confirmed file (assistant.LiteralIn). The model's own words about where a
// value came from are never read, and a session with no confirmed files never sets it.
func (s *Server) assistantMarkBuildFiles(e *assistantToolEnv, p *assistantProposal) *assistantRefusal {
	files, err := s.assistantConfirmedFiles(e.ctx(), e)
	if err != nil {
		return assistantRefusalFor(http.StatusInternalServerError, "", "Could not read the build files.") // PROPOSED
	}
	for i := range p.Parts {
		p.Parts[i].FromBuildFile = len(files) > 0 && assistantValueInFiles(p.Parts[i].Value, files)
	}
	return nil
}

// assistantValueInFiles reports whether value holds at least one string, and every string in it (its values, not
// its keys) is in the files.
func assistantValueInFiles(value json.RawMessage, files []assistant.File) bool {
	var tree any
	if json.Unmarshal(value, &tree) != nil {
		return false
	}
	found, all := false, true
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			found = true
			all = all && assistant.LiteralIn(x, files)
		case []any:
			for _, y := range x {
				walk(y)
			}
		case map[string]any:
			for _, y := range x {
				walk(y)
			}
		}
	}
	walk(tree)
	return found && all
}

// assistantPersonToolCall is the body of POST /assistant/tools/{name}: the purpose, the target the tool reads and
// the tool's own arguments. There is no session, so the body names everything a session holds.
type assistantPersonToolCall struct {
	Purpose types.AssistantPurpose `json:"purpose"`
	Target  types.AssistantTarget  `json:"target"`
	Args    json.RawMessage        `json:"args"`
}

// assistantNoEventStore is the session store of a call with no session: a proposal is returned in the response,
// so the one write a tool makes to a session is dropped.
type assistantNoEventStore struct{ store.AssistantSessionStore }

func (assistantNoEventStore) AppendAssistantEvent(context.Context, uuid.UUID, string, []byte) (types.AssistantEvent, error) {
	return types.AssistantEvent{}, nil
}

// assistantPersonToolList is the tools a person's own agent is offered: the purpose's list without build_files,
// which reads files only a session's person confirmed.
func assistantPersonToolList(purpose types.AssistantPurpose) []types.AssistantToolSpec {
	return slices.DeleteFunc(assistantToolList(purpose), func(t types.AssistantToolSpec) bool {
		return t.Name == types.AssistantToolBuildFiles
	})
}

// handleAssistantPersonToolList is GET /assistant/tools?purpose=compose|review: the tools the person's own agent
// may call. The purpose defaults to compose. It answers a signed-in person only, as every person route does.
func (s *Server) handleAssistantPersonToolList(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.assistantPersonCtx(w, r); !ok {
		return
	}
	purpose := types.AssistantCompose
	if p := r.URL.Query().Get("purpose"); p != "" {
		purpose = types.AssistantPurpose(p)
	}
	if !purpose.Valid() {
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidRequestBody, "purpose must be compose or review.") // PROPOSED
		return
	}
	writeJSON(w, http.StatusOK, assistantPersonToolList(purpose))
}

// assistantPersonTargetRequest is the body's target as the person routes' target check takes it: "new" is the
// empty id of a new run or template draft, and a unit or change names its id.
func assistantPersonTargetRequest(t types.AssistantTarget) (types.AssistantChecksRequest, bool) {
	req := types.AssistantChecksRequest{TargetKind: t.Kind, Target: t.ID}
	switch t.Kind {
	case types.AssistantTargetRun:
		if t.ID == "new" {
			req.Target = ""
		}
	case types.AssistantTargetTemplate:
		if t.ID == "new" {
			req.Target = ""
		} else if t.ID == "" {
			return req, false
		}
	default:
		if t.ID == "" || t.ID == "new" {
			return req, false
		}
	}
	return req, true
}

// handleAssistantPersonToolCall is POST /assistant/tools/{name}: one tool run for a person's own agent, with no
// session. In order: the person's capped context (403 when the request has no signed-in human); the body; a
// known tool (404), one this route offers (403) and the purpose's pairing with the target (400); the tool bucket
// (429); the organisation's switch and the unit's denial (409); the target as that person may read it now; the
// never-sent kinds (409). The tool then runs under a dry run, its strings pass the person's letters, which no
// map is kept for, and the result is cut at 64 KiB. A draft's proposal is the response; nothing is written.
func (s *Server) handleAssistantPersonToolCall(w http.ResponseWriter, r *http.Request) {
	tctx, ok := s.assistantPersonCtx(w, r)
	if !ok {
		return
	}
	body, ok := readCappedBody(w, r, assistantToolArgsMax, "tool call")
	if !ok {
		return
	}
	var call assistantPersonToolCall
	if err := decodeStrictJSON(body, &call); err != nil {
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidRequestBody, "The tool call is not valid.") // PROPOSED
		return
	}
	name := chi.URLParam(r, "name")
	fn, known := assistantToolRegistry()[name]
	if !known {
		assistantRefusalFor(http.StatusNotFound, reasonAssistantToolUnknown, "There is no such tool.").write(w, r) // PROPOSED
		return
	}
	if name == types.AssistantToolBuildFiles {
		assistantRefusalFor(http.StatusForbidden, reasonAssistantToolRefused, "This tool is not offered here.").write(w, r) // PROPOSED
		return
	}
	if !call.Purpose.Valid() || !call.Target.ValidFor(call.Purpose) {
		assistantRefusalFor(http.StatusBadRequest, reasonAssistantPurposeTargetMismatch, "Compose takes a run, unit or template. Review takes a change.").write(w, r)
		return
	}
	if assistantToolRefusedInReview(call.Purpose, name) {
		assistantReviewRefusal(name).write(w, r)
		return
	}
	req, ok := assistantPersonTargetRequest(call.Target)
	if !ok {
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidRequestBody, "Name the target's id.") // PROPOSED
		return
	}
	snap := assistantSnapshotOf(r.Context())
	tr := r.WithContext(tctx)
	if s.assistantToolRateRefused(w, tr, snap.Principal) {
		return
	}
	if ref := s.assistantPersonSwitch(tctx, call.Purpose); ref != nil {
		ref.write(w, tr)
		return
	}
	s.assistantPersonTarget(w, tr, req, func(tr *http.Request, rt assistantTarget) {
		s.assistantRunPersonTool(w, tr, snap, call, fn, rt)
	})
}

// assistantRunPersonTool is the call's last steps once the target is read: the never-sent kinds, the person's
// letters, the settings, then the tool.
func (s *Server) assistantRunPersonTool(w http.ResponseWriter, tr *http.Request, snap assistantSnapshot, call assistantPersonToolCall, fn assistantToolFunc, rt assistantTarget) {
	ctx := tr.Context()
	sc, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		assistantRefusalFor(http.StatusInternalServerError, "", "Could not read the settings.").write(w, tr) // PROPOSED
		return
	}
	for _, kind := range []string{assistantStaticKind(rt.AssistantTarget), rt.govKind} {
		if ref := assistantNeverSent(sc.Assistant, kind); ref != nil {
			ref.write(w, tr)
			return
		}
	}
	in, err := s.assistantInputs(tr, rt, call.Purpose, sc.Assistant, snap)
	if err != nil {
		assistantRefusalFor(http.StatusInternalServerError, "", "Could not read the records.").write(w, tr) // PROPOSED
		return
	}
	letters := assistant.FirstPayload(in).Letters
	sess := types.AssistantSession{
		Principal: snap.Principal, Email: snap.Email, Role: oidcRoleFromContext(ctx), UserType: snap.UserType,
		Groups: snap.Groups, GroupsTruncated: snap.GroupsTruncated,
		Purpose: call.Purpose, TargetKind: rt.Kind, TargetKey: rt.key(), PersonLetters: letters,
	}
	args := call.Args
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	out, ref := fn(s, &assistantToolEnv{r: tr, ss: assistantNoEventStore{}, sess: sess, snap: snap, sc: sc, rt: rt, args: args})
	if ref == nil {
		var raw json.RawMessage
		if raw, ref = assistantToolResult(out, assistant.LettersFromMap(letters)); ref == nil {
			writeJSON(w, http.StatusOK, raw)
			return
		}
	}
	ref.write(w, tr)
}
