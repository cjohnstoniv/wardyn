// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The background denial contract. A run launched as a Background task has no
// interactive terminal, SSH, interactive exec or attach, web application gateway
// or graphical desktop, whatever the caller sends later and whoever the caller is
// (a super admin included: this is the run's shape, not a permission). Logs,
// audit, status and the authorised lifecycle controls (kill, stop, approve) stay.
//
// Three exceptions. The first two are on a macOS VM's built-in desktop alone.
//
// The first is a view-only watch (run_background_watch.go). It opens only by its
// own ticket and answers to backgroundWatchRefusal, at the mint, at the enter, at
// the stream and at every re-check; nothing reaches the display but read requests,
// and no clipboard moves either way.
//
// The second is the attended window (run_mac_window.go): the run's own person,
// sitting at the Mac their own runner is on, opens a window onto the VM there. It
// answers to macWindowRefusal at the grant and at every 30 s re-check, and never
// to backgroundOnlyRefusal: a background run's owner may sit at it, and no browser
// session keeps control beside it.
//
// The third is one command at a time (run_exec.go): POST /runs/{id}/exec takes a
// background run, so a pipeline step can run commands in its own headless run. It
// opens no terminal, SSH channel or relay. It answers to execFreshRun, which is
// sshFreshRun less the background refusal, to refuseExecGovernance (deny_interactive,
// and deny_task_mode_exec on a background run), to the data_out rule and to the
// run's SSH channel cap, and each command writes a run.command.exec row. Its output
// is neither masked nor recorded. The run's SSH access stays closed.
//
// A declared noVNC, a Linux VM's desktop, the Files panel, sign-ins, the terminal,
// interactive exec and SSH refuse as ever.
//
// The stored field is agent_runs.experience (types.AgentRun.Experience), written
// once at create from the request. The single predicate is
// types.AgentRun.BackgroundOnly, and every door asks it through
// backgroundOnlyRefusal. A door that reads the request, or the legacy Interactive
// flag, instead is the bug this contract exists to prevent: Interactive is an
// execution detail that a no-task request even coerces to true.
//
// A run with no stored experience (an older client, or before 0.9) is not
// background-only: it keeps the behaviour every door has today. That is a
// compatibility choice made in exactly one place, BackgroundOnly.
//
// Each door is implemented by its owning lane; backgroundDoors is the list, with
// the symbols an owner edits and the /runs/{id} routes that lead to it. Enforced
// says whether the door asks the predicate yet, and TestBackgroundDoorsAreHonest
// holds that column to the code: a door is Enforced only when EVERY listed symbol
// calls backgroundOnlyRefusal or refuseBackgroundOnly, so a half-wired door cannot
// claim a denial that is not there. TestRunRoutesAreClassified fails when a new
// /runs/{id} route is registered that is neither a door's route nor listed in
// passiveRunRoutes, so a new interactive route cannot slip in unlisted.
//
// Revive is not a door. It gives a lost run a new proxy and restarts a rebooted
// run's agent, which is lifecycle recovery, and a background task keeps its
// authorised lifecycle controls. A revived Background run still refuses every
// door below, because the stored experience survives the revive.

// backgroundDoor is one way a person or tool enters a running sandbox.
type backgroundDoor struct {
	// Door is the surface as the refusal names it: "no {Door}".
	Door string
	// Owner is the lane that implements the denial at this door.
	Owner string
	// Symbols are the functions the owner edits. A door with no surface yet has none.
	Symbols []string
	// Routes are the /runs/{id} routes that open this door, as "METHOD /path".
	// SSH's channels and the UI gateway are not under /runs/{id}; their Symbols are the guard.
	Routes []string
	// Enforced is true once every symbol asks backgroundOnlyRefusal.
	Enforced bool
}

// backgroundDoors lists every interactive door. `wardyn attach` and
// `wardyn ssh`, the SDK and the console reach the same routes and the same SSH
// gateway, so a direct API or CLI call needs no door of its own: denying here
// denies there.
var backgroundDoors = []backgroundDoor{
	// admitRunEntry, not handleAttachTicket: the ticket mint and a "Needs you" takeover's three
	// verbs (loadTakeover, under /approvals/{id}) enter only through it, and it asks the predicate.
	{Door: "terminal", Owner: "H4 (attach relay), H5", Symbols: []string{"admitRunEntry", "handleAttachWS", "handleAttachTakeover"},
		Routes: []string{"POST /runs/{id}/attach-ticket", "POST /runs/{id}/attach/ticket", "GET /runs/{id}/attach", "POST /runs/{id}/attach/takeover"}, Enforced: true},
	{Door: "interactive exec", Owner: "C-mode-doors", Symbols: []string{"establishExec"}, Enforced: true},
	// sshFreshRun, not the channel handlers: those take a run id and hold no run,
	// while sshFreshRun is the one fresh read every channel bridge (shell, exec,
	// sftp, wardyn-sync, direct-tcpip) makes before it execs. POST /runs/{id}/exec is
	// the exec channel over HTTP (run_exec.go) and the contract's third exception: its
	// read is execFreshRun, which takes a background run (TestBackgroundExecIsTheDoorsThirdException).
	{Door: "SSH access", Owner: "C-mode-doors", Symbols: []string{"sshAuth", "sshFreshRun", "sshRunEntryRefusal"},
		Routes: []string{"POST /runs/{id}/exec", "GET /runs/{id}/ssh"}, Enforced: true},
	// Port forwarding over the organisation (#3281): an SSH -L channel's reach over the attach family, for a deployment
	// whose gateway is off. handleAttachForward asks the predicate itself, after the entry rule.
	{Door: "port forwarding", Owner: "#3281", Symbols: []string{"handleAttachForward"},
		Routes: []string{"GET /runs/{id}/attach/forward"}, Enforced: true},
	// handleUIEnter only parses and delegates to uiEnterCommon, and handleUIBind
	// sets a binding cookie without reading any run, so neither can ask honestly.
	// An app's ticket (handleAppTicket) is minted only for an inbound app, the door's
	// one exception, so the predicate is asked where its ticket is spent: uiEnterCommon.
	// The open session's re-check is uiSessionArms, not uiSessionStillAuthorized: the re-check asks the
	// portal's arm first (uiSessionAuthority), then every other arm, this predicate among them, in uiSessionArms.
	// A preview's PUT and ticket ask the predicate in runPreviewCheck, and its ticket is spent in uiEnterCommon.
	{Door: "web application gateway", Owner: "C-mode-doors", Symbols: []string{"uiEnterCommon", "uiSessionArms", "runPreviewCheck"},
		Routes: []string{"POST /runs/{id}/apps/{app}/ticket", "PUT /runs/{id}/previews/{port}", "POST /runs/{id}/previews/{port}/ticket"}, Enforced: true},
	// The desktop's own display is the novnc app, behind the web application
	// gateway above. Its routes here are the Files panel, which moves files in and
	// out of the graphical desktop (desktopRun), and the person's sign-in inside it
	// (#2972): signinRun is the one read every sign-in route makes before it acts.
	// A VM desktop's pause and resume (#2972) refuse in mayPauseDesktopAgent.
	{Door: "desktop", Owner: "CTL-A (desktop Files panel), CTL-C (desktop sign-ins), local window", Symbols: []string{"desktopRun", "signinRun", "mayPauseDesktopAgent", "localWindowCheck"},
		// POST .../desktop/watch-ticket is the contract's first exception, asked in uiEnterCommon and uiSessionStillAuthorized.
		// POST .../desktop/window is the contract's second exception, asked in macWindowRefusal.
		// POST .../desktop/local-window is no exception: localWindowCheck refuses a background run.
		Routes: []string{"POST /runs/{id}/desktop/watch-ticket", "POST /runs/{id}/desktop/window", "POST /runs/{id}/desktop/local-window", "GET /runs/{id}/desktop/files", "PUT /runs/{id}/desktop/files/{name}", "GET /runs/{id}/desktop/files/{name}",
			"POST /runs/{id}/desktop/files/{name}/review", "POST /runs/{id}/desktop-signin", "POST /runs/{id}/desktop-signin/shares", "POST /runs/{id}/desktop-signin/end",
			"POST /runs/{id}/desktop/sign-ins/pause", "POST /runs/{id}/desktop/sign-ins/resume"}, Enforced: true},
}

// passiveRunRoutes are the /runs/{id} routes that are not interactive doors: reads (including recording
// replay), lifecycle changes (end, title, kill, resume, revive, bring-back), and three writes that open
// nothing: profile synthesis, the live egress narrowing and a security operator's node record. All stay available to a background run.
var passiveRunRoutes = map[string]string{
	"GET /runs/{id}":                     "read the run",
	"GET /runs/{id}/ado-tokens":          "read",
	"GET /runs/{id}/attach-holder":       "read who holds the terminal; opens nothing",
	"GET /runs/{id}/attach/holder":       "read who holds the terminal; opens nothing",
	"GET /runs/{id}/containment":         "read the containment hold; opens nothing",
	"GET /runs/{id}/desktop/sign-ins":    "read the desktop's sign-in store; opens nothing",
	"GET /runs/{id}/events":              "read",
	"GET /runs/{id}/launch-intent":       "read the setup the run was launched with; opens nothing",
	"POST /runs/{id}/children":           "start a child run under the run; opens nothing in it",
	"GET /runs/{id}/model-usage":         "read the run's stored token counts; opens nothing",
	"GET /runs/{id}/files":               "read",
	"GET /runs/{id}/grants":              "read",
	"GET /runs/{id}/clones":              "read",
	"GET /runs/{id}/output":              "logs and output stay available",
	"GET /runs/{id}/output/stream":       "logs and output stay available",
	"GET /runs/{id}/policy":              "read",
	"GET /runs/{id}/resources":           "read",
	"GET /runs/{id}/sign-in":             "read",
	"MOUNT /runs/{id}/recording":         "replay of a finished recording",
	"GET /runs/{id}/recording-chain":     "the audit chain check of a recording's range",
	"PATCH /runs/{id}":                   "lifecycle: end and wait",
	"PATCH /runs/{id}/title":             "lifecycle: title",
	"POST /runs/{id}/kill":               "lifecycle: kill",
	"POST /runs/{id}/node-record":        "a security operator records why a held run's node is gone; opens nothing",
	"POST /runs/{id}/profile":            "synthesise a profile from audit",
	"POST /runs/{id}/profile/synthesize": "synthesise a profile from audit",
	"POST /runs/{id}/resume":             "lifecycle: resume a paused run",
	"POST /runs/{id}/pause":              "lifecycle: pause a run",
	"POST /runs/{id}/move":               "lifecycle: move a paused run",
	"GET /runs/{id}/placements":          "read",
	"PATCH /runs/{id}/egress":            "narrows a live run's egress by replacing its proxy, as revive does; opens no shell, terminal or relay",
	"POST /runs/{id}/revive":             "lifecycle recovery; the revived run keeps its stored experience, so every door above still refuses it",

	"POST /runs/{id}/computer-folder/bring-back": "lifecycle: end the run, bringing its computer folder back first; opens no shell",

	// A preview's list and its revoke (run_previews.go) open nothing; its PUT and ticket are the web application
	// gateway's routes, above.
	"GET /runs/{id}/previews":           "read the run's preview URLs; opens nothing",
	"DELETE /runs/{id}/previews/{port}": "revoke a preview URL; opens nothing",

	// A support helper's doors are the entry points supportMayEnter names (support_entry.go); these five open none.
	"POST /runs/{id}/support":                 "a super admin asks to help; opens nothing until the owner accepts",
	"GET /runs/{id}/support":                  "read the run's help request or session; opens nothing",
	"POST /runs/{id}/support/{grant}/accept":  "the owner's answer to a help request; opens nothing itself",
	"POST /runs/{id}/support/{grant}/decline": "the owner's refusal of a help request; opens nothing",
	"POST /runs/{id}/support/{grant}/end":     "ends a help request or session; opens nothing",
	// The Walls view's routes.
	"GET /runs/{id}/walls":        "read",
	"GET /runs/{id}/walls/stream": "read",

	// A run's MCP servers that start from a command (run_mcp_sandbox_routes.go): each acts on a sandbox of the
	// server's own and opens no shell, terminal or relay into the agent's.
	"GET /runs/{id}/mcp-servers":                "lists the run's MCP servers; opens nothing",
	"POST /runs/{id}/mcp-servers/{key}/restart": "restarts one MCP server in its own sandbox",
	"POST /runs/{id}/mcp-servers/{key}/stop":    "stops one MCP server's own sandbox",
}

// backgroundOnlyRefusal is the one call every interactive door makes: nil when
// the run may be entered, the 409 to answer with when it is background-only. A
// door audits its own refusal under the action it already uses.
func backgroundOnlyRefusal(run types.AgentRun, door string) *runRefusal {
	if rf := windowsVMDoorRefusal(run, door); rf != nil {
		return rf
	}
	if !run.BackgroundOnly() {
		return nil
	}
	return runError(http.StatusConflict, reasonRunBackgroundOnly, runBackgroundOnlyMsg(door))
}

// refuseBackgroundOnly is backgroundOnlyRefusal for an HTTP door: true when it
// has answered.
func (s *Server) refuseBackgroundOnly(w http.ResponseWriter, r *http.Request, run types.AgentRun, door string) bool {
	return backgroundOnlyRefusal(run, door).write(s, w, r)
}
