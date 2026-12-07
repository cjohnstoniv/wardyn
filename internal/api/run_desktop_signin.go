// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/net/publicsuffix"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Desktop sign-ins (issue #2972), off unless WARDYN_DESKTOP_SIGNINS=on. The
// run's owner signs in to websites in a browser of their own inside the run's
// desktop: uid 1001 in the desktop image, every file and socket in a 0700
// tmpfs store that dies with the container, its traffic on the proxy's
// sign-in lane, which never terminates TLS or reads a URL. The agent is
// stopped for the whole sign-in. A login reaches the agent only when the
// person shares one site, which copies that site's cookies into the agent's
// browser; after that the agent holds them, within its egress, until the run
// ends. This is a uid boundary inside one sandbox, not a sandbox boundary.
//
//	POST /runs/{id}/desktop-signin           begin: stop the agent, start the person's display
//	POST /runs/{id}/desktop-signin/shares    {"site": "<host>"}: share one site's login
//	POST /runs/{id}/desktop-signin/end       end: close the display, resume the agent
//
// The display opens through the UI gateway as the reserved app "_signin"
// (run_desktop_signin_relay.go).

const (
	// desktopSigninApp is the UI gateway's name for the sign-in display. Not
	// a slug, so no policy can declare it (validateUIApps).
	desktopSigninApp = "_signin"
	// desktopUIApp is the desktop image's app: a run without it has no
	// sign-in store or sign-in lane.
	desktopUIApp = "novnc"
	// desktopSigninWindow is how long a sign-in stays open (the 0.10.0 ruling).
	desktopSigninWindow = 30 * time.Minute
	// desktopSigninExport caps one share (the 0.10.0 ruling: 512 KiB).
	desktopSigninExport = 512 << 10
	// signinBinary is the image's helper, by absolute path: never PATH-resolved.
	signinBinary = "/usr/local/bin/wardyn-signin"
	// signinExecTimeout bounds one helper exec (start waits up to 45 s).
	signinExecTimeout = 60 * time.Second
)

// desktopSigninRunnerMsg answers a begin on a run dispatched without sign-ins;
// the run itself started normally, without the sign-in lane.
const desktopSigninRunnerMsg = "This run started without desktop sign-ins: they run on this deployment's own Docker runner, in the sign-in desktop image (agent-novnc-signin), on a run started while WARDYN_DESKTOP_SIGNINS was on"

// desktopSigninVMMsg answers the container sign-in on a virtual machine run, which stops the
// container's main process: for a VM that is the hypervisor, not the agent.
const desktopSigninVMMsg = "This run is a virtual machine, which signs in through the machine's own sign-in window, not the container flow"

// signinOffImageNotGranted is desktop_signin_runs.off_reason for a run whose
// image its person chose, held to the exact ref by the image capability, and
// whose sign-in variant no grant of theirs names (signinVariantUngranted).
const signinOffImageNotGranted = "image_not_granted"

// desktopSigninImageNotGrantedMsg answers a begin on such a run.
const desktopSigninImageNotGrantedMsg = "Sign-ins need the sign-in desktop image, which your access doesn't include"

// errSigninNotStarted wraps a helper exec that never ran: the exec could not
// be created or started, or the binary was missing or not executable (exit
// 126 or 127). It changed nothing in the sandbox.
var errSigninNotStarted = errors.New("wardyn-signin did not start")

// End reasons, in desktop_signins.end_reason and the desktop_signin.close row.
const (
	signinEndDone       = "done"
	signinEndExpired    = "expired"
	signinEndRunEnded   = "run_ended"
	signinEndFailed     = "failed"
	signinEndGovernance = string(authz.ReasonGovernanceUnit) // the run's profile now denies interactive sessions (run_desktop_signin_sweep.go)
)

// signinContinueTries is how many sweep passes retry a sign-in whose agent is
// still stopped before the run is killed (desktop_signin_resume_failed): the
// bare SIGCONT of a begin left at the "continue" stage, and an end stuck at the
// "stop" or "resume" stage, whose two stages share one count. The passes made
// ride end_stage ("continue", then "continue:1", "continue:2"; for an end, the
// stage it is stuck at now with the same suffix, kept across a change of
// stage), so the count survives a restart.
const signinContinueTries = 3

// The stages whose sweep passes signinContinueTries counts.
const (
	signinStageContinue = "continue"
	signinStageStop     = "stop"
	signinStageResume   = "resume"
)

// signinStage is the counted stage after made sweep passes.
func signinStage(stage string, made int) string {
	if made == 0 {
		return stage
	}
	return stage + ":" + strconv.Itoa(made)
}

// signinStageMade is how many sweep passes the counted stage has made at a
// row's end_stage; false for any other end_stage. A count signinStage never writes reads as the last pass.
func signinStageMade(endStage, stage string) (int, bool) {
	if endStage == stage {
		return 0, true
	}
	rest, ok := strings.CutPrefix(endStage, stage+":")
	if !ok {
		return 0, false
	}
	made, err := strconv.Atoi(rest)
	if err != nil || made < 1 || made > signinContinueTries || strconv.Itoa(made) != rest {
		// No wardynd path writes such a count (signinStage): one edited by hand is read as the
		// last pass, so the next pass kills the run rather than restarting or stretching the count.
		return signinContinueTries, true
	}
	return made, true
}

// signinEndMade is the stage an end is stuck at and how many sweep passes it
// has made, counted across "stop" and "resume"; false for any other end_stage.
func signinEndMade(endStage string) (string, int, bool) {
	for _, stage := range []string{signinStageStop, signinStageResume} {
		if made, ok := signinStageMade(endStage, stage); ok {
			return stage, made, true
		}
	}
	return "", 0, false
}

// signinProxyAddr is the run proxy's sign-in listener as the sandbox names it.
var signinProxyAddr = net.JoinHostPort("wardyn-proxy", fmt.Sprint(runner.SigninListenPort))

// desktopSigninsFor reports whether a run gets the sign-in image, store and
// lane: the knob is on, the policy declares the desktop, and the run's sandbox
// lands where a sign-in can run (signinTarget). Dispatch reads it once, so
// the image, the store and the proxy key never disagree.
func (s *Server) desktopSigninsFor(ctx context.Context, run types.AgentRun, policy types.RunPolicySpec) bool {
	return s.cfg.DesktopSignins && slices.ContainsFunc(policy.UIApps, func(a types.UIApp) bool { return a.Name == desktopUIApp }) &&
		s.signinTarget(ctx, run)
}

// desktopSigninDispatch is desktopSigninsFor and the sandbox image it
// implies: the sign-in variant of image when sign-ins are on, image itself
// otherwise. Sign-ins are on only when the run gets the sign-in image, which
// carries the helper, and the store records that (MarkDesktopSigninRun), so a
// begin never stops the agent of a run started without them. variantUngranted
// (signinVariantUngranted) keeps a person's own image when the swap would run
// one no grant of theirs names: the run gets no sign-ins, and says why.
func (s *Server) desktopSigninDispatch(ctx context.Context, run types.AgentRun, policy types.RunPolicySpec, image string, variantUngranted bool) (bool, string) {
	st, on := s.desktopSigninStore()
	variant, ok := signinImageFor(image)
	if !on || !ok || !s.desktopSigninsFor(ctx, run, policy) {
		return false, image
	}
	off := ""
	if variantUngranted && variant != image {
		off = signinOffImageNotGranted
	}
	if err := st.MarkDesktopSigninRun(ctx, run.ID, off); err != nil {
		slog.WarnContext(ctx, "wardynd: desktop sign-ins not recorded; the run starts without them", "run_id", run.ID, "err", err)
		return false, image
	}
	if off != "" {
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "desktop_signin.skip", run.ID.String(), "failure",
			mustJSON(map[string]any{"reason": off, "image": image, "signin_image": variant})))
		return false, image
	}
	// The row's image is the provenance of what the sandbox ran, and the
	// create path wrote the pre-swap ref (best-effort, as there).
	if err := s.cfg.Store.SetRunImage(ctx, run.ID, variant); err != nil {
		slog.ErrorContext(ctx, "wardynd: persist run sign-in image failed", slog.String("run_id", run.ID.String()), slog.Any("err", err))
	}
	return true, variant
}

// signinVariantUngranted reports whether the run's image is one its person
// chose and the image capability held to the exact ref (their own --image, or
// their own workspace's base image: runRequestGovernance, seededImageRefusal),
// and the sign-in variant of that ref is not granted to them. An operator's
// image (WARDYN_AGENT_IMAGES, an operator-owned workspace) is not held to a
// grant, so its swap stays.
func (s *Server) signinVariantUngranted(ctx context.Context, req createRunRequest, seed workspaceSeed) bool {
	chosen := (req.Image != "" && !seed.imageOpen) || seed.imageOwner != ""
	variant, ok := signinImageFor(req.Image)
	if !chosen || !ok || variant == req.Image {
		return false
	}
	granted, err := s.capGranted(ctx, capImage, variant)
	return err != nil || !granted
}

// signinTarget reports whether the run's sandbox lands on this deployment's
// own substrate for its class, and that substrate implements
// runner.SigninExecer (the in-process Docker driver). That substrate runs
// this deployment's proxy image, which knows signin_listen. A self-hosted
// runner or a pool's executor runs a proxy of its own that may predate the
// key and would refuse the run with it, so such a run starts without
// sign-ins and a begin answers desktop_signin_runner_unsupported.
func (s *Server) signinTarget(ctx context.Context, run types.AgentRun) bool {
	if run.RunnerID != nil || run.RunnerPoolID != nil {
		return false
	}
	if t, ok := s.cfg.Runner.(runner.SigninTargeter); ok {
		return t.SigninsFor(ctx, s.runLaunchClass(ctx, run)) // routed as the create is
	}
	_, ok := s.cfg.Runner.(runner.SigninExecer)
	return ok
}

// desktopImage and desktopSigninImage are the default desktop image's
// repository name and its sign-in variant's (deploy/images/novnc-signin).
const (
	desktopImage       = "agent-novnc"
	desktopSigninImage = "agent-novnc-signin"
)

// signinImageFor is the sign-in variant of a desktop image ref: repository
// agent-novnc becomes agent-novnc-signin at the same registry and tag, and
// an agent-novnc-signin ref is already it. ok is false for any other ref and
// for a digest-pinned agent-novnc (a digest names one image), which come back
// unchanged: such a run gets no sign-ins.
func signinImageFor(ref string) (string, bool) {
	named, _, pinned := strings.Cut(ref, "@")
	dir, name := "", named
	if i := strings.LastIndex(named, "/"); i >= 0 {
		dir, name = named[:i+1], named[i+1:]
	}
	repo, tag, _ := strings.Cut(name, ":")
	switch {
	case repo == desktopSigninImage:
		return ref, true
	case repo != desktopImage || pinned:
		return ref, false
	}
	if tag != "" {
		tag = ":" + tag
	}
	return dir + desktopSigninImage + tag, true
}

func (s *Server) desktopSigninStore() (store.DesktopSigninStore, bool) {
	st, ok := s.cfg.Store.(store.DesktopSigninStore)
	return st, ok && s.cfg.DesktopSignins && s.cfg.Runner != nil
}

// signinEntry is who may begin, share in and end a run's sign-in: a named
// person who created the run. Not a super admin on someone else's run, not
// the admin token (it is ActorSystem, never a person), not a service
// identity. DSK-B's admitRunEntry replaces this when it lands.
var signinEntry = func(run types.AgentRun, actorType types.ActorType, principal string) bool {
	return actorType == types.ActorHuman && principal != "" &&
		!isServicePrincipal(principal) && run.CreatedBy == principal
}

// signinRun loads the run for a sign-in door and answers every refusal that
// comes before the sign-in's own state.
func (s *Server) signinRun(w http.ResponseWriter, r *http.Request) (types.AgentRun, store.DesktopSigninStore, bool) {
	id, ok := parseIDParam(w, r, "id", "run")
	if !ok {
		return types.AgentRun{}, nil, false
	}
	run, ok := s.getRunForEntry(w, r, id)
	if !ok {
		return types.AgentRun{}, nil, false
	}
	st, on := s.desktopSigninStore()
	if !on {
		writeErrorReason(w, http.StatusNotImplemented, reasonDesktopSigninsOff, "desktop sign-ins are off on this deployment (WARDYN_DESKTOP_SIGNINS)")
		return types.AgentRun{}, nil, false
	}
	actorType, principal := actorFromRequest(r)
	if !signinEntry(run, actorType, principal) {
		s.refuseRunOwnerOnly(w, r, run)
		return types.AgentRun{}, nil, false
	}
	if s.refuseBackgroundOnly(w, r, run, "desktop") {
		return types.AgentRun{}, nil, false
	}
	if run.State != types.RunRunning || run.SandboxRef == "" || runIsKept(run) {
		writeErrorReason(w, http.StatusConflict, reasonDesktopSigninNotRunning, signinNotRunningMsg)
		return types.AgentRun{}, nil, false
	}
	return run, st, true
}

// signinNotRunningMsg is the sign-in doors' answer for a run that is not running, or is kept.
const signinNotRunningMsg = "The run is not running, so it has no desktop to sign in to"

type desktopSigninBeginResponse struct {
	SigninID  uuid.UUID `json:"signin_id"`
	ExpiresAt time.Time `json:"expires_at"`
	// App is the UI gateway app that shows the sign-in display.
	App string `json:"app"`
}

// handleBeginDesktopSignin stops the agent, proves it stopped, and starts the
// person's display. The display never starts unless the stop is proven, and
// any failure after the stop resumes the agent before it answers. The run's
// profile is asked first, so a refused begin never stops the agent. signinRun
// does not ask it: End shares that, and End is how a person gives the agent back
// from a sign-in a limit arrived during.
func (s *Server) handleBeginDesktopSignin(w http.ResponseWriter, r *http.Request) {
	run, st, ok := s.signinRun(w, r)
	if !ok {
		return
	}
	if (!s.isOperator(r.Context()) || !s.adminDoorExempt(run)) && (s.refuseUIAppsDenied(w, r, run) || s.refuseInteractiveAttach(w, r, run)) {
		return
	}
	ctx := r.Context()
	_, principal := actorFromRequest(r)
	apps, err := s.effectiveUIApps(ctx, run.ID)
	if err != nil {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonDesktopSigninUnavailable, "the run's policy could not be read")
		return
	}
	if !slices.ContainsFunc(apps, func(a types.UIApp) bool { return a.Name == desktopUIApp }) {
		writeErrorReason(w, http.StatusConflict, reasonDesktopSigninNoDesktop, "this run has no desktop: its policy declares no \""+desktopUIApp+"\" app")
		return
	}
	if run.MachineKind.IsVM() {
		writeErrorReason(w, http.StatusConflict, reasonDesktopSigninRunnerUnsupported, desktopSigninVMMsg)
		return
	}
	if !s.signinTarget(ctx, run) {
		writeErrorReason(w, http.StatusConflict, reasonDesktopSigninRunnerUnsupported, desktopSigninRunnerMsg)
		return
	}
	off, dispatched, err := st.DesktopSigninRun(ctx, run.ID)
	if err != nil {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonDesktopSigninUnavailable, "the run's sign-in could not be read")
		return
	}
	if off == signinOffImageNotGranted {
		writeErrorReason(w, http.StatusConflict, reasonDesktopSigninImageNotGranted, desktopSigninImageNotGrantedMsg)
		return
	}
	if !dispatched || off != "" {
		writeErrorReason(w, http.StatusConflict, reasonDesktopSigninRunnerUnsupported, desktopSigninRunnerMsg)
		return
	}
	if err := s.thawForExec(ctx, run, types.ActorHuman, principal, "desktop_signin"); err != nil {
		writeErrorReason(w, http.StatusBadGateway, reasonDesktopSigninPauseFailed, "the run is paused and could not be resumed for the sign-in; try again")
		return
	}

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		writeErrorReason(w, http.StatusInternalServerError, reasonDesktopSigninUnavailable, "the sign-in could not be started")
		return
	}
	cred := base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(cred))
	now := s.cfg.Now()
	si := types.DesktopSignin{ID: uuid.New(), RunID: run.ID, Holder: principal, CredentialHash: sum[:],
		BeganAt: now, ExpiresAt: now.Add(desktopSigninWindow)}
	if err := st.BeginDesktopSignin(ctx, si); err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeErrorReason(w, http.StatusConflict, reasonDesktopSigninOpen, "a sign-in is already open on this run")
			return
		}
		slog.ErrorContext(ctx, "wardynd: begin desktop sign-in", "run_id", run.ID, "err", err)
		// An insert that answered an error may still have landed, when the request was cancelled or the
		// connection lost during its round trip: close that row. Nothing closes when none was written.
		s.endUnstartedDesktopSignin(ctx, st, run, si)
		writeErrorReason(w, http.StatusServiceUnavailable, reasonDesktopSigninUnavailable, "the sign-in could not be recorded")
		return
	}
	fail := func(status int, reason, msg, stage string, cause error) {
		slog.WarnContext(ctx, "wardynd: desktop sign-in did not start", "run_id", run.ID, "stage", stage, "err", cause)
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorHuman, principal, "desktop_signin.begin", run.ID.String(), "failure",
			mustJSON(map[string]any{"signin_id": si.ID, "stage": stage})))
		if errors.Is(cause, runner.ErrSigninUnsupported) {
			status, reason, msg = http.StatusConflict, reasonDesktopSigninRunnerUnsupported, desktopSigninRunnerMsg
		}
		writeErrorReason(w, status, reason, msg)
	}

	// 1. The agent: pid 1 from outside its namespace, then every other
	// process of its uid, proven stopped by the helper.
	se, _ := s.cfg.Runner.(runner.SigninExecer)
	if se == nil {
		s.endUnstartedDesktopSignin(ctx, st, run, si)
		fail(0, "", "", "pause", runner.ErrSigninUnsupported)
		return
	}
	// The SIGSTOP, the display's start and the pause record's write run
	// within signinBeginHold (handleEndDesktopSignin).
	pctx, pcancel := context.WithTimeout(ctx, signinBeginHold)
	defer pcancel()
	if err := se.SignalMain(pctx, run.SandboxRef, "SIGSTOP"); err != nil {
		if !errors.Is(err, runner.ErrSigninUnsupported) {
			// Any other answer can follow a stop that landed, or come before one dockerd
			// still applies: continue pid 1 and close the row, as when pause-agent never ran.
			s.abandonDesktopSignin(ctx, se, run, si, principal)
		} else {
			s.endUnstartedDesktopSignin(ctx, st, run, si)
		}
		fail(http.StatusBadGateway, reasonDesktopSigninPauseFailed, "the agent could not be stopped, so the sign-in did not start", "pause", err)
		return
	}
	pauseRec, err := s.signinExec(ctx, run, signinAsAgent, nil, 1<<20, "pause-agent")
	if err != nil {
		if errors.Is(err, errSigninNotStarted) {
			// pause-agent never ran, so pid 1 is the one process this begin
			// stopped: continue it and close the row.
			s.abandonDesktopSignin(ctx, se, run, si, principal)
		} else {
			// What pause-agent stopped is unknown when its exec broke, so the
			// full rollback runs resume-agent and then continues pid 1; when
			// that cannot finish, the row keeps its end request and the sweep
			// retries.
			s.rollbackDesktopSignin(ctx, run, si, principal)
		}
		fail(http.StatusBadGateway, reasonDesktopSigninPauseFailed, "the agent could not be proven stopped, so the sign-in did not start; Wardyn resumes the agent, or ends the run if it cannot", "pause", err)
		return
	}
	if !json.Valid(pauseRec) {
		pauseRec = []byte(`{}`)
	}
	si.PauseRecord = pauseRec

	// 2. The person's display, with the lane credential on stdin. The desktop's screen recording keeps
	// no frames from here until the sign-in closes (closeDesktopSignin), a failed start included.
	if s.desktopRecorded(run) {
		s.PauseDesktopRecording(ctx, run, desktopPauseSignin, si.ID.String())
	}
	startCfg, _ := json.Marshal(map[string]string{"credential": cred, "proxy": signinProxyAddr})
	if _, err := s.signinExec(pctx, run, signinOpensDisplay, startCfg, 64<<10, "start"); err != nil {
		// The row keeps what pause-agent stopped, when this write lands, for a rollback the sweep has to finish.
		rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), signinExecTimeout)
		_ = st.SetDesktopSigninPauseRecord(rctx, si.ID, pauseRec)
		rcancel()
		s.rollbackDesktopSignin(ctx, run, si, principal)
		fail(http.StatusBadGateway, reasonDesktopSigninStartFailed, "the sign-in display did not start; Wardyn resumes the agent, or ends the run if it cannot", "start", err)
		return
	}
	// The record is written only once the display is up: an end refuses a row without one
	// (handleEndDesktopSignin), so no end closes the row before the display it must close exists.
	if err := st.SetDesktopSigninPauseRecord(pctx, si.ID, pauseRec); err != nil {
		s.rollbackDesktopSignin(ctx, run, si, principal)
		fail(http.StatusServiceUnavailable, reasonDesktopSigninUnavailable, "the sign-in could not be recorded; Wardyn resumes the agent, or ends the run if it cannot", "record", err)
		return
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorHuman, principal, "desktop_signin.begin", run.ID.String(), "success",
		mustJSON(map[string]any{"signin_id": si.ID, "expires_at": si.ExpiresAt})))
	writeJSON(w, http.StatusCreated, desktopSigninBeginResponse{SigninID: si.ID, ExpiresAt: si.ExpiresAt, App: desktopSigninApp})
}

// endUnstartedDesktopSignin closes the row of a sign-in that failed before the agent was stopped.
// A desktop watch may already have read the row open and held the recording, so the hold ends too.
// It runs on its own bounded context: a row left open by a cancelled request would keep every
// recorded desktop stream paused until the sweep's window passed.
// Another end holding the row (claimSigninEnd) closes it instead.
func (s *Server) endUnstartedDesktopSignin(ctx context.Context, st store.DesktopSigninStore, run types.AgentRun, si types.DesktopSignin) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), signinExecTimeout)
	defer cancel()
	_, release, err := s.claimSigninEnd(ctx, st, si)
	if err != nil {
		return // another end holds the row and closes it, no row was written, or the claim's write failed (a later end or the sweep ends it)
	}
	defer release()
	if ended, _ := st.EndDesktopSignin(ctx, si.ID, signinEndFailed, s.cfg.Now()); ended {
		s.endDesktopHold(ctx, run, si.ID.String(), nil)
	}
}

// rollbackDesktopSignin ends a sign-in that failed after the agent stopped.
// When the end itself cannot finish, the row is left for the sweep.
func (s *Server) rollbackDesktopSignin(ctx context.Context, run types.AgentRun, si types.DesktopSignin, principal string) {
	_ = s.finishDesktopSignin(context.WithoutCancel(ctx), run, si, signinEndFailed, types.ActorHuman, principal)
}

// abandonDesktopSignin ends a sign-in whose pause-agent never ran, or whose
// SIGSTOP answered an error: at most pid 1 was stopped, so a bare SIGCONT
// resumes the agent. When pid 1 is not read running after it (continueMain), the
// row is left at the "continue" stage, and the sweep retries only that
// SIGCONT (continueDesktopSignin), never the helper; a state that cannot be
// read closes the row with agent_resumed false. It runs on its own
// bounded context, since the begin's request may be gone.
// It claims the row first (claimSigninEnd), and leaves the row to another end that holds it. A claim the
// store could not write runs it unclaimed: only a bare SIGCONT is sent, and a store fault must not leave the
// agent stopped.
func (s *Server) abandonDesktopSignin(ctx context.Context, se runner.SigninExecer, run types.AgentRun, si types.DesktopSignin, principal string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), signinExecTimeout)
	defer cancel()
	st, ok := s.desktopSigninStore()
	if !ok {
		return
	}
	ctx, release, err := s.claimSigninEnd(ctx, st, si)
	switch {
	case errors.Is(err, errSigninEndUnclaimed):
		release = func() {}
	case err != nil:
		return // another end holds the row and continues the agent, or the row closed
	}
	defer release()
	err = s.continueMain(ctx, se, run)
	if err == nil || errors.Is(err, errSigninStateUnread) {
		_ = s.closeDesktopSignin(ctx, st, run, si, signinEndFailed, types.ActorHuman, principal, err == nil)
		return
	}
	slog.WarnContext(ctx, "wardynd: desktop sign-in did not end", "run_id", run.ID, "stage", signinStageContinue, "err", err)
	if changed, rerr := st.RequestDesktopSigninEnd(ctx, si.ID, signinEndFailed, signinStageContinue); changed || rerr != nil {
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorHuman, principal, "desktop_signin.close", run.ID.String(), "failure",
			mustJSON(map[string]any{"signin_id": si.ID, "reason": signinEndFailed, "stage": signinStageContinue, "agent_resumed": false})))
	}
}

// continueDesktopSignin retries the bare SIGCONT of a sign-in abandonDesktopSignin
// left at the "continue" stage: pid 1 is all that was stopped. A success
// closes the row; after signinContinueTries failed passes the run is killed
// (desktop_signin_resume_failed), so a sandbox is never left stopped and the
// sweep never retries without end. Only the stage change is stored for a
// failed pass: the stuck state was audited once, by the abandon.
func (s *Server) continueDesktopSignin(ctx context.Context, st store.DesktopSigninStore, run types.AgentRun, si types.DesktopSignin,
	made int, reason string, actorType types.ActorType, actor string) error {
	if made < signinContinueTries {
		var err error
		resumed := false // a runner that cannot be read has not shown the agent running
		if se, ok := s.cfg.Runner.(runner.SigninExecer); ok {
			err = s.continueMain(ctx, se, run)
			resumed = err == nil
		}
		if err == nil || errors.Is(err, errSigninStateUnread) {
			return s.closeDesktopSignin(ctx, st, run, si, reason, actorType, actor, resumed)
		}
		made++
		slog.WarnContext(ctx, "wardynd: desktop sign-in could not continue the agent", "run_id", run.ID, "tries", made, "err", err)
		if made < signinContinueTries {
			_, rerr := st.RequestDesktopSigninEnd(ctx, si.ID, reason, signinStage(signinStageContinue, made))
			return errors.Join(err, rerr)
		}
	}
	return s.killStuckDesktopSignin(ctx, st, run, si, signinStageContinue, reason, actorType, actor)
}

// killStuckDesktopSignin kills the run of a sign-in whose agent is still
// stopped after signinContinueTries counted sweep passes, so a sandbox is never
// left stopped, then closes the row. A kill that fails leaves stage at its last
// pass, and the next pass tries the kill again.
func (s *Server) killStuckDesktopSignin(ctx context.Context, st store.DesktopSigninStore, run types.AgentRun, si types.DesktopSignin,
	stage, reason string, actorType types.ActorType, actor string) error {
	applied, data, err := s.killRunCascade(ctx, run, actorType, actor,
		map[string]any{"reason": reasonDesktopSigninResumeFailed, "signin_id": si.ID})
	if _, kept := data["runner_error"]; err == nil && applied && kept {
		// The run is killed but its sandbox, and the person's display in it, is not gone: the row
		// stays open at its last pass, and the sweep retries the teardown (signinKillOwed).
		err = errors.New("the sandbox of a killed sign-in run was not torn down")
	}
	if err != nil {
		_, rerr := st.RequestDesktopSigninEnd(ctx, si.ID, reason, signinStage(stage, signinContinueTries))
		return errors.Join(err, rerr)
	}
	return s.closeDesktopSignin(ctx, st, run, si, reason, actorType, actor, false)
}

// signinKillOwed reports an end_stage at a counted stage's last pass, which only a kill that failed
// leaves (killStuckDesktopSignin).
func signinKillOwed(endStage string) bool {
	for _, stage := range []string{signinStageContinue, signinStageStop, signinStageResume} {
		if made, ok := signinStageMade(endStage, stage); ok && made >= signinContinueTries {
			return true
		}
	}
	return false
}

type desktopSigninShareRequest struct {
	Site string `json:"site"`
}

type desktopSigninShareResponse struct {
	Site    string `json:"site"`
	Cookies int    `json:"cookies"`
}

// signinSite reduces a host to the registrable domain a share is for. An IP,
// a public suffix and anything that is not a host name are refused.
func signinSite(raw string) (string, bool) {
	h := strings.TrimRight(strings.ToLower(strings.TrimSpace(raw)), ".")
	if h == "" || net.ParseIP(h) != nil || strings.ContainsAny(h, "/:@ ") {
		return "", false
	}
	site, err := publicsuffix.EffectiveTLDPlusOne(h)
	if err != nil {
		return "", false
	}
	return site, true
}

// signinCookie is the part of a shared cookie the server reads: its domain,
// to re-filter what the sandbox's export returned.
type signinCookie struct {
	Domain string `json:"domain"`
}

func cookieForSite(domain, site string) bool {
	d := strings.ToLower(strings.TrimPrefix(domain, "."))
	return d == site || strings.HasSuffix(d, "."+site)
}

// handleShareDesktopSignin copies one site's cookies from the person's browser
// to the agent's. The bytes pass through wardynd's memory once and are never
// stored or logged; the server re-filters them to the site whatever the
// person's side returned. The door is begin's, asked of the profile as it stands
// now: a limit set during a sign-in stops the next share.
func (s *Server) handleShareDesktopSignin(w http.ResponseWriter, r *http.Request) {
	run, st, ok := s.signinRun(w, r)
	if !ok {
		return
	}
	if (!s.isOperator(r.Context()) || !s.adminDoorExempt(run)) && (s.refuseUIAppsDenied(w, r, run) || s.refuseInteractiveAttach(w, r, run)) {
		return
	}
	ctx := r.Context()
	_, principal := actorFromRequest(r)
	var req desktopSigninShareRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	site, ok := signinSite(req.Site)
	if !ok {
		writeErrorReason(w, http.StatusBadRequest, reasonDesktopSigninSiteInvalid, "site must be a host name under a public suffix, such as example.com")
		return
	}
	si, ok := s.heldSignin(w, ctx, st, run, principal)
	if !ok {
		return
	}
	audit := func(outcome string, cookies int, stage string) {
		d := map[string]any{"signin_id": si.ID, "site": site, "cookies": cookies}
		if stage != "" {
			d["stage"] = stage
		}
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorHuman, principal, "desktop_signin.transfer", site, outcome, mustJSON(d)))
	}
	out, err := s.signinExec(ctx, run, signinExportsLogin, nil, desktopSigninExport+1, "export", "--site", site)
	if err != nil {
		audit("failure", 0, "export")
		writeShareFailure(w, err, "the site's login could not be read from the sign-in browser; nothing was shared")
		return
	}
	var cookies []json.RawMessage
	if json.Unmarshal(out, &cookies) != nil {
		audit("failure", 0, "export")
		writeErrorReason(w, http.StatusBadGateway, reasonDesktopSigninShareFailed, "the sign-in browser's answer was unreadable; nothing was shared")
		return
	}
	kept := []json.RawMessage{}
	for _, c := range cookies {
		var ck signinCookie
		if json.Unmarshal(c, &ck) == nil && cookieForSite(ck.Domain, site) {
			kept = append(kept, c)
		}
	}
	body, _ := json.Marshal(kept)
	if _, err := s.signinExec(ctx, run, signinImportsLogin, body, 4<<10, "import", "--site", site); err != nil {
		audit("failure", 0, "import")
		writeShareFailure(w, err, "the login could not be written for the agent; nothing was shared")
		return
	}
	sh := types.DesktopSigninShare{ID: uuid.New(), SigninID: si.ID, RunID: run.ID, Site: site, CookieCount: len(kept),
		SharedBy: principal, SharedAt: s.cfg.Now()}
	if err := st.RecordDesktopSigninShare(ctx, sh); err != nil {
		slog.ErrorContext(ctx, "wardynd: record desktop sign-in share", "run_id", run.ID, "err", err)
	}
	audit("success", len(kept), "")
	writeJSON(w, http.StatusOK, desktopSigninShareResponse{Site: site, Cookies: len(kept)})
}

// writeShareFailure answers a share step that failed: a run that ended or was kept by the step's start lock with
// signinRun's refusal, any other failure with msg.
func writeShareFailure(w http.ResponseWriter, err error, msg string) {
	if errors.As(err, new(startRefused)) {
		writeErrorReason(w, http.StatusConflict, reasonDesktopSigninNotRunning, signinNotRunningMsg)
		return
	}
	writeErrorReason(w, http.StatusBadGateway, reasonDesktopSigninShareFailed, msg)
}

// heldSignin is the run's open sign-in when principal holds it. A sign-in
// whose end was asked for, or whose window passed, is not open: the sweep
// ends it.
func (s *Server) heldSignin(w http.ResponseWriter, ctx context.Context, st store.DesktopSigninStore, run types.AgentRun, principal string) (types.DesktopSignin, bool) {
	si, err := st.OpenDesktopSignin(ctx, run.ID)
	if errors.Is(err, store.ErrNotFound) || err == nil && (si.EndRequested != "" || !s.cfg.Now().Before(si.ExpiresAt)) {
		writeErrorReason(w, http.StatusConflict, reasonDesktopSigninNotOpen, "no sign-in is open on this run")
		return types.DesktopSignin{}, false
	}
	if err != nil {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonDesktopSigninUnavailable, "the run's sign-in could not be read")
		return types.DesktopSignin{}, false
	}
	if si.Holder != principal {
		writeErrorReason(w, http.StatusForbidden, reasonDesktopSigninNotHolder, "this sign-in was begun by someone else")
		return types.DesktopSignin{}, false
	}
	return si, true
}

// handleEndDesktopSignin closes the person's display and resumes the agent.
// When the display cannot be proven closed, or the agent cannot be resumed
// after it, the agent's state is unconfirmed and the sweep retries.
// Another end of the same sign-in still running answers 409, as one whose end was asked for does.
// So does a sign-in whose begin has not yet recorded what it stopped, which it does
// once the person's display is up: an end before then would close the row, and the
// begin's stop or display would land with none open.
func (s *Server) handleEndDesktopSignin(w http.ResponseWriter, r *http.Request) {
	run, st, ok := s.signinRun(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	_, principal := actorFromRequest(r)
	si, ok := s.heldSignin(w, ctx, st, run, principal)
	if !ok {
		return
	}
	if len(si.PauseRecord) == 0 && s.cfg.Now().Before(si.BeganAt.Add(2*signinBeginHold)) {
		writeErrorReason(w, http.StatusConflict, reasonDesktopSigninStarting, "the sign-in is still starting; ask for its end again (refused this way for at most 6 minutes after the sign-in began)")
		return
	}
	if err := s.finishDesktopSignin(ctx, run, si, signinEndDone, types.ActorHuman, principal); err != nil {
		switch {
		case errors.Is(err, errSigninEndClaimed):
			writeErrorReason(w, http.StatusConflict, reasonDesktopSigninNotOpen, "no sign-in is open on this run")
			return
		case errors.Is(err, errSigninEndUnclaimed):
			writeErrorReason(w, http.StatusServiceUnavailable, reasonDesktopSigninUnavailable, "the sign-in's end could not be recorded, so nothing was sent; end the sign-in again")
			return
		}
		msg := "the sign-in display could not be proven closed; the agent's state is unconfirmed while Wardyn retries, and it tries to end the run after 3 failed retries"
		switch {
		case errors.Is(err, errSigninEndUnrecorded):
			msg = "the sign-in display closed, but its end could not be recorded; end the sign-in again"
		case errors.Is(err, errSigninResumeStage):
			msg = "the sign-in display closed, but the agent's resume is unconfirmed; Wardyn retries, and tries to end the run after 3 failed retries"
		}
		writeErrorReason(w, http.StatusBadGateway, reasonDesktopSigninEndFailed, msg)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// finishDesktopSignin ends a sign-in in order: the person's processes are
// killed and proven gone, then the agent is resumed, then the row closes.
// Any failure marks the row for the sweep and leaves the agent stopped. The
// first failure is audited; the sweep's passes over an end already stuck at
// "stop" or "resume" are counted together and store only the stage and the
// count, and after signinContinueTries of them the run is killed, as for the
// "continue" stage.
// An end that no failure has marked claims the row first (claimSigninEnd), and
// sends nothing while another end holds it.
func (s *Server) finishDesktopSignin(ctx context.Context, run types.AgentRun, si types.DesktopSignin, reason string, actorType types.ActorType, actor string) error {
	st, ok := s.desktopSigninStore()
	if !ok {
		return errors.New("desktop sign-ins are off")
	}
	if si.EndRequested == "" {
		var release func()
		var err error
		if ctx, release, err = s.claimSigninEnd(ctx, st, si); err != nil {
			return err
		}
		defer release()
	}
	failed := func(stage string, err error) error {
		slog.WarnContext(ctx, "wardynd: desktop sign-in did not end", "run_id", run.ID, "stage", stage, "err", err)
		if changed, rerr := st.RequestDesktopSigninEnd(ctx, si.ID, reason, stage); changed || rerr != nil {
			s.recordAudit(ctx, s.auditEvent(&run.ID, actorType, actor, "desktop_signin.close", run.ID.String(), "failure",
				mustJSON(map[string]any{"signin_id": si.ID, "reason": reason, "stage": stage, "agent_resumed": false})))
		}
		return err
	}
	if made, ok := signinStageMade(si.EndStage, signinStageContinue); ok {
		return s.continueDesktopSignin(ctx, st, run, si, made, reason, actorType, actor)
	}
	// A sweep pass over an end already stuck at "stop" or "resume" counts, one
	// count for both stages, and stores only the stage and the count, as
	// continueDesktopSignin does: the stuck end was audited once.
	stuckAt, made, counted := signinEndMade(si.EndStage)
	if counted && made >= signinContinueTries {
		return s.killStuckDesktopSignin(ctx, st, run, si, stuckAt, reason, actorType, actor)
	}
	stuck := func(stage string, err error) error {
		if stage == signinStageResume {
			err = fmt.Errorf("%w: %w", errSigninResumeStage, err)
		}
		if !counted {
			return failed(stage, err)
		}
		made++
		slog.WarnContext(ctx, "wardynd: desktop sign-in did not end", "run_id", run.ID, "stage", stage, "tries", made, "err", err)
		if made < signinContinueTries {
			_, rerr := st.RequestDesktopSigninEnd(ctx, si.ID, reason, signinStage(stage, made))
			return errors.Join(err, rerr)
		}
		return s.killStuckDesktopSignin(ctx, st, run, si, stage, reason, actorType, actor)
	}
	if _, err := s.signinExec(ctx, run, signinAsPerson, nil, 4<<10, "stop"); err != nil {
		if errors.Is(err, runner.ErrSandboxGone) {
			return s.closeDesktopSignin(ctx, st, run, si, signinEndRunEnded, actorType, actor, false)
		}
		return stuck(signinStageStop, err)
	}
	rec := si.PauseRecord
	if len(rec) == 0 {
		rec = []byte(`{}`)
	}
	if _, err := s.signinExec(ctx, run, signinAsAgent, rec, 4<<10, "resume-agent"); err != nil {
		return stuck(signinStageResume, err)
	}
	resumed := false // a runner that cannot be read has not shown the agent running
	if se, ok := s.cfg.Runner.(runner.SigninExecer); ok {
		err := s.continueMain(ctx, se, run)
		if err != nil && !errors.Is(err, errSigninStateUnread) {
			return stuck(signinStageResume, err)
		}
		resumed = err == nil
	}
	if err := s.closeDesktopSignin(ctx, st, run, si, reason, actorType, actor, resumed); err != nil {
		return fmt.Errorf("%w: %w", errSigninEndUnrecorded, err)
	}
	return nil
}

func (s *Server) closeDesktopSignin(ctx context.Context, st store.DesktopSigninStore, run types.AgentRun, si types.DesktopSignin,
	reason string, actorType types.ActorType, actor string, resumed bool) error {
	ended, err := st.EndDesktopSignin(ctx, si.ID, reason, s.cfg.Now())
	if err != nil {
		return err
	}
	if !ended {
		return nil
	}
	s.endDesktopHold(ctx, run, si.ID.String(), nil)
	shares, _ := st.CountDesktopSigninShares(ctx, si.ID)
	s.recordAudit(ctx, s.auditEvent(&run.ID, actorType, actor, "desktop_signin.close", run.ID.String(), "success",
		mustJSON(map[string]any{"signin_id": si.ID, "reason": reason, "shares": shares, "agent_resumed": resumed})))
	return nil
}

// signinUser is who one wardyn-signin subcommand runs as, and whether it starts under the run's start lock.
type signinUser int

const (
	signinAsAgent      signinUser = iota // the container's own user
	signinAsPerson                       // the person
	signinOpensDisplay                   // the person, for the step that opens their display; under the start lock
	signinExportsLogin                   // the person, for a share's export; under the start lock
	signinImportsLogin                   // the container's own user, for a share's import; under the start lock
)

// signinExec runs one wardyn-signin subcommand in run's sandbox, as the person
// or as the container's own user (the agent), with stdin, and returns its
// stdout. A non-zero exit, or more than maxOut bytes, is an error. The steps a
// person starts on a live run, the display and a share's export and import,
// start under the run's start lock, on the run as it stands there (sandboxExec's startFresh):
// a run that ended or was kept there is refused (startRefused). The others never
// wait on it, so an end's stop and resume are never refused by a start.
func (s *Server) signinExec(ctx context.Context, run types.AgentRun, as signinUser, stdin []byte, maxOut int, args ...string) ([]byte, error) {
	return s.sandboxExec(ctx, run, as, stdin, maxOut, append([]string{signinBinary}, args...))
}

// sandboxExec is signinExec for a whole argv of two words or more; as is who it runs as, and whether it starts under the run's start lock (signinUser).
func (s *Server) sandboxExec(ctx context.Context, run types.AgentRun, as signinUser, stdin []byte, maxOut int, argv []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, signinExecTimeout)
	defer cancel()
	spec := runner.ExecSpec{Argv: argv}
	name := path.Base(argv[0]) + " " + argv[1]
	var (
		sess *runner.ExecSession
		err  error
	)
	se, _ := s.cfg.Runner.(runner.SigninExecer)
	agent := as == signinAsAgent || as == signinImportsLogin
	start := func(ctx context.Context, run types.AgentRun) (*runner.ExecSession, error) {
		if agent {
			return s.cfg.Runner.ExecStream(ctx, run.SandboxRef, spec)
		}
		return se.ExecStreamAs(ctx, run.SandboxRef, runner.SigninPersonUser, spec)
	}
	switch {
	case !agent && se == nil:
		return nil, runner.ErrSigninUnsupported
	case as == signinOpensDisplay || as == signinExportsLogin || as == signinImportsLogin:
		sess, err = startFresh(s, ctx, run.ID, uiLiveRunWords, execStartBudget, start, closeExecSession)
	default:
		sess, err = start(ctx, run)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errSigninNotStarted, err)
	}
	if sess.Close != nil {
		defer func() { _ = sess.Close() }()
	}
	if sess.Stdin != nil {
		go func() {
			if len(stdin) > 0 {
				_, _ = sess.Stdin.Write(stdin)
			}
			_ = sess.Stdin.Close()
		}()
	}
	errOut := make(chan []byte, 1)
	go func() {
		var b []byte
		if sess.Stderr != nil {
			b, _ = io.ReadAll(io.LimitReader(sess.Stderr, 4<<10))
			_, _ = io.Copy(io.Discard, sess.Stderr)
		}
		errOut <- b
	}()
	out, _ := io.ReadAll(io.LimitReader(sess.Stdout, int64(maxOut)+1))
	_, _ = io.Copy(io.Discard, sess.Stdout)
	stderr := <-errOut
	code, err := sess.Wait()
	if err != nil {
		return nil, err
	}
	if code == 126 || code == 127 {
		return nil, fmt.Errorf("%w: %s exited %d: %s", errSigninNotStarted, name, code, strings.TrimSpace(string(stderr)))
	}
	if code != 0 {
		return nil, fmt.Errorf("%s exited %d: %s", name, code, strings.TrimSpace(string(stderr)))
	}
	if len(out) > maxOut {
		return nil, fmt.Errorf("%s: output over %d bytes", name, maxOut)
	}
	return out, nil
}

// handleInternalDesktopSigninCheck answers the run proxy's sign-in lane: 204
// when the credential is the run's open, unexpired sign-in's, 403 otherwise.
func (s *Server) handleInternalDesktopSigninCheck(w http.ResponseWriter, r *http.Request) {
	claims, err := claimsFromContext(r)
	if err != nil {
		writeErrorReason(w, http.StatusUnauthorized, reasonMissingRunClaims, "missing run claims")
		return
	}
	st, on := s.desktopSigninStore()
	var body struct {
		Credential string `json:"credential"`
	}
	if !on || types.DecodeOneJSON(io.LimitReader(r.Body, 1<<10), &body, false) != nil || body.Credential == "" {
		writeErrorReason(w, http.StatusForbidden, reasonDesktopSigninCredentialRefused, "not an open sign-in's credential")
		return
	}
	sum := sha256.Sum256([]byte(body.Credential))
	open, err := st.DesktopSigninCredentialOpen(r.Context(), claims.RunID, sum[:], s.cfg.Now())
	if err != nil {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonDesktopSigninUnavailable, "the run's sign-in could not be read")
		return
	}
	if !open {
		writeErrorReason(w, http.StatusForbidden, reasonDesktopSigninCredentialRefused, "not an open sign-in's credential")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
