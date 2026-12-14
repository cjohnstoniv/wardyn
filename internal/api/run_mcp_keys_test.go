// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// brokerKeyRE is the broker's server key (proxy mcpServerKeyRE).
var brokerKeyRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

func ownMCP(name string, recorded bool) attachedComponent {
	return attachedComponent{snapshot: types.RunComponent{SelfDefined: true, Name: name, OwnMCPKey: recorded,
		Definition: types.ComponentDefinition{MCP: &types.ComponentMCP{URL: "https://mcp.own.test/mcp"}}}}
}

func orgMCP(name string) attachedComponent {
	id := uuid.New()
	return attachedComponent{snapshot: types.RunComponent{ComponentID: &id, Name: name, OwnMCPKey: true,
		Definition: types.ComponentDefinition{MCP: &types.ComponentMCP{URL: "https://mcp.org.test/mcp"}}}}
}

// TestMCPOwnKey: a person's server's key keeps the whole prefix, cuts the slug so the key fits
// mcpServerKeyMax, and is a key the broker accepts, with no "--" a harness would show as "__".
func TestMCPOwnKey(t *testing.T) {
	for name, want := range map[string]string{
		"Linear":                         "own-linear",
		"":                               "own-mcp",
		"Über __ Tool":                   "own-ber-tool",
		strings.Repeat("b", 40):          "own-" + strings.Repeat("b", 24),
		strings.Repeat("a", 23) + " b c": "own-" + strings.Repeat("a", 23),
	} {
		got := mcpOwnKey(name)
		if got != want || len(got) > mcpServerKeyMax || !brokerKeyRE.MatchString(got) || strings.Contains(got, "--") {
			t.Errorf("mcpOwnKey(%q) = %q, want %q within %d bytes", name, got, want, mcpServerKeyMax)
		}
	}
}

// TestMCPServerKeys_OwnNamespace: on a run recorded with OwnMCPKey a person's servers are keyed behind the prefix
// and take a suffix between themselves; an organisation server keeps its slug. A run recorded before keeps its
// plain keys, the person's server suffixed after the organisation's.
func TestMCPServerKeys_OwnNamespace(t *testing.T) {
	got := mcpServerKeys([]attachedComponent{ownMCP("Linear", true), ownMCP("linear!", true), orgMCP("Linear"),
		ownMCP(strings.Repeat("b", 40), true), ownMCP(strings.Repeat("b", 41), true)})
	want := []string{"own-linear", "own-linear-2", "linear", "own-" + strings.Repeat("b", 24), "own-" + strings.Repeat("b", 24) + "-2"}
	if !slices.Equal(got, want) {
		t.Fatalf("keys %q, want %q", got, want)
	}
	for _, k := range got {
		if !brokerKeyRE.MatchString(k) {
			t.Errorf("key %q is not a broker key", k)
		}
	}
	if got := mcpServerKeys([]attachedComponent{ownMCP("Linear", false), orgMCP("Linear")}); !slices.Equal(got, []string{"linear-2", "linear"}) {
		t.Fatalf("recorded before: keys %q, want linear-2 and linear", got)
	}
}

// TestMCPServersOf_RecordedRunKeepsItsKeys: a dispatch, restart or revive reads the run's snapshot rows, so a run
// recorded before the prefix derives the keys its sandbox rows were written with.
func TestMCPServersOf_RecordedRunKeepsItsKeys(t *testing.T) {
	for recorded, want := range map[bool]string{false: "files", true: "own-files"} {
		comps := runComponents{attached: []attachedComponent{{snapshot: types.RunComponent{SelfDefined: true, Name: "Files",
			OwnMCPKey: recorded, Definition: *localInline("Files").Inline}}}}
		if got := mcpServersOf(comps); len(got) != 1 || got[0].key != want {
			t.Errorf("OwnMCPKey %v: servers %+v, want key %q", recorded, got, want)
		}
	}
}

// listedComponents answers ListComponents with rows, for orgMCPKeyFree.
type listedComponents struct {
	store.ComponentStore
	rows []types.Component
}

func (l listedComponents) ListComponents(context.Context, string) ([]types.Component, error) {
	return l.rows, nil
}

// TestOrgMCPKeyFree_RefusesTheOwnPrefix: an organisation MCP server whose key would start with the prefix is
// refused, so no organisation key is ever a person's server's key (every one of which starts with it).
func TestOrgMCPKeyFree_RefusesTheOwnPrefix(t *testing.T) {
	def := types.ComponentDefinition{MCP: &types.ComponentMCP{URL: "https://mcp.org.test/mcp"}}
	r := httptest.NewRequest(http.MethodPut, "/api/v1/components/x", nil)
	for name, free := range map[string]bool{
		"Own Linear": false, "OWN--linear": false, " own linear!": false, "own " + strings.Repeat("b", 40): false,
		"Own": true, "Owner tools": true, "ownlinear": true, "Town Linear": true, "Linear own": true,
	} {
		rec := httptest.NewRecorder()
		got := orgMCPKeyFree(rec, r, listedComponents{}, types.Component{ID: uuid.New(), Name: name, Definition: def})
		if got != free {
			t.Errorf("%q: free = %v, want %v (%d %s)", name, got, free, rec.Code, rec.Body.String())
		}
		if !free && (rec.Code != http.StatusConflict || errorReasonOf(rec.Body.String()) != reasonComponentNameConflict) {
			t.Errorf("%q: %d %s, want 409 %s", name, rec.Code, rec.Body.String(), reasonComponentNameConflict)
		}
		if strings.HasPrefix(mcpSlug(name), mcpOwnKeyPrefix) == free {
			t.Errorf("%q: key %q free = %v", name, mcpSlug(name), free)
		}
	}
}

// snapshotComponentStore is the component fixture's store reading back the snapshots it holds.
type snapshotComponentStore struct{ *componentTestStore }

func (s snapshotComponentStore) ListRunComponents(_ context.Context, runID uuid.UUID) ([]types.RunComponent, error) {
	s.cmu.Lock()
	defer s.cmu.Unlock()
	return s.snapshots[runID], nil
}

// TestOwnMCPKeysAsQueued: a promoted run's start keys a person's server as its queued snapshot was recorded, and
// any other launch keeps the prefix the gate gave it.
func TestOwnMCPKeysAsQueued(t *testing.T) {
	f := newComponentFixture(t)
	f.srv.cfg.Store = snapshotComponentStore{f.st}
	run := uuid.New()
	for _, tc := range []struct {
		name     string
		ctx      context.Context
		recorded bool
		want     string
	}{
		{"queued before the prefix", withPromotedStart(context.Background(), run, nil, "", false), false, "linear"},
		{"queued with the prefix", withPromotedStart(context.Background(), run, nil, "", false), true, "own-linear"},
		{"not a promoted start", context.Background(), false, "own-linear"},
	} {
		f.st.snapshots[run] = []types.RunComponent{{RunID: run, SelfDefined: true, Name: "Linear", OwnMCPKey: tc.recorded,
			Definition: types.ComponentDefinition{MCP: &types.ComponentMCP{URL: "https://mcp.own.test/mcp"}}}}
		comps := runComponents{attached: []attachedComponent{ownMCP("Linear", true)}}
		if refusal := f.srv.ownMCPKeysAsQueued(tc.ctx, comps); refusal != nil {
			t.Fatalf("%s: refused %+v", tc.name, refusal.body)
		}
		if got := mcpServerKeys(comps.attached); !slices.Equal(got, []string{tc.want}) {
			t.Errorf("%s: keys %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestOwnMCPKeyWarnings: a person's own rule naming their server by its plain key is named in one warning with the
// new key; a rule on the new key, a plain key an organisation server of the run holds, and a run recorded before
// the prefix give none.
func TestOwnMCPKeyWarnings(t *testing.T) {
	s := &Server{}
	withRule := func(tool string) createRunRequest {
		req := createRunRequest{}
		req.Tools = harnessTools("claude-code", "codex-cli")
		req.Tools[1].ToolRules = []types.ToolRule{{Tool: tool, Effect: types.ToolDeny}}
		return req
	}
	for _, tc := range []struct {
		name     string
		tool     string
		attached []attachedComponent
		want     []string
	}{
		{"plain key", "mcp__linear__delete_issue", []attachedComponent{ownMCP("Linear", true)}, []string{"linear", "own-linear"}},
		{"as an identifier", "mcp__my_tools__run", []attachedComponent{ownMCP("My Tools", true)}, []string{"my-tools", "own-my-tools"}},
		{"new key", "mcp__own-linear__delete_issue", []attachedComponent{ownMCP("Linear", true)}, nil},
		{"held by the organisation's server", "mcp__linear__delete_issue", []attachedComponent{ownMCP("Linear", true), orgMCP("Linear")}, nil},
		{"recorded before", "mcp__linear__delete_issue", []attachedComponent{ownMCP("Linear", false)}, nil},
	} {
		got := s.ownMCPKeyWarnings(context.Background(), withRule(tc.tool), runComponents{attached: tc.attached})
		if tc.want == nil {
			if len(got) != 0 {
				t.Errorf("%s: warnings %q, want none", tc.name, got)
			}
			continue
		}
		if len(got) != 1 || !strings.Contains(got[0], "mcp__"+tc.want[0]+"__,") || !strings.Contains(got[0], "mcp__"+tc.want[1]+"__<tool>") {
			t.Errorf("%s: warnings %q, want one naming %s and %s", tc.name, got, tc.want[0], tc.want[1])
		}
	}
}

// TestMCPServerKeys_OrgOwnKeySavedBeforeKeepsIt: an organisation server saved before the own-server namespace,
// whose name gives an own- key, keeps that key and claims it first, so a person's server of the same slug on the
// same run takes the suffix.
func TestMCPServerKeys_OrgOwnKeySavedBeforeKeepsIt(t *testing.T) {
	got := mcpServerKeys([]attachedComponent{ownMCP("Linear", true), orgMCP("Own Linear")})
	if !slices.Equal(got, []string{"own-linear-2", "own-linear"}) {
		t.Fatalf("keys %q, want own-linear-2 for the person's and own-linear for the organisation's", got)
	}
}

// orgCatalogStore is a store whose organisation catalogue is listed's rows.
type orgCatalogStore struct {
	store.Store
	listedComponents
}

// failingCatalog answers every listing with an error, so a test sees whether it was read.
type failingCatalog struct{ store.ComponentStore }

func (failingCatalog) ListComponents(context.Context, string) ([]types.Component, error) {
	return nil, errors.New("listed")
}

// TestOwnMCPKeyOrgCollision: an organisation MCP server saved before the own-server namespace, whose name gives an
// own- key, is not attached; a person's server whose key is that key is refused, since the organisation's rules on
// it would apply to theirs. A run that attaches the organisation server too, a person's server with another key, one
// recorded before the namespace, or an organisation component that is no MCP server, passes; a run with no own
// server reads nothing, and a catalogue that cannot be read refuses.
func TestOwnMCPKeyOrgCollision(t *testing.T) {
	def := types.ComponentDefinition{MCP: &types.ComponentMCP{URL: "https://mcp.org.test/mcp"}}
	catalog := []types.Component{{ID: uuid.New(), Name: "Own Linear", Definition: def}, {ID: uuid.New(), Name: "Own Notes"}}
	s := New(Config{Store: orgCatalogStore{listedComponents: listedComponents{rows: catalog}}})
	for _, tc := range []struct {
		name     string
		attached []attachedComponent
		refused  bool
	}{
		{"own server alone", []attachedComponent{orgMCP("Jira"), ownMCP("Linear", true)}, true},
		{"organisation server attached too", []attachedComponent{ownMCP("Linear", true), orgMCP("Own Linear")}, false},
		{"another key", []attachedComponent{ownMCP("Jira", true)}, false},
		{"recorded before", []attachedComponent{ownMCP("Linear", false)}, false},
		{"not an MCP server", []attachedComponent{ownMCP("Notes", true)}, false},
	} {
		got := s.ownMCPKeyOrgCollision(context.Background(), runComponents{attached: tc.attached})
		if !tc.refused {
			if got != nil {
				t.Errorf("%s: refused %+v, want a pass", tc.name, got.refusal)
			}
			continue
		}
		if got == nil || got.refusal == nil || got.refusal.status != http.StatusConflict || got.reason != reasonComponentNameConflict ||
			got.refusal.body.Reason != reasonComponentNameConflict || got.ordinal != 1 || !strings.Contains(got.refusal.body.Error, `"own-linear"`) {
			t.Errorf("%s: %+v, want a 409 %s naming own-linear at ordinal 1", tc.name, got, reasonComponentNameConflict)
		}
	}
	unread := New(Config{Store: struct {
		store.Store
		failingCatalog
	}{}})
	if got := unread.ownMCPKeyOrgCollision(context.Background(), runComponents{attached: []attachedComponent{orgMCP("Own Linear")}}); got != nil {
		t.Errorf("no own server: %+v, want nothing read", got)
	}
	if got := unread.ownMCPKeyOrgCollision(context.Background(), runComponents{attached: []attachedComponent{ownMCP("Linear", true)}}); got == nil || got.refusal == nil {
		t.Error("a catalogue that cannot be read: a pass, want a refusal")
	}
}

// wallsToolRulesStore keeps tool rules as the signed-in person's walls.
type wallsToolRulesStore struct {
	store.Store
	rules []types.ToolRule
}

func (w wallsToolRulesStore) GetPrincipalPref(context.Context, string, string) (json.RawMessage, error) {
	return json.Marshal(types.PersonalWalls{Spec: types.PersonalWallsSpec{ToolRules: &w.rules}})
}

func (wallsToolRulesStore) PutPrincipalPref(context.Context, string, string, json.RawMessage) error {
	return errors.New("unused")
}

// TestOwnMCPKeyWarnings_Walls: a wall of the signed-in person's that names their server by its plain key gives the
// warning, with no rule on the request; a wall on the new key gives none.
func TestOwnMCPKeyWarnings_Walls(t *testing.T) {
	ctx := context.WithValue(context.Background(), oidcHumanCtxKey{}, "alice@example.com")
	comps := runComponents{attached: []attachedComponent{ownMCP("Linear", true)}}
	for tool, want := range map[string]int{"mcp__linear__delete_issue": 1, "mcp__own-linear__delete_issue": 0} {
		s := &Server{}
		s.cfg.Store = wallsToolRulesStore{rules: []types.ToolRule{{Tool: tool, Effect: types.ToolDeny}}}
		got := s.ownMCPKeyWarnings(ctx, createRunRequest{}, comps)
		if len(got) != want || want == 1 && !strings.Contains(got[0], "mcp__own-linear__<tool>") {
			t.Errorf("wall on %s: warnings %q, want %d", tool, got, want)
		}
	}
}
