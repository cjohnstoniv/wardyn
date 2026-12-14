// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// A run's remote MCP servers (an MCP component). The gate decides which of the
// run's harnesses each server is turned on for; dispatch gives every such
// harness one random token, the proxy only its digest, and writes the harness's
// own configuration pointing at the proxy's broker route
// (/wardyn/mcp/<token>/<server key>). The broker is the only path to a server,
// holds its credential and applies the run's tool rules to its tools.
//
// A server that starts from a command (transport stdio) runs only in a sandbox
// of its own, never inside the agent's; run_mcp_sandbox_gate.go decides whether
// a run may have one.

const (
	// claudeMCPInteractivePath is Claude Code's managed MCP file, which every
	// interactive session reads. Claude Code refuses --strict-mcp-config while it
	// exists, so an autonomous run never gets it.
	claudeMCPInteractivePath = runner.ManagedFileDir + "/managed-mcp.json"
	// claudeMCPAutonomousPath is the file agent-run passes as a second
	// --mcp-config, under --strict-mcp-config, on both autonomous lanes.
	claudeMCPAutonomousPath = runner.ManagedFileDir + "/wardyn-mcp.json"
	// codexMCPEnv carries Codex CLI's servers, key to broker URL, which its
	// agent-run writes into config.toml. Secret env: each URL holds the token.
	codexMCPEnv = "WARDYN_MCP_SERVERS_JSON"
	// claudeHarness is Claude Code's harness id.
	claudeHarness = "claude-code"
	// mcpServerKeyMax leaves room for a numeric suffix within the broker's
	// 32-byte key.
	mcpServerKeyMax = 28
	// mcpOwnKeyPrefix opens the key of a person's own MCP server (mcpOwnKey).
	// No organisation server's key starts with it (orgMCPKeyFree), so an
	// organisation's tool rules never name a person's server.
	mcpOwnKeyPrefix = "own-"
)

// mcpIncludedHarnesses is the request's harness ids: its included harnesses,
// else the agent an older client names.
func mcpIncludedHarnesses(req createRunRequest) []string {
	var ids []string
	for _, h := range harnessSet(req) {
		ids = append(ids, h.Harness)
	}
	if len(ids) == 0 && req.Agent != "" {
		ids = []string{req.Agent}
	}
	return ids
}

// mcpHarnessUnsupported is why harness cannot take an MCP server, "" when it
// can. Claude Code and Codex CLI read the configuration Wardyn writes; another
// harness gets none.
func mcpHarnessUnsupported(harness string) string {
	if harness == claudeHarness || harness == codexHarness {
		return ""
	}
	name := harness
	if d, ok := harnessByID(harness); ok {
		name = d.Display
	}
	return strings.Replace(accessSentences["mcp_harness_unsupported"], "{harness}", name, 1)
}

// mcpHarnessProblem is a refusal of a reference's mcp_harnesses.
type mcpHarnessProblem struct {
	status      int
	reason, msg string
}

// admitMCPHarnesses decides which of the run's harnesses an MCP component's
// server is turned on for: those the reference lists, each included and able
// to take it, or, when it lists none, every included harness that can.
func admitMCPHarnesses(def types.ComponentDefinition, asked, included []string) ([]string, *mcpHarnessProblem) {
	if def.MCP == nil {
		if asked != nil {
			return nil, &mcpHarnessProblem{http.StatusBadRequest, reasonComponentRefInvalid,
				"mcp_harnesses: only a component with an mcp server is turned on for harnesses"}
		}
		return nil, nil
	}
	if asked == nil {
		usable := slices.DeleteFunc(slices.Clone(included), func(h string) bool { return mcpHarnessUnsupported(h) != "" })
		if len(usable) == 0 {
			return nil, &mcpHarnessProblem{http.StatusUnprocessableEntity, reasonRequestFieldUnavailable,
				"mcp_harnesses: this run has no harness that can use an MCP server. Add Claude Code or Codex CLI, or remove the component."}
		}
		return usable, nil
	}
	for i, h := range asked {
		if !slices.Contains(included, h) {
			return nil, &mcpHarnessProblem{http.StatusBadRequest, reasonComponentRefInvalid,
				fmt.Sprintf("mcp_harnesses[%d]: %q is not a harness of this run", i, h)}
		}
		if why := mcpHarnessUnsupported(h); why != "" {
			return nil, &mcpHarnessProblem{http.StatusUnprocessableEntity, reasonRequestFieldUnavailable,
				fmt.Sprintf("mcp_harnesses[%d]: %s", i, why)}
		}
	}
	return slices.Clone(asked), nil
}

// rawEgressHosts is what a component adds to the run's allowlist: its hosts,
// less a remote MCP server's host at any port, which the broker alone reaches.
// A server that starts from a command adds none: its hosts belong to its own
// sandbox's policy, never the agent's.
func rawEgressHosts(def types.ComponentDefinition) []string {
	if def.LocalMCP() {
		return nil
	}
	if !def.RemoteMCP() {
		return def.Hosts
	}
	server, err := types.MCPURLDestination(def.MCP.URL)
	return slices.DeleteFunc(slices.Clone(def.Hosts), func(h string) bool {
		d, perr := types.ParseDestination(h)
		return err != nil || perr != nil || d.Host == server.Host
	})
}

// mcpServerKeys names each attached MCP server, index-aligned with attached
// ("" for any other component). It is the <server> of the tool names
// mcp__<server>__<tool> rules name. An organisation server's key is its name's
// slug ("mcp" without one), claimed first in component-id order: two
// organisation MCP components never share a key (orgMCPKeyFree), so it is the
// same on every run that attaches it, whatever else the run attaches. A
// person's own server's key is mcpOwnKey, which no organisation server's key
// can be, so an organisation's rules never name it. A person's server takes a
// numeric suffix on a collision with another of the run's servers. A run
// recorded before the own-server namespace (its rows lack OwnMCPKey) keeps the
// keys it was created with: a person's server's plain slug, after the
// organisation's.
func mcpServerKeys(attached []attachedComponent) []string {
	var org, own []int
	for i, a := range attached {
		switch {
		case a.builtin != nil || a.snapshot.Definition.MCP == nil:
		case mcpOrgServer(a.snapshot):
			org = append(org, i)
		default:
			own = append(own, i)
		}
	}
	slices.SortFunc(org, func(x, y int) int {
		return strings.Compare(attached[x].snapshot.ComponentID.String(), attached[y].snapshot.ComponentID.String())
	})
	keys := make([]string, len(attached))
	taken := map[string]bool{}
	for _, i := range slices.Concat(org, own) {
		base := mcpKeyBase(attached[i].snapshot)
		key := base
		for n := 2; taken[key]; n++ {
			key = base + "-" + strconv.Itoa(n)
		}
		keys[i], taken[key] = key, true
	}
	return keys
}

// ownMCPKeyRenamedWarning is the 201's notice that a person's own rule names one of their MCP servers in this run
// by the key it had before their own servers took mcpOwnKeyPrefix.
const ownMCPKeyRenamedWarning = "Your tool rules name mcp__%s__, the old name of your own MCP server's tools. In this run its tools " +
	"are mcp__%s__<tool>, so those rules do not apply to it. Change the rules to the new name."

// ownMCPKeyWarnings is ownMCPKeyRenamedWarning for each of the person's own MCP servers in this run whose key
// before mcpOwnKeyPrefix no server of the run holds now, and which a rule of their own names: a tool rule on one
// of the request's harnesses, or one of their walls. Walls that cannot be read add none: the walls step has
// already refused the run on that.
func (s *Server) ownMCPKeyWarnings(ctx context.Context, req createRunRequest, comps runComponents) []string {
	keys := mcpServerKeys(comps.attached)
	plain := slices.Clone(comps.attached)
	for i := range plain {
		plain[i].snapshot.OwnMCPKey = false
	}
	was := mcpServerKeys(plain)
	var renamed []int
	for i := range keys {
		if keys[i] != was[i] && !slices.Contains(keys, was[i]) {
			renamed = append(renamed, i)
		}
	}
	if len(renamed) == 0 {
		return nil
	}
	var tools []string
	for _, t := range req.Tools {
		for _, r := range t.ToolRules {
			tools = append(tools, r.Tool)
		}
	}
	if walls, err := s.personalWalls(ctx, wallsPerson(ctx)); err == nil && walls.ToolRules != nil {
		for _, r := range *walls.ToolRules {
			tools = append(tools, r.Tool)
		}
	}
	var out []string
	for _, i := range renamed {
		prefixes := proxy.MCPToolPrefixes(was[i])
		if slices.ContainsFunc(tools, func(tool string) bool {
			return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(tool, p) })
		}) {
			out = append(out, fmt.Sprintf(ownMCPKeyRenamedWarning, was[i], keys[i]))
		}
	}
	return out
}

// mcpOrgServer reports whether rc is an organisation's component, whose server
// keeps its plain slug as its key.
func mcpOrgServer(rc types.RunComponent) bool {
	return !rc.SelfDefined && rc.ComponentID != nil
}

// mcpKeyBase is rc's server key before a collision suffix: mcpOwnKey for a
// person's own server on a run recorded with OwnMCPKey, else its name's slug.
func mcpKeyBase(rc types.RunComponent) string {
	if rc.OwnMCPKey && !mcpOrgServer(rc) {
		return mcpOwnKey(rc.Name)
	}
	return mcpSlug(rc.Name)
}

// mcpOwnKey is a person's own server's key: mcpOwnKeyPrefix, then its name's
// slug cut so the key stays within mcpServerKeyMax. The prefix is never cut.
func mcpOwnKey(name string) string {
	s := mcpSlug(name)
	if n := mcpServerKeyMax - len(mcpOwnKeyPrefix); len(s) > n {
		s = strings.TrimRight(s[:n], "-")
	}
	return mcpOwnKeyPrefix + s
}

// ownMCPKeyOrgCollision refuses a run in which a person's own MCP server's key is the key of an organisation MCP
// server in the catalogue, attached or not. orgMCPKeyFree keeps a key that starts mcpOwnKeyPrefix out of the
// organisation's names only from the save door on, so a server saved before it can still hold one, and the
// organisation's tool rules on that key would apply to the person's server. 409 component_name_conflict, audited as
// the component gate's refusals are; a run with no own server reads nothing.
func (s *Server) ownMCPKeyOrgCollision(ctx context.Context, comps runComponents) *componentRefusal {
	keys := mcpServerKeys(comps.attached)
	var own []int
	for i, a := range comps.attached {
		if keys[i] != "" && !mcpOrgServer(a.snapshot) && strings.HasPrefix(keys[i], mcpOwnKeyPrefix) {
			own = append(own, i)
		}
	}
	if len(own) == 0 {
		return nil
	}
	cs, ok := s.cfg.Store.(store.ComponentStore)
	if !ok {
		return nil
	}
	rows, err := cs.ListComponents(ctx, "")
	if err != nil {
		return &componentRefusal{refusal: runServerError("list the organisation's components", err), ordinal: -1}
	}
	for _, i := range own {
		for _, row := range rows {
			if row.Definition.MCP == nil || mcpSlug(row.Name) != keys[i] {
				continue
			}
			a := comps.attached[i]
			return &componentRefusal{ordinal: i, source: a.source, id: a.snapshot.ComponentID, reason: reasonComponentNameConflict,
				refusal: runError(http.StatusConflict, reasonComponentNameConflict, fmt.Sprintf(ownMCPKeyOrgCollisionMsg, a.snapshot.Name, keys[i]))}
		}
	}
	return nil
}

// ownMCPKeyOrgCollisionMsg is ownMCPKeyOrgCollision's refusal.
const ownMCPKeyOrgCollisionMsg = "Your own MCP server %q takes the server key %q, which an organisation MCP server's name also gives, " +
	"so the organisation's tool rules on that key would apply to yours. Rename your server, or ask an admin to rename the organisation one."

// orgMCPKeyLockPart names the one lock (db.ComponentKeyLockClass) an organisation MCP server's save holds
// across orgMCPKeyFree and its write.
const orgMCPKeyLockPart = "org-mcp-key"

// orgMCPKeyFree refuses an organisation MCP component whose server key (its
// name's slug, as cut for the key) starts with mcpOwnKeyPrefix, which only a
// person's own server's key does, or is another organisation MCP component's:
// that key is what an organisation's rules name, so it must name one
// organisation server whichever of them a run attaches, and never a person's.
// 409 component_name_conflict; it reports whether the save may go on.
func orgMCPKeyFree(w http.ResponseWriter, r *http.Request, cs store.ComponentStore, c types.Component) bool {
	if c.Definition.MCP == nil {
		return true
	}
	key := mcpSlug(c.Name)
	if strings.HasPrefix(key, mcpOwnKeyPrefix) {
		writeErrorReason(w, http.StatusConflict, reasonComponentNameConflict, fmt.Sprintf(
			"this organisation MCP server's name gives the server key %q, and a key that starts %q names a person's own server; "+
				"choose a name that does not start with the word own", key, mcpOwnKeyPrefix))
		return false
	}
	rows, err := cs.ListComponents(r.Context(), "")
	if err != nil {
		writeServerError(w, r, "list components", err)
		return false
	}
	for _, row := range rows {
		if row.ID != c.ID && row.Definition.MCP != nil && mcpSlug(row.Name) == key {
			writeErrorReason(w, http.StatusConflict, reasonComponentNameConflict, fmt.Sprintf(
				"another organisation MCP server's name gives the same server key %q, which tool rules name; choose a name that differs in letters or digits", key))
			return false
		}
	}
	return true
}

// mcpSlug is name in lower-case letters, digits and single hyphens.
func mcpSlug(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	s := strings.Trim(b.String(), "-")
	if len(s) > mcpServerKeyMax {
		s = strings.TrimRight(s[:mcpServerKeyMax], "-")
	}
	if s == "" {
		return "mcp"
	}
	return s
}

// componentMCP is one MCP server as dispatch configures it: a remote one (URL)
// or a local one (Launch).
type componentMCP struct {
	// Ordinal is the component's run_components ordinal: its position among
	// the attached components that have a row, so a built-in is not counted.
	Ordinal   int
	Key       string
	URL       string
	Host      string // the URL's bare host, where a header credential is bound
	Harnesses []string
	// Credentialed: the component carries a header secret, whose injection
	// dispatch moves to the broker.
	Credentialed bool
	// Launch is a local server's command; nil for a remote one.
	Launch *types.ComponentMCPLaunch
	// EnvNames is a local server's own variables: its env secrets' and its
	// config's names.
	EnvNames []string
	// Headers is a local server's header secrets: each injection of one is its own sandbox's
	// (takeMCPServerSecrets), never the agent's (sandboxedMCPRule).
	Headers []mcpHeaderSecret
	// GatewayAudience and GatewayUID are an organisation's remote server's: the audience of the
	// identity token its route sends, and the component and version that route is sealed against.
	GatewayAudience, GatewayUID string
	// ToolPins is the component's pin of each tool's descriptor digest, either kind of server's.
	ToolPins map[string]string
}

// mcpHeaderSecret is one header secret of a server that starts from a command: its host and its secret's name,
// never a value.
type mcpHeaderSecret struct{ Host, SecretName string }

// mcpDispatch is what dispatch hands on for the run's MCP servers.
type mcpDispatch struct {
	servers  []proxy.MCPServerConfig
	bindings []proxy.MCPBinding
	files    []runner.ManagedFile
	// gatewayRoutes are the identity routes of the servers kept; gatewayBad names the keys of kept
	// servers whose address can hold none, which refuses the run (gatewayMCPRoutesOf).
	gatewayRoutes []proxy.GatewayIdentityRoute
	gatewayBad    []string
}

// dispatchMCP is dispatch's MCP half. Each server's header credential moves
// off injections, which the generic injector reads, onto the server's broker
// entry; a server whose credential a phase withheld is dropped rather than
// brokered without it, and so is every server on a host withheld (the ceiling
// or the Wardyn boundary denies it, or the boundary does not allow it),
// credentialed or not, with its bindings, as a revive drops one. Each harness a server is on for gets one token and its
// own configuration: Claude Code a managed file, Codex CLI the env its
// agent-run writes into config.toml (env, set here into sandboxEnv). A server
// that starts from a command runs only in a sandbox of its own: it gets its
// entry with no URL and no credential, and its bindings, and
// createRunMCPSandboxes sets its relay target once its sandbox exists.
func dispatchMCP(servers []componentMCP, w withholding, injections *[]runner.InjectionGrant, proxyURL string, interactive bool, env map[string]string) mcpDispatch {
	var out mcpDispatch
	on := map[string][]string{}
	var order []string
	for _, m := range servers {
		if m.Launch == nil && w.withheld(m.Host) {
			continue
		}
		cfg := proxy.MCPServerConfig{Key: m.Key, URL: m.URL, Ordinal: m.Ordinal, ToolPins: maps.Clone(m.ToolPins)}
		if m.Credentialed {
			j := slices.IndexFunc(*injections, func(in runner.InjectionGrant) bool { return hostEqual(in.Rule.Host, m.Host) })
			if j < 0 {
				continue
			}
			id := (*injections)[j].GrantID
			cfg.GrantID = &id
			*injections = slices.Delete(*injections, j, j+1)
		}
		out.servers = append(out.servers, cfg)
		if rt, sends, ok := gatewayMCPDispatchRoute(m); ok {
			out.gatewayRoutes = append(out.gatewayRoutes, rt)
		} else if sends {
			out.gatewayBad = append(out.gatewayBad, m.Key)
		}
		for _, h := range m.Harnesses {
			if _, seen := on[h]; !seen {
				order = append(order, h)
			}
			on[h] = append(on[h], m.Key)
		}
	}
	base := strings.TrimRight(proxyURL, "/") + "/wardyn/mcp/"
	for _, h := range order {
		urls := map[string]string{}
		token, digest := mintMCPToken()
		keys := on[h]
		out.bindings = append(out.bindings, proxy.MCPBinding{Harness: h, SHA256: digest, Servers: keys})
		for _, k := range keys {
			urls[k] = base + token + "/" + k
		}
		switch h {
		case claudeHarness:
			out.files = append(out.files, claudeMCPFile(urls, interactive))
		case codexHarness:
			env[codexMCPEnv] = string(mustJSON(urls))
		}
	}
	return out
}

// claudeMCPFile is Claude Code's MCP configuration: the managed file an
// interactive session reads, or the file agent-run passes an autonomous one.
// Each server is its broker URL.
func claudeMCPFile(urls map[string]string, interactive bool) runner.ManagedFile {
	servers := map[string]any{}
	for k, u := range urls {
		servers[k] = map[string]string{"type": "http", "url": u}
	}
	path := claudeMCPAutonomousPath
	if interactive {
		path = claudeMCPInteractivePath
	}
	content, _ := json.Marshal(map[string]any{"mcpServers": servers})
	return runner.ManagedFile{Path: path, Content: content}
}

// mintMCPToken makes one harness's random MCP token and its SHA-256 digest.
// crypto/rand.Read never returns an error.
func mintMCPToken() (token, digest string) {
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	token = base64.RawURLEncoding.EncodeToString(raw)
	return token, types.TokenDigest(token)
}

// reviveMCPBindings re-derives which harness reaches which MCP server from the
// run's component rows, never from the stored config alone: a server whose row
// is gone or erased is dropped, and each harness keeps only the servers its
// row's mcp_harnesses record. It only narrows. A server in its own sandbox is
// reached at the address its MCP sandbox row pins, so a rebooted agent starts with
// it before the revive re-creates the sandbox.
func (s *Server) reviveMCPBindings(ctx context.Context, run types.AgentRun, cfg *proxy.Config) *reviveError {
	if len(cfg.MCPServers) == 0 {
		return nil
	}
	comps, err := s.runComponentSnapshot(ctx, run.ID)
	if err != nil {
		return reviveRefused(http.StatusServiceUnavailable, reasonReviveOwnerAuthorityUnreadable, loggedMsg(ctx, "re-check the run's MCP servers", err))
	}
	narrowMCPBindings(cfg, comps)
	rows, err := s.reviveMCPRows(ctx, run.ID)
	if err != nil {
		return reviveRefused(http.StatusServiceUnavailable, reasonReviveOwnerAuthorityUnreadable, loggedMsg(ctx, "read the run's MCP servers", err))
	}
	for i := range cfg.MCPServers {
		sv := &cfg.MCPServers[i]
		j := slices.IndexFunc(rows, func(r store.RunMCPSandbox) bool { return r.Ordinal == sv.Ordinal })
		if sv.Relay != nil && j >= 0 && rows[j].RelayAddr != "" {
			sv.Relay.Addr = rows[j].RelayAddr
		}
	}
	return nil
}

// narrowMCPBindings is reviveMCPBindings' narrowing over the rows it read.
func narrowMCPBindings(cfg *proxy.Config, comps []types.RunComponent) {
	on := map[string][]string{}
	cfg.MCPServers = slices.DeleteFunc(cfg.MCPServers, func(sv proxy.MCPServerConfig) bool {
		i := slices.IndexFunc(comps, func(c types.RunComponent) bool { return c.Ordinal == sv.Ordinal })
		if i < 0 || comps[i].Erased || comps[i].Definition.MCP == nil {
			return true
		}
		on[sv.Key] = comps[i].MCPHarnesses
		return false
	})
	for i := range cfg.MCPBindings {
		b := &cfg.MCPBindings[i]
		b.Servers = slices.DeleteFunc(b.Servers, func(k string) bool { return !slices.Contains(on[k], b.Harness) })
	}
}

// What step 5 shows of the run's MCP servers.
const (
	accessKindMCP         = "mcp"        // an MCP component's access row
	viaMCPBroker          = "mcp_broker" // its server's host: the broker route, never raw egress
	toolEnforcerMCPBroker = "mcp_broker" // a harness whose rules only the broker enforces, on its MCP tools
)

// attachedMCP is the MCP binding of the attached component a fact describes,
// and its server's host; nil when it carries no server. A server that starts
// from a command names its sandbox's policy mode; its hosts are the row's.
func attachedMCP(comps runComponents, factID string) (*client.AccessMCP, string) {
	keys := mcpServerKeys(comps.attached)
	for i, a := range comps.attached {
		def := a.snapshot.Definition
		if def.MCP == nil || componentProvSource(a, i).ID != factID {
			continue
		}
		server, _ := types.MCPURLDestination(def.MCP.URL) // a local server has no URL, so no broker host
		out := &client.AccessMCP{ServerKey: keys[i], Transport: def.MCP.Transport,
			Harnesses: slices.Concat([]string{}, a.snapshot.MCPHarnesses)}
		if def.LocalMCP() {
			out.PolicyMode = mcpPolicyModeOf(def)
		}
		return out, server.Host
	}
	return nil, ""
}

// mcpBrokeredServerFor reports whether an MCP server the broker sits in front
// of is turned on for harness: a remote one, or one that starts from a
// command, which the broker reaches through its sandbox's proxy.
func mcpBrokeredServerFor(comps runComponents, harness string) bool {
	return slices.ContainsFunc(comps.attached, func(a attachedComponent) bool {
		return a.snapshot.Definition.MCP != nil && slices.Contains(a.snapshot.MCPHarnesses, harness)
	})
}

// mcpRemoteServerFor reports whether a remote MCP server, which the broker
// sits in front of, is turned on for harness.
func mcpRemoteServerFor(comps runComponents, harness string) bool {
	return slices.ContainsFunc(comps.attached, func(a attachedComponent) bool {
		return a.snapshot.Definition.RemoteMCP() && slices.Contains(a.snapshot.MCPHarnesses, harness)
	})
}

// mcpServersFor is the server keys turned on for harness, in request order.
func mcpServersFor(comps runComponents, harness string) []string {
	out := []string{}
	keys := mcpServerKeys(comps.attached)
	for i, a := range comps.attached {
		if keys[i] != "" && slices.Contains(a.snapshot.MCPHarnesses, harness) {
			out = append(out, keys[i])
		}
	}
	return out
}
