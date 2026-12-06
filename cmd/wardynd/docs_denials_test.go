// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// proxySettingConst is one ProxySetting* constant in internal/runnerwire/payload.go: a name a runner may be asked
// for that its older release cannot carry. A create that sets one the runner does not name is refused with
// runner_proxy_setting_unsupported, and the refusal's sentence names the setting, so the operations page must list it.
var proxySettingConst = regexp.MustCompile(`(ProxySetting\w+)\s*=\s*"([a-z0-9_]+)"`)

// denialsExemptSettings are the payload.go setting names the page need not list: a name is exempt only if it is never
// written to a stored or a served denial payload. There are none today: every ProxySetting* constant is an element of
// runnerwire.ProxySettings, which remote.CheckProxySettings walks, or is local_model_relay, which that function refuses
// by name; its refusal sentence names the setting. TestDenialsEverySettingIsRefusedByName checks the source for that.
var denialsExemptSettings = map[string]string{}

// settingsBullet is the page's own list: the sentence that begins "The settings are" in the
// runner_proxy_setting_unsupported bullet, up to its link to payload.go.
func settingsBullet(t *testing.T, page string) string {
	t.Helper()
	i := strings.Index(page, "`runner_proxy_setting_unsupported` is that row's")
	if i < 0 {
		t.Fatal("docs/operations/denials.md has no runner_proxy_setting_unsupported bullet")
	}
	rest := page[i:]
	j := strings.Index(rest, "The settings are")
	k := strings.Index(rest, "([`payload.go`]")
	if j < 0 || k < j {
		t.Fatal("the runner_proxy_setting_unsupported bullet has no \"The settings are ... ([`payload.go`]\" list")
	}
	return rest[j:k]
}

func payloadSettings(t *testing.T) map[string]string {
	t.Helper()
	found := map[string]string{} // value -> constant name
	for _, m := range proxySettingConst.FindAllStringSubmatch(readRepo(t, "internal/runnerwire/payload.go"), -1) {
		found[m[2]] = m[1]
	}
	if len(found) == 0 {
		t.Fatal("internal/runnerwire/payload.go names no ProxySetting constants: the pattern is stale")
	}
	return found
}

// TestDenialsPayloadSettingsListed: every setting name in payload.go is on the denials page, and every name the page
// lists is a constant, so neither side can drift from the other (a stale `aws_sigv4`-style row fails the second half).
func TestDenialsPayloadSettingsListed(t *testing.T) {
	listed := map[string]bool{}
	for _, m := range regexp.MustCompile("`([a-z0-9_]+)`").FindAllStringSubmatch(settingsBullet(t, readRepo(t, "docs/operations/denials.md")), -1) {
		listed[m[1]] = true
	}
	consts := payloadSettings(t)
	var names []string
	for v := range consts {
		names = append(names, v)
	}
	sort.Strings(names)
	for _, v := range names {
		if _, exempt := denialsExemptSettings[v]; !exempt && !listed[v] {
			t.Errorf("docs/operations/denials.md does not list the proxy setting %q (%s in internal/runnerwire/payload.go)", v, consts[v])
		}
	}
	for v := range listed {
		if _, ok := consts[v]; !ok {
			t.Errorf("docs/operations/denials.md lists %q, which is no ProxySetting constant in internal/runnerwire/payload.go", v)
		}
	}
}

// TestDenialsEverySettingIsRefusedByName: every constant is an element of the ProxySettings composite literal in
// runnerwire/proxy_settings.go (the list CheckProxySettings walks), or is local_model_relay, which
// remote.CheckProxySettings refuses by name in its own branch. This reads the source and proves a setting is listed
// or named in a refusal, not that production can reach it: a constant in neither place fails the test, so it needs
// an explicit entry in denialsExemptSettings with a reason.
func TestDenialsEverySettingIsRefusedByName(t *testing.T) {
	fset := token.NewFileSet()
	parse := func(rel string) *ast.File {
		t.Helper()
		f, err := parser.ParseFile(fset, rel, readRepo(t, rel), 0)
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}
		return f
	}
	inList := map[string]bool{}
	ast.Inspect(parse("internal/runnerwire/proxy_settings.go"), func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok || len(vs.Names) != 1 || vs.Names[0].Name != "ProxySettings" || len(vs.Values) != 1 {
			return true
		}
		if lit, ok := vs.Values[0].(*ast.CompositeLit); ok {
			for _, e := range lit.Elts {
				if id, ok := e.(*ast.Ident); ok {
					inList[id.Name] = true
				}
			}
		}
		return false
	})
	if len(inList) == 0 {
		t.Fatal("internal/runnerwire/proxy_settings.go has no ProxySettings composite literal of identifiers: the test is stale")
	}
	// The named refusal: an if whose condition references ProxySettingLocalModelRelay and whose body returns an error
	// that carries that same setting in its Setting field (a nil or another setting does not count).
	isRelay := func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		return ok && sel.Sel.Name == "ProxySettingLocalModelRelay"
	}
	refs := func(root ast.Node) bool {
		found := false
		ast.Inspect(root, func(n ast.Node) bool {
			found = found || isRelay(n)
			return !found
		})
		return found
	}
	namedByRefusal := false
	ast.Inspect(parse("internal/runner/remote/substrate.go"), func(n ast.Node) bool {
		stmt, ok := n.(*ast.IfStmt)
		if !ok || !refs(stmt.Cond) {
			return true
		}
		for _, st := range stmt.Body.List {
			ret, ok := st.(*ast.ReturnStmt)
			if !ok {
				continue
			}
			for _, res := range ret.Results {
				ast.Inspect(res, func(m ast.Node) bool {
					if kv, ok := m.(*ast.KeyValueExpr); ok {
						if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "Setting" && isRelay(kv.Value) {
							namedByRefusal = true
						}
					}
					return true
				})
			}
		}
		return true
	})
	for v, name := range payloadSettings(t) {
		if _, exempt := denialsExemptSettings[v]; exempt || inList[name] {
			continue
		}
		if name == "ProxySettingLocalModelRelay" && namedByRefusal {
			continue
		}
		t.Errorf("%s (%q) is not in runnerwire.ProxySettings and no refusal in internal/runner/remote/substrate.go returns an error naming it: exempt it in denialsExemptSettings with a reason, or add it", name, v)
	}
}
