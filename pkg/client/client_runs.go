// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// GetRun fetches a single AgentRun by its UUID.
// Returns 404/APIError when the run does not exist.
func (c *Client) GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error) {
	var out types.AgentRun
	err := c.do(ctx, http.MethodGet, "/api/v1/runs/"+id.String(), nil, &out)
	return out, err
}

// GetRunDetail is GetRun's answer as the server sent it, with what the read adds to the run itself: adoption,
// agents, sync and the rest.
func (c *Client) GetRunDetail(ctx context.Context, id uuid.UUID) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.do(ctx, http.MethodGet, "/api/v1/runs/"+id.String(), nil, &out)
	return out, err
}

// RunSyncRules is the part of GET /runs/{id}'s sync field that `wardyn sync`
// applies: Deny is the organisation's ignore patterns (WARDYN_SYNC_DENY), which
// no ignore file in the synced tree can take back. A server that predates it
// sends none.
type RunSyncRules struct {
	Deny []string `json:"deny"`
	// MaxPushBytes and MaxPullBytes are the run's size caps for one session (0 is none); DenyPull says the run's
	// walls keep the sandbox's changes from coming back, and DenyPullText is the sentence that says so. The
	// server holds all of them anyway.
	MaxPushBytes int64  `json:"max_push_bytes,omitempty"`
	MaxPullBytes int64  `json:"max_pull_bytes,omitempty"`
	DenyPull     bool   `json:"deny_pull,omitempty"`
	DenyPullText string `json:"deny_pull_text,omitempty"`
}

// GetRunSyncRules reads the run's sync rules.
func (c *Client) GetRunSyncRules(ctx context.Context, id uuid.UUID) (RunSyncRules, error) {
	var out struct {
		Sync RunSyncRules `json:"sync"`
	}
	err := c.do(ctx, http.MethodGet, "/api/v1/runs/"+id.String(), nil, &out)
	return out.Sync, err
}

// GetRunAllowedModels reads GET /runs/{id}'s allowed_models: the list the run's proxy holds it to
// and the profile that set it, as written at dispatch; nil when no limit binds the run.
func (c *Client) GetRunAllowedModels(ctx context.Context, id uuid.UUID) (*RunAllowedModels, error) {
	var out struct {
		AllowedModels *RunAllowedModels `json:"allowed_models"`
	}
	err := c.do(ctx, http.MethodGet, "/api/v1/runs/"+id.String(), nil, &out)
	return out.AllowedModels, err
}

// ListRunsPage is ListRuns plus the server's X-Wardyn-Truncated signal:
// truncated=true means a further page exists and this one is not the whole
// list. See the package doc's "# Pagination" for why every list family answers
// this and not just the audit trail.
func (c *Client) ListRunsPage(ctx context.Context, opts ...ListOpts) (runs []types.AgentRun, truncated bool, err error) {
	var hdr http.Header
	err = c.do(ctx, http.MethodGet, appendListOpts("/api/v1/runs", opts), nil, &runs, &hdr)
	return runs, hdr.Get("X-Wardyn-Truncated") == "true", err
}

// ListRuns returns runs in reverse creation order. Pass a ListOpts to page.
// Prefer ListRunsPage, which also returns the server's truncation signal — this
// form cannot tell "this is everything" from "this is page 1 of more".
func (c *Client) ListRuns(ctx context.Context, opts ...ListOpts) ([]types.AgentRun, error) {
	runs, _, err := c.ListRunsPage(ctx, opts...)
	return runs, err
}

// ListGrantsPage is ListGrants plus the server's X-Wardyn-Truncated signal:
// truncated=true means a further page exists and this one is not the whole
// list. See the package doc's "# Pagination".
// Returns 404/APIError when the run does not exist.
func (c *Client) ListGrantsPage(ctx context.Context, runID uuid.UUID, opts ...ListOpts) (grants []types.CredentialGrant, truncated bool, err error) {
	var hdr http.Header
	err = c.do(ctx, http.MethodGet, appendListOpts("/api/v1/runs/"+runID.String()+"/grants", opts), nil, &grants, &hdr)
	return grants, hdr.Get("X-Wardyn-Truncated") == "true", err
}

// ListGrants returns the credential-grant eligibility records for a run.
// These are eligibility records (what the run MAY request), not issued
// credentials — some may never be minted. Pass a ListOpts to page; prefer
// ListGrantsPage, which also returns the server's truncation signal.
// Returns 404/APIError when the run does not exist.
func (c *Client) ListGrants(ctx context.Context, runID uuid.UUID, opts ...ListOpts) ([]types.CredentialGrant, error) {
	grants, _, err := c.ListGrantsPage(ctx, runID, opts...)
	return grants, err
}

// KillRunResponse is the body returned by POST /api/v1/runs/{id}/kill.
type KillRunResponse struct {
	ID    uuid.UUID      `json:"id"`
	State types.RunState `json:"state"`
	// Teardown is "confirming" when the sandbox's pods were still terminating at the end of the kill's
	// wait: the run is KILLED and Wardyn confirms the stop in the background (run.kill.confirm).
	Teardown string `json:"teardown,omitempty"`
}

// KillRun initiates the kill sequence for a run: durable state transition
// (compare-and-swap to KILLED) first, then sandbox teardown, identity
// revocation, and credential revocation.
// Returns 202/Accepted with the final state on success.
// Returns 404/APIError when the run does not exist.
// The answer comes after teardown and revocation, which the server can take 45 seconds over, longer for a
// run with child runs: an HTTPClient with a Timeout needs one longer than that. A call that times out has
// not stopped the kill; GetRun says what state the run is in.
func (c *Client) KillRun(ctx context.Context, id uuid.UUID) (KillRunResponse, error) {
	var out KillRunResponse
	err := c.do(ctx, http.MethodPost, "/api/v1/runs/"+id.String()+"/kill", nil, &out)
	return out, err
}

// PauseResult is the body returned by POST /api/v1/runs/{id}/pause.
type PauseResult struct {
	ID     uuid.UUID `json:"id"`
	Paused bool      `json:"paused"`
	// Method is "freeze" (the agent frozen in place) or "stop" (the agent stopped, its files kept).
	Method string `json:"method"`
	// Flush is how the pause's write of the sandbox's files went: ok, timeout, failed or unsupported.
	Flush string `json:"flush"`
}

// PauseRun pauses a run (#2992): frozen in place where the runtime can freeze it, else, or with stop, its agent
// stopped and its files kept. Only ResumeRun resumes it.
func (c *Client) PauseRun(ctx context.Context, id uuid.UUID, stop bool) (PauseResult, error) {
	var out PauseResult
	err := c.do(ctx, http.MethodPost, "/api/v1/runs/"+id.String()+"/pause", map[string]bool{"stop": stop}, &out)
	return out, err
}

// ResumeResult is what POST /api/v1/runs/{id}/resume's answer established. ID is always the run asked about. Paused is
// the run's pause after the resume, and stays nil when the answer did not establish it: an empty, null, malformed or
// non-object body, a body with anything after its one JSON value, no paused field or a null one, or another run's id.
// A nil Paused is not a false. A true Paused means a newer pause landed.
type ResumeResult struct {
	ID     uuid.UUID `json:"id"`
	Paused *bool     `json:"paused"`
}

// ResumeRun resumes a paused run. It reads only the status and never the body.
func (c *Client) ResumeRun(ctx context.Context, id uuid.UUID) error {
	return c.do(ctx, http.MethodPost, "/api/v1/runs/"+id.String()+"/resume", nil, nil)
}

// maxResumeAnswer bounds the answer ResumeRunResult reads; the real one is a few dozen bytes.
const maxResumeAnswer = 1 << 20

// ResumeRunResult is ResumeRun that also reads the server's answer, so a caller can tell a run that is running from
// one a newer pause holds. A 2xx answer is a success whose body is read strictly: exactly one JSON object, with
// whitespace allowed after it, naming the run asked about and carrying a paused flag. Any other body, or one that
// cannot be read, gives ResumeResult{ID: id} with a nil Paused, since the resume was accepted but its state is not
// known. Only an error status or a failed request is an error. The request is sent once.
func (c *Client) ResumeRunResult(ctx context.Context, id uuid.UUID) (ResumeResult, error) {
	unknown := ResumeResult{ID: id}
	req, err := c.newRequest(ctx, http.MethodPost, "/api/v1/runs/"+id.String()+"/resume", nil, false)
	if err != nil {
		return unknown, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return unknown, fmt.Errorf("http: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// As in do: parse the whole bounded envelope for its reason, then cap the diagnostic Body.
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxPendingErrBody))
		apiErr := NewAPIError(resp.StatusCode, raw)
		if len(apiErr.Body) > maxErrBody {
			apiErr.Body = apiErr.Body[:maxErrBody]
		}
		return unknown, apiErr
	}
	// One byte past the cap tells a body that ended at the limit from one that went on.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResumeAnswer+1))
	if err != nil || len(raw) > maxResumeAnswer {
		return unknown, nil
	}
	return resumeAnswer(id, raw), nil
}

// resumeAnswer is a resume's answer body read strictly: one JSON object and nothing after it but whitespace, which
// json.Unmarshal enforces. Anything else, a missing or null id, or an id that is not the run's, is unknown (a nil
// Paused).
func resumeAnswer(id uuid.UUID, raw []byte) ResumeResult {
	unknown := ResumeResult{ID: id}
	var out struct {
		ID     *uuid.UUID `json:"id"`
		Paused *bool      `json:"paused"`
	}
	if json.Unmarshal(raw, &out) != nil || out.ID == nil || *out.ID != id || out.Paused == nil {
		return unknown
	}
	return ResumeResult{ID: id, Paused: out.Paused}
}

// EditRunEgressRequest is PATCH /api/v1/runs/{id}/egress's body: allowlist entries to remove and
// hosts to deny. It has no field that adds a host; widening a live run stays an approval.
type EditRunEgressRequest struct {
	RemoveHosts []string `json:"remove_hosts,omitempty"`
	DenyHosts   []string `json:"deny_hosts,omitempty"`
}

// EditRunEgressResponse is the 200 answer: the policy generation the run's new proxy confirmed.
type EditRunEgressResponse struct {
	PolicyGeneration int `json:"policy_generation"`
}

// EditRunEgress narrows a live run's egress at once: the run's proxy is replaced with one that
// enforces the edit, and the answer comes only after that proxy reports the config it loaded.
// A removed host is denied too, for the rest of the run. Any 4xx is a refusal before
// anything changed (409 egress_edit_in_progress: another edit of the run has not answered yet). A 503
// egress_edit_unconfirmed means the new proxy did not confirm and its stop is confirmed (the run is
// lost until revived, or ended when it cannot be kept); a 503 egress_edit_containment_unresolved
// means it did not confirm and its stop is not confirmed yet, and is being retried; a 503
// egress_edit_superseded means another revive replaced the edit's start and nothing was stopped for
// it; its message says whether that revive started from the edited config or the edit was not
// applied and must be sent again. The answer comes within 8 minutes, counted from the server's own
// time limits and not counting a stalled database read: give ctx a deadline of at least 530 seconds.
// An HTTPClient with a Timeout of its own needs that Timeout to be at least 530 seconds too.
func (c *Client) EditRunEgress(ctx context.Context, runID uuid.UUID, req EditRunEgressRequest) (EditRunEgressResponse, error) {
	var out EditRunEgressResponse
	err := c.do(ctx, http.MethodPatch, "/api/v1/runs/"+runID.String()+"/egress", req, &out)
	return out, err
}

// ExecRequest is the body of POST /api/v1/runs/{id}/exec: one command, run
// through /bin/sh -c from the sandbox user's home directory, as an SSH exec
// runs it. TimeoutSec 0 is the server's default of 60 seconds; the most is 300.
// The command may be up to 128 KiB.
type ExecRequest struct {
	Command    string `json:"command"`
	TimeoutSec int    `json:"timeout_sec,omitempty"`
}

// ExecResult is POST /api/v1/runs/{id}/exec's reply. Each stream keeps its
// first 1 MiB, and Truncated says a stream had more. TimedOut says the timeout
// passed and the command's stream was closed; ExitCode is then -1. The command
// itself may keep running in the sandbox until it ends or the run ends.
type ExecResult struct {
	ExitCode  int    `json:"exit_code"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated"`
	TimedOut  bool   `json:"timed_out"`
}

// ExecRun runs one command in a running run and waits for it to end, so an
// HTTPClient with a Timeout needs one longer than the command's. The run's
// owner may call it, on a background run too. A run whose data_out rule is
// review or blocked answers 409 data_out_blocked, as SSH commands are refused there.
func (c *Client) ExecRun(ctx context.Context, id uuid.UUID, req ExecRequest) (ExecResult, error) {
	var out ExecResult
	err := c.do(ctx, http.MethodPost, "/api/v1/runs/"+id.String()+"/exec", req, &out)
	return out, err
}

// ProfileResult is the decoded POST /api/v1/runs/{id}/profile/synthesize reply (Recording
// Mode): the synthesized least-privilege sandbox profile plus the observations
// it was built from. Only the fields callers render/save are modeled — the full
// server response (profileResponse) additionally carries a per-item risk
// breakdown the SDK does not surface.
type ProfileResult struct {
	Proposed struct {
		InlinePolicy RunPolicySpec `json:"inline_policy"`
	} `json:"proposed"`
	OverallRisk  string `json:"overall_risk"`
	Observations struct {
		Domains []struct {
			Host    string   `json:"host"`
			Methods []string `json:"methods"`
		} `json:"domains"`
		Anomalies []string `json:"anomalies"`
	} `json:"observations"`
	Warnings []string `json:"warnings"`
}

// SynthesizeProfile runs Recording Mode synthesis for a run: from its already-
// captured audit / egress / ground-truth events the server proposes a tightened,
// reusable RunPolicy ("sandbox profile"). ADVISORY and READ-ONLY — it mints
// nothing and persists no policy (save the proposal via CreatePolicy).
// POST /api/v1/runs/{id}/profile/synthesize (renamed from /profile in 0.8 —
// docs/sdk.md "Renamed in 0.8" — the old path still answers, as a chi alias,
// for one minor). Returns 404 when the run does not exist.
func (c *Client) SynthesizeProfile(ctx context.Context, runID uuid.UUID) (ProfileResult, error) {
	var out ProfileResult
	err := c.do(ctx, http.MethodPost, "/api/v1/runs/"+runID.String()+"/profile/synthesize", nil, &out)
	return out, err
}

// RecordTaskResult is the decoded POST /api/v1/workspaces/{id}/record reply: the
// launched open-egress recording run plus the resolved session key/mode.
type RecordTaskResult struct {
	RecordRunID string   `json:"record_run_id"`
	TaskKey     string   `json:"task_key"`
	Mode        string   `json:"mode"`
	Detail      string   `json:"detail"`
	Warnings    []string `json:"warnings"`
}

// RecordWorkspaceTask launches a named open (allow-all egress) recording session
// for a workspace via the import pipeline — the operator attaches, does the real
// activity, and stops the run to capture what it actually used.
// POST /api/v1/workspaces/{id}/record with body {"name": name}. Returns 202
// with the launched run; 503 when no runner is wired; 409 while another import
// step is live.
func (c *Client) RecordWorkspaceTask(ctx context.Context, wsID uuid.UUID, name string) (RecordTaskResult, error) {
	var out RecordTaskResult
	err := c.do(ctx, http.MethodPost, "/api/v1/workspaces/"+wsID.String()+"/record",
		map[string]string{"name": name}, &out)
	return out, err
}

// castKeySep separates the run id from a session suffix in a composite cast
// key — a deliberate copy of internal/recording's unexported castSep, not an
// import of it: internal/recording would add chi and pgx to pkg/client's
// build for two lines of string-joining logic no external consumer should pay
// for.
const castKeySep = "~"

// castKey mirrors internal/recording.CastKey (see its own doc comment) — same
// rule, kept in sync by hand, not imported (see castKeySep above).
func castKey(runID, suffix string) string {
	if suffix == "" {
		return runID
	}
	return runID + castKeySep + suffix
}

// GetRecording streams a run's terminal recording as raw asciicast bytes (the
// .cast a player consumes). The caller MUST Close the returned reader.
// GET /api/v1/runs/{id}/recording/{key} — the id really does appear twice: the
// route is mounted per-run and its handler takes the recording's own CAST KEY,
// which defaults to the bare run id (a batch run's single recording) when
// session is omitted — existing zero-arg callers are unaffected. An
// INTERACTIVE run can carry multiple recordings, one per attach session, each
// keyed "<runID>~<session>" (castKey above, mirroring internal/recording's own
// doc comment); pass that session id as the optional session argument to fetch
// one of those instead of the run's own bare-id cast. At most one value is
// meaningful; variadic only to keep it optional without a second method name.
// Returns 404/APIError when the run/session has no recording.
func (c *Client) GetRecording(ctx context.Context, runID uuid.UUID, session ...string) (io.ReadCloser, error) {
	suffix := ""
	if len(session) > 0 {
		suffix = session[0]
	}
	key := castKey(runID.String(), suffix)
	path := "/api/v1/runs/" + runID.String() + "/recording/" + url.PathEscape(key)
	req, err := c.newRequest(ctx, http.MethodGet, path, nil, false)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/x-asciicast")
	resp, err := c.streamClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("http: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxPendingErrBody))
		return nil, cappedAPIError(resp.StatusCode, raw)
	}
	return resp.Body, nil
}
