// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Integration test for LocalMCPUsage. Guarded by WARDYN_TEST_PG; the database is
// the test's own, so the counts are absolute.
package store_test

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPG_LocalMCPUsage: only a server that starts from a command counts, whether a
// template holds it inline or through a saved component; templates of every scope
// count, at their current revision, but only the organisation's are named,
// alphabetically and at most three; the organisation's and people's components
// are counted apart.
func TestPG_LocalMCPUsage(t *testing.T) {
	st, _ := templatesPG(t)
	ctx := context.Background()

	local := types.ComponentDefinition{MCP: &types.ComponentMCP{Transport: types.ComponentMCPTransportStdio, Launch: &types.ComponentMCPLaunch{Command: "npx"}}}
	remote := types.ComponentDefinition{Hosts: []string{"mcp.example.com"}, MCP: &types.ComponentMCP{Transport: types.ComponentMCPTransportHTTP, URL: "https://mcp.example.com/mcp"}}
	component := func(owner, name string, def types.ComponentDefinition) types.Component {
		t.Helper()
		c, err := st.CreateComponent(ctx, types.Component{ID: uuid.New(), Owner: owner, Name: name, Definition: def, CreatedBy: "admin"})
		if err != nil {
			t.Fatalf("create component %q: %v", name, err)
		}
		return c
	}
	orgLocal, orgRemote := component("", "org local", local), component("", "org remote", remote)
	component("", "org plain", types.ComponentDefinition{Hosts: []string{"api.example.com"}})
	component("alice", "alice local", local)
	component("bob", "bob local", local)
	component("bob", "bob remote", remote)

	org := types.TemplateOwner{Scope: types.TemplateScopeOrg}
	template := func(owner types.TemplateOwner, name string, document any) types.RunTemplate {
		t.Helper()
		raw, err := json.Marshal(document)
		if err != nil {
			t.Fatal(err)
		}
		tpl, err := st.CreateTemplate(ctx, types.RunTemplate{ID: uuid.New(), Owner: owner, Kind: types.TemplateKindTemplate, Name: name, Document: raw, CreatedBy: "admin"}, nil)
		if err != nil {
			t.Fatalf("create template %q: %v", name, err)
		}
		return tpl
	}
	doc := func(refs ...types.ComponentRef) map[string]any {
		return map[string]any{"intent": map[string]any{"components": refs}}
	}
	inlineLocal := types.ComponentRef{Inline: &local, Name: "inline"}
	template(org, "Weekly notes", doc(inlineLocal))
	template(org, "Alpha", doc(types.ComponentRef{Inline: &remote}, inlineLocal))
	template(org, "docs refresh", doc(types.ComponentRef{ID: &orgLocal.ID}))
	template(org, "Nightly triage", doc(inlineLocal, types.ComponentRef{ID: &orgLocal.ID}))
	template(org, "remote only", doc(types.ComponentRef{ID: &orgRemote.ID}, types.ComponentRef{Inline: &remote}))
	template(org, "no components", map[string]any{"intent": map[string]any{"name": "x"}})
	template(org, "odd shape", map[string]any{"intent": map[string]any{"components": "none"}})
	// A person's template is counted and never named.
	template(types.TemplateOwner{Scope: types.TemplateScopePerson, Person: "alice"}, "AAA alice's own", doc(inlineLocal))
	template(types.TemplateOwner{Scope: types.TemplateScopePerson, Person: "alice"}, "alice's remote", doc(types.ComponentRef{Inline: &remote}))
	// A template whose current revision dropped the server no longer counts.
	dropped := template(org, "Dropped", doc(inlineLocal))
	dropped.Document, dropped.UpdatedBy = json.RawMessage(`{"intent":{"components":[]}}`), "admin"
	if _, err := st.UpdateTemplate(ctx, dropped, 1, nil); err != nil {
		t.Fatalf("update template: %v", err)
	}

	got, err := st.LocalMCPUsage(ctx)
	if err != nil {
		t.Fatalf("LocalMCPUsage: %v", err)
	}
	want := types.LocalMCPUsage{
		Templates:          types.LocalMCPUsageTemplates{Count: 5, Names: []string{"Alpha", "docs refresh", "Nightly triage"}},
		OrgComponents:      1,
		PersonalComponents: 2,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("LocalMCPUsage = %+v, want %+v", got, want)
	}
}

// TestPG_LocalMCPUsage_Empty: nothing held answers zeros and an empty, not null, name list.
func TestPG_LocalMCPUsage_Empty(t *testing.T) {
	st, _ := templatesPG(t)
	got, err := st.LocalMCPUsage(context.Background())
	if err != nil {
		t.Fatalf("LocalMCPUsage: %v", err)
	}
	if got.Templates.Count != 0 || got.Templates.Names == nil || len(got.Templates.Names) != 0 || got.OrgComponents != 0 || got.PersonalComponents != 0 {
		t.Fatalf("LocalMCPUsage = %+v, want zeros and an empty name list", got)
	}
}
