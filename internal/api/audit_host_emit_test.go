// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

const hostMountSource = "/srv/nfs/team"

// hostReadAs serves evs through GET /audit to a session of role and returns each row's data by action.
func hostReadAs(t *testing.T, evs []types.AuditEvent, role string) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, ev := range hostAuditRows(t, hostAuditServer(t, evs), "/api/v1/audit", ssoSession(t, "sub-"+role, role+"@corp.example", role)) {
		got[ev.Action] = string(ev.Data)
	}
	return got
}

func hostRedactedFields(t *testing.T, data string) []string {
	t.Helper()
	var d struct {
		Redacted []string `json:"redacted_fields"`
	}
	if err := json.Unmarshal([]byte(data), &d); err != nil {
		t.Fatalf("decode %s: %v", data, err)
	}
	return d.Redacted
}

// hostMountStore onboards hostMountSource as a local directory, so a spec may mount it.
type hostMountStore struct{ unsupportedRunStore }

func (hostMountStore) ListWorkspaces(context.Context) ([]types.Workspace, error) {
	return []types.Workspace{{ID: uuid.New(), Name: "team", Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: hostMountSource}}}}, nil
}

// The policy writes and a preset write, as their handlers really record them, each carrying a workspace mount:
// a security_admin reads every mount source as <redacted> with the path of each named in redacted_fields,
// and a super admin reads the host path as recorded.
func TestAuditHostDetail_PolicyAndPresetWritesWithoutMountSources(t *testing.T) {
	h := newHarness(t)
	srv := New(baseTestConfig(h, hostMountStore{unsupportedRunStore{Store: &memPolicyStore{rows: map[uuid.UUID]types.RunPolicy{}}}}))
	spec := func(target string) string {
		return `{"min_confinement_class":"CC2","workspace_mounts":[{"source":"` + hostMountSource + `","target":"` + target + `"}]}`
	}
	w := do(t, srv, http.MethodPost, "/api/v1/policies", adminToken, `{"name":"prod","spec":`+spec("/workspace/a")+`}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body.String())
	}
	var created types.RunPolicy
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if w := do(t, srv, http.MethodPut, "/api/v1/policies/"+created.ID.String(), adminToken, policyPut("prod", created.UpdatedAt, spec("/workspace/b"))); w.Code != http.StatusOK {
		t.Fatalf("update = %d %s", w.Code, w.Body.String())
	}
	if w := do(t, srv, http.MethodDelete, "/api/v1/policies/"+created.ID.String(), adminToken, ""); w.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", w.Code, w.Body.String())
	}
	ph := newHarness(t)
	pcfg := baseTestConfig(ph, hostMountStore{unsupportedRunStore{Store: &memPresetStore{utype: []types.UserType{{ID: "contractor", Name: "Contractor"}}}}})
	pcfg.OIDC = &oidc.Authenticator{}
	f := memPresetFixture{srv: New(pcfg), audit: ph.audit}
	mount := []types.WorkspaceMount{{Source: hostMountSource, Target: "/workspace/c"}}
	req := client.PresetRequest{UserTypes: []string{"contractor"}, Request: client.CreateRunRequest{Agent: "claude-code", Repo: "acme/widgets",
		InlinePolicy: &types.RunPolicySpec{MinConfinementClass: types.CC2, WorkspaceMounts: mount}}}
	if w := f.put(t, "widgets", req); w.Code != http.StatusCreated {
		t.Fatalf("preset create = %d %s", w.Code, w.Body.String())
	}
	req.Request.InlinePolicy.WorkspaceMounts = append(mount, types.WorkspaceMount{Source: hostMountSource, Target: "/workspace/d"})
	if w := f.put(t, "widgets", req); w.Code != http.StatusOK {
		t.Fatalf("preset update = %d %s", w.Code, w.Body.String())
	}

	var evs []types.AuditEvent
	for _, action := range []string{"policy.create", "policy.update", "policy.delete"} {
		evs = append(evs, lastAuditEvent(t, h.audit.snapshot(), action))
	}
	for _, action := range []string{"preset.create", "preset.update"} {
		evs = append(evs, lastAuditEvent(t, f.audit.snapshot(), action))
	}
	for _, ev := range evs {
		if !strings.Contains(string(ev.Data), hostMountSource) {
			t.Fatalf("%s recorded %s, want the mount source in the stored row", ev.Action, ev.Data)
		}
	}
	want := map[string][]string{
		"policy.create": {"after.workspace_mounts.source"},
		"policy.update": {"after.spec.workspace_mounts.source", "before.spec.workspace_mounts.source"},
		"policy.delete": {"before.workspace_mounts.source"},
		"preset.create": {"request.inline_policy.workspace_mounts.source"},
		"preset.update": {"request.inline_policy.workspace_mounts.source"},
	}
	sec := hostReadAs(t, evs, oidc.RoleSecurityAdmin)
	for action, fields := range want {
		data := sec[action]
		if strings.Contains(data, hostMountSource) || !strings.Contains(data, `"source":`+string(mustJSON("<redacted>"))) {
			t.Errorf("security_admin read %s data %s, want every mount source <redacted>", action, data)
		}
		if got := hostRedactedFields(t, data); !slices.Equal(got, fields) {
			t.Errorf("security_admin read %s redacted_fields %v, want %v", action, got, fields)
		}
	}
	for action, data := range hostReadAs(t, evs, oidc.RoleAdmin) {
		if !strings.Contains(data, hostMountSource) || strings.Contains(data, auditRedactedFieldsKey) {
			t.Errorf("super admin read %s data %s, want it as recorded", action, data)
		}
	}
}

// A preset's policy_overlay names workspace_mounts too; its sources are blanked on the same path.
func TestAuditHostDetail_PresetOverlayWithoutMountSources(t *testing.T) {
	data := mustJSON(map[string]any{"version": 1, "user_types": []string{"contractor"}, "request": map[string]any{
		"agent": "claude-code", "policy_overlay": map[string]any{"workspace_mounts": []types.WorkspaceMount{{Source: hostMountSource, Target: "/w"}}},
	}})
	got, ok := hostViewOf("preset.update", data)
	if !ok || strings.Contains(string(got), hostMountSource) {
		t.Fatalf("preset.update overlay served %s (%v), want the mount source withheld", got, ok)
	}
	if fields := hostRedactedFields(t, string(got)); !slices.Equal(fields, []string{"request.policy_overlay.workspace_mounts.source"}) {
		t.Errorf("redacted_fields = %v, want [request.policy_overlay.workspace_mounts.source]", fields)
	}
}

// A site_config.write as PUT /site-config records it: a security_admin reads it without the logo path, the
// internal hosts, the upstream proxy URL or the redirects and their targets, and keeps the counts.
func TestAuditHostDetail_SiteConfigWriteWithoutTopology(t *testing.T) {
	srv, audit := newSiteConfigHarness(t, &fakeSiteConfigStore{})
	body := `{
		"upstream_proxy_url": "http://proxy.corp.internal:3128",
		"egress_redirects": [
			{"from": "https://proxy.golang.org/", "to": "https://artifactory.corp.internal/api/go/go-remote/", "ecosystem": "go", "go_checksum_db_off": true}
		],
		"internal_hosts": [{"host_suffix": "corp.internal"}],
		"scm_hosts": ["dev.azure.com"]
	}`
	if w := do(t, srv, http.MethodPut, "/api/v1/site-config", adminToken, body); w.Code != http.StatusOK {
		t.Fatalf("PUT /site-config = %d %s", w.Code, w.Body.String())
	}
	ev := lastAuditEvent(t, audit.snapshot(), "site_config.write")
	if !strings.Contains(string(ev.Data), "corp.internal") {
		t.Fatalf("site_config.write recorded %s, want the topology in the stored row", ev.Data)
	}
	data := hostReadAs(t, []types.AuditEvent{ev}, oidc.RoleSecurityAdmin)["site_config.write"]
	if strings.Contains(data, "corp.internal") {
		t.Errorf("security_admin read site_config.write %s, want no internal host, proxy or redirect target", data)
	}
	var d map[string]json.RawMessage
	if err := json.Unmarshal([]byte(data), &d); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"egress_redirects_count", "internal_hosts_count", "scm_hosts_count", "upstream_proxy_configured"} {
		if _, ok := d[k]; !ok {
			t.Errorf("security_admin read site_config.write without %s, want it kept", k)
		}
	}
	want := []string{"egress_redirects", "go_checksum_db_off", "internal_hosts", "upstream_proxy_url"}
	if got := hostRedactedFields(t, data); !slices.Equal(got, want) {
		t.Errorf("redacted_fields = %v, want %v", got, want)
	}
}

// run.policy.resolve's data is the spec itself (effectivePolicyDatum embeds it), so its mounts sit at the top.
func TestAuditHostDetail_PolicyResolveMountsAtTheTop(t *testing.T) {
	var d struct {
		Mounts []types.WorkspaceMount `json:"workspace_mounts"`
	}
	raw := mustJSON(effectivePolicyDatum{RunPolicySpec: types.RunPolicySpec{WorkspaceMounts: []types.WorkspaceMount{{Source: hostMountSource}}}})
	if err := json.Unmarshal(raw, &d); err != nil || len(d.Mounts) != 1 || d.Mounts[0].Source != hostMountSource {
		t.Fatalf("run.policy.resolve data %s, want workspace_mounts at the top (auditHostViews mounts path {})", raw)
	}
	if m := auditHostViews["run.policy.resolve"].mounts; len(m) != 1 || len(m[0]) != 0 {
		t.Errorf("run.policy.resolve mounts = %v, want the top of data", auditHostViews["run.policy.resolve"].mounts)
	}
}

// auditEmitFiles are the sources TestAuditHostViewsMatchTheirEmits reads emits from: this package and the
// maintenance-mode audit of cmd/wardynd (the recovery rehearsal) and the otlp sink's resource row.
var auditEmitFiles = []string{"*.go", "../../cmd/wardynd/recovery_rehearse.go", "../../cmd/wardynd/audit_sink_resource.go"}

// TestAuditHostViewsMatchTheirEmits reads every emit of each auditHostViews action from source and fails
// when the keys it records are not the action's documented fields, or a key a view allows or withholds is
// never recorded. The census reads the doc, so this is what keeps a key added to an emit from going unseen.
// run.policy.resolve is the whole spec (TestAuditHostDetail_PolicyResolveMountsAtTheTop).
func TestAuditHostViewsMatchTheirEmits(t *testing.T) {
	emitted := auditEmittedKeys(t)
	rows := auditDocFields(t, readAuditActionsDoc(t))
	// drive.write's data has a builder, so its keys are also read from a real emit with every branch taken.
	var real []string
	for k := range driveWriteAuditData(types.UserDrive{Name: "n", Team: true}, driveRehome{confirmed: true}) {
		real = append(real, k)
	}
	slices.Sort(real)
	if doc := auditDocTopFields(rows["drive.write"]); !slices.Equal(real, doc) {
		t.Errorf("audit action \"drive.write\" emits keys %v but docs/AUDIT-ACTIONS.md documents %v", real, doc)
	}
	for action, view := range auditHostViews {
		if action == "run.policy.resolve" {
			continue
		}
		keys, ok := emitted[action]
		if !ok {
			t.Errorf("auditHostViews names %q, which no emit in %v records", action, auditEmitFiles)
			continue
		}
		// The key route's secret_write fields come from a builder the source reader does not follow, so they are
		// read from a real call.
		if action == "model_provider.service_grant.secret_write" {
			for k := range serviceGrantKeyWriteAudit("k", "ES256", "x", time.Time{}) {
				if !slices.Contains(keys, k) {
					keys = append(keys, k)
				}
			}
		}
		doc := auditDocTopFields(rows[action])
		slices.Sort(keys)
		if !slices.Equal(keys, doc) {
			t.Errorf("audit action %q records keys %v but docs/AUDIT-ACTIONS.md documents %v", action, keys, doc)
		}
		for _, k := range append(slices.Clone(view.allow), view.withhold...) {
			if !slices.Contains(keys, k) {
				t.Errorf("auditHostViews %q names %q, which its emits never record", action, k)
			}
		}
		for _, path := range view.mounts {
			if len(path) > 0 && !slices.Contains(keys, path[0]) {
				t.Errorf("auditHostViews %q blanks mounts under %q, which its emits never record", action, path[0])
			}
		}
	}
}

// TestPolicyResolveHostShapedKeysAreClassified: run.policy.resolve is the whole policy snapshot, so the census (which
// reads the docs cell) and the key comparison above (which skips it) never see its keys. Every host-shaped key its
// emits record is withheld by its view or reviewed with a reason.
func TestPolicyResolveHostShapedKeysAreClassified(t *testing.T) {
	const action = "run.policy.resolve"
	keys := auditEmittedKeys(t)[action]
	if len(keys) < 30 {
		t.Fatalf("%s emits %d keys %v; the scan no longer reads the snapshot's embedded fields", action, len(keys), keys)
	}
	view, keep := auditHostViews[action], auditHostReviewed[action]
	for _, k := range keys {
		if auditHostShaped(k) && !view.withholds(k) && !slices.Contains(keep.keys, k) {
			t.Errorf("%s records host-shaped key %q that is neither withheld (auditHostViews) nor reviewed (auditHostReviewed, with why)", action, k)
		}
	}
	for _, k := range keep.keys {
		if k != "request" && !slices.Contains(keys, k) {
			t.Errorf("auditHostReviewed %q names %q, which its emits never record", action, k)
		}
	}
}

var auditDocParen = regexp.MustCompile(`\([^()]*\)`)

// auditDocTopFields is the field names a doc cell lists outside any parenthesis, sorted.
func auditDocTopFields(cell string) []string {
	for prev := ""; prev != cell; {
		prev, cell = cell, auditDocParen.ReplaceAllString(cell, "")
	}
	var out []string
	for _, m := range auditDocBacktick.FindAllStringSubmatch(cell, -1) {
		if auditHostFieldName.MatchString(m[1]) && !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	slices.Sort(out)
	return out
}

// The self-test of structJSONKeys: structJSONSelfTest is source of every field form the scan reads, and
// structJSONSelfTestRow the same struct as a real type, so the keys the scan reads can be held to what encoding/json
// writes for it. "~" stands for a backquote in the source.
const structJSONSelfTest = `
package p

import "github.com/cjohnstoniv/wardyn/internal/types"

type selfTestFlat struct{ Flat string }
type selfTestPtr struct{ Ptr string ~json:"ptr"~ }
type selfTestWrapped struct{ Inside string ~json:"inside"~ }
type selfTestSkipped struct{ Skipped string }

type row struct {
	Tagged   string ~json:"tagged"~
	Untagged string
	OmitOnly string ~json:",omitempty"~
	Named    string ~json:"named,omitempty"~
	Dash     string ~json:"-"~
	hidden   string ~json:"hidden"~
	plain    string
	A, B     string
	selfTestFlat
	*selfTestPtr
	selfTestWrapped ~json:"wrapped"~
	selfTestSkipped ~json:"-"~
	types.LocalFolderWallLayer
}
`

type (
	selfTestFlat struct{ Flat string }
	selfTestPtr  struct {
		Ptr string `json:"ptr"`
	}
	selfTestWrapped struct {
		Inside string `json:"inside"`
	}
	selfTestSkipped struct{ Skipped string }
)

type structJSONSelfTestRow struct {
	Tagged   string `json:"tagged"`
	Untagged string
	OmitOnly string `json:",omitempty"`
	Named    string `json:"named,omitempty"`
	Dash     string `json:"-"`
	//lint:ignore U1000 unexported: encoding/json skips it, tagged or not (vet refuses the tag on a real field)
	hidden string //nolint:unused // see above
	//lint:ignore U1000 likewise
	plain string //nolint:unused // see above
	A, B  string
	selfTestFlat
	*selfTestPtr
	selfTestWrapped `json:"wrapped"`
	selfTestSkipped `json:"-"`
	types.LocalFolderWallLayer
}

// selfTestSource is code parsed as a scanned file, and keysOfDecl the keys structJSONKeys reads for its struct name.
func selfTestSource(t *testing.T, code string) auditEmitSource {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "p.go", strings.ReplaceAll(code, "~", "`"), 0)
	if err != nil {
		t.Fatal(err)
	}
	src := auditEmitSource{structs: map[string]structDecl{}, pkgs: map[string]map[string]structDecl{}, problems: new([]string)}
	collectStructs(f, "", src.structs)
	return src
}

func (src auditEmitSource) keysOfDecl(name string) ([]string, string) {
	return src.structJSONKeys(src.structs[name], map[*ast.StructType]bool{})
}

// TestStructJSONKeysMirrorsEncodingJSON holds structJSONKeys to the keys encoding/json writes: a tag's name, else the
// Go name (an untagged field, or a tag of options only), nothing for "-" or an unexported field; an embedded struct
// of the package or of another package of the module is flattened, one with a tag name is one key, and an embedded
// type it cannot read as a struct of this module (or one that embeds itself) is refused.
func TestStructJSONKeysMirrorsEncodingJSON(t *testing.T) {
	src := selfTestSource(t, structJSONSelfTest)
	got, problem := src.keysOfDecl("row")
	if problem != "" {
		t.Fatalf("the self-test struct is refused: %s", problem)
	}
	b, err := json.Marshal(structJSONSelfTestRow{selfTestPtr: &selfTestPtr{}})
	if err != nil {
		t.Fatal(err)
	}
	var written map[string]json.RawMessage
	if err := json.Unmarshal(b, &written); err != nil {
		t.Fatal(err)
	}
	// Named is omitempty and empty, so the written row lacks it, and so do the other omitempty keys of the embedded
	// layer; the scan still reads them, as the row can write them.
	want := []string{"tagged", "Untagged", "OmitOnly", "named", "A", "B", "Flat", "ptr", "wrapped", "layer", "name", "locked"}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("structJSONKeys = %v, want %v", got, want)
	}
	for k := range written {
		if !slices.Contains(got, k) {
			t.Errorf("encoding/json writes %q, which structJSONKeys missed", k)
		}
	}
	for _, k := range []string{"hidden", "plain", "Dash", "-", "Skipped", "Inside", "Ptr", "selfTestFlat"} {
		if slices.Contains(got, k) {
			t.Errorf("structJSONKeys reads %q, which encoding/json never writes", k)
		}
	}
	for name, code := range map[string]string{
		"a type of another module":        `import "time"; type row struct{ time.Time }`,
		"a type the source does not hold": `type row struct{ error }`,
		"a type that is not a struct":     `type word string; type row struct{ word }`,
		"a type of a package not named":   `type row struct{ other.Thing }`,
		"a struct that embeds itself":     `type row struct{ *row }`,
		"a key written twice":             "type row struct{ A string ~json:\"k\"~; B string ~json:\"k\"~ }",
	} {
		if keys, problem := selfTestSource(t, "package p\n"+code).keysOfDecl("row"); problem == "" {
			t.Errorf("%s: structJSONKeys read %v; it must refuse", name, keys)
		}
	}
}

// auditEmitSource is the parsed emit sources: every function and method, every plain function by name (the
// callees followed), every string constant, and the json key names of every struct type (a row built from a
// marshalled struct, as audit.sink_resource.set is).
type auditEmitSource struct {
	decls   []*ast.FuncDecl
	funcs   map[string]*ast.FuncDecl
	consts  map[string]string
	structs map[string]structDecl
	// pkgs are the structs of the module packages the embedded fields name, by import path, read on first use; nil
	// for a path that is not under the module.
	pkgs map[string]map[string]structDecl
	// problems are the marshalled structs whose keys the scan cannot read; the scan fails on each.
	problems *[]string
}

func auditEmittedKeys(t *testing.T) map[string][]string {
	t.Helper()
	src := auditEmitSource{funcs: map[string]*ast.FuncDecl{}, consts: map[string]string{}, structs: map[string]structDecl{}, pkgs: map[string]map[string]structDecl{}, problems: new([]string)}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, pat := range auditEmitFiles {
		paths, err := filepath.Glob(pat)
		if err != nil || len(paths) == 0 {
			t.Fatalf("glob %s: %v (%d files)", pat, err, len(paths))
		}
		for _, p := range paths {
			if strings.HasSuffix(p, "_test.go") {
				continue
			}
			b, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			f, err := parser.ParseFile(fset, p, b, 0)
			if err != nil {
				t.Fatal(err)
			}
			files = append(files, f)
		}
	}
	for _, f := range files {
		collectStructs(f, "", src.structs)
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				src.decls = append(src.decls, d)
				if d.Recv == nil {
					src.funcs[d.Name.Name] = d
				}
			case *ast.GenDecl:
				if d.Tok == token.TYPE {
					continue // collected below, with the file's imports
				}
				if d.Tok != token.CONST {
					continue
				}
				for _, spec := range d.Specs {
					vs := spec.(*ast.ValueSpec)
					for i, n := range vs.Names {
						if i < len(vs.Values) {
							if s, ok := stringLit(vs.Values[i]); ok {
								src.consts[n.Name] = s
							}
						}
					}
				}
			}
		}
	}
	out := map[string][]string{}
	record := func(a string, keys []string) {
		for _, k := range keys {
			if !slices.Contains(out[a], k) {
				out[a] = append(out[a], k)
			}
		}
	}
	for _, fn := range src.decls {
		if fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			args, data, ok := auditEmitParts(n)
			if !ok {
				return true
			}
			before := len(*src.problems)
			keys := src.keysOf(fn, data, 0)
			actions, passed := src.actionsOf(fn, args), src.passedActions(fn, args)
			if len(actions) == 0 && len(passed) == 0 {
				*src.problems = (*src.problems)[:before] // an emit of no auditHostViews action: its struct is not ours to read
			}
			for _, a := range actions {
				record(a, keys)
			}
			for a, extra := range passed {
				record(a, append(slices.Clone(keys), extra...))
			}
			return true
		})
	}
	for _, p := range *src.problems {
		t.Error(p)
	}
	return out
}

// auditEmitParts is an emit's action arguments and its data: an auditEvent or recordMaintenanceAudit call's
// arguments and last one, or a types.AuditEvent literal's Action and Data (a row with a fixed id and time).
func auditEmitParts(n ast.Node) ([]ast.Expr, ast.Expr, bool) {
	switch n := n.(type) {
	case *ast.CallExpr:
		if len(n.Args) > 0 && isAuditEmit(n) {
			return n.Args, n.Args[len(n.Args)-1], true
		}
	case *ast.CompositeLit:
		if sel, ok := n.Type.(*ast.SelectorExpr); !ok || sel.Sel.Name != "AuditEvent" || !isIdent(sel.X, "types") {
			return nil, nil, false
		}
		var action, data ast.Expr
		for _, el := range n.Elts {
			kv, ok := el.(*ast.KeyValueExpr)
			switch {
			case ok && isIdent(kv.Key, "Action"):
				action = kv.Value
			case ok && isIdent(kv.Key, "Data"):
				data = kv.Value
			}
		}
		if action != nil && data != nil {
			return []ast.Expr{action}, data, true
		}
	}
	return nil, nil, false
}

// passedActions is, for an emit whose action is a parameter of fn, each auditHostViews action a call of fn
// passes in it, with the keys of every argument fn ranges over into its data (a helper's caller-supplied fields).
func (src auditEmitSource) passedActions(fn *ast.FuncDecl, args []ast.Expr) map[string][]string {
	var params []string
	for _, f := range fn.Type.Params.List {
		for _, pn := range f.Names {
			params = append(params, pn.Name)
		}
	}
	paramAt := func(e ast.Expr) int {
		if id, ok := e.(*ast.Ident); ok {
			return slices.Index(params, id.Name)
		}
		return -1
	}
	var at, ranged []int
	for _, a := range args {
		if i := paramAt(a); i >= 0 {
			at = append(at, i)
		}
	}
	if len(at) == 0 {
		return nil
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if r, ok := n.(*ast.RangeStmt); ok {
			if i := paramAt(r.X); i >= 0 {
				ranged = append(ranged, i)
			}
		}
		return true
	})
	out := map[string][]string{}
	for _, caller := range src.decls {
		if caller.Body == nil {
			continue
		}
		ast.Inspect(caller.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != len(params) || auditCalleeName(call) != fn.Name.Name {
				return true
			}
			for _, i := range at {
				for _, a := range src.actionsOf(caller, call.Args[i:i+1]) {
					keys := out[a]
					for _, r := range ranged {
						keys = append(keys, src.keysOf(caller, call.Args[r], 1)...)
					}
					out[a] = keys
				}
			}
			return true
		})
	}
	return out
}

// auditCalleeName is the name a call calls: a method's or a plain function's.
func auditCalleeName(call *ast.CallExpr) string {
	switch f := call.Fun.(type) {
	case *ast.SelectorExpr:
		return f.Sel.Name
	case *ast.Ident:
		return f.Name
	}
	return ""
}

func isAuditEmit(call *ast.CallExpr) bool {
	switch f := call.Fun.(type) {
	case *ast.SelectorExpr:
		return f.Sel.Name == "auditEvent"
	case *ast.Ident:
		return f.Name == "recordMaintenanceAudit"
	}
	return false
}

func stringLit(e ast.Expr) (string, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	return s, err == nil
}

// actionsOf is every auditHostViews action an emit's arguments name: a literal, a constant, or a local
// variable assigned literals in fn.
func (src auditEmitSource) actionsOf(fn *ast.FuncDecl, args []ast.Expr) []string {
	var out []string
	add := func(s string) {
		if _, ok := auditHostViews[s]; ok && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	for _, a := range args {
		if s, ok := stringLit(a); ok {
			add(s)
		}
		id, ok := a.(*ast.Ident)
		if !ok {
			continue
		}
		if s, ok := src.consts[id.Name]; ok {
			add(s)
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if as, ok := n.(*ast.AssignStmt); ok {
				for i, l := range as.Lhs {
					if li, ok := l.(*ast.Ident); ok && li.Name == id.Name && i < len(as.Rhs) {
						if s, ok := stringLit(as.Rhs[i]); ok {
							add(s)
						}
					}
				}
			}
			return true
		})
	}
	return out
}

// auditModulePath is the module's import path prefix: a type of a package under it is read from the repo.
const auditModulePath = "github.com/cjohnstoniv/wardyn/"

// structDecl is a struct type's source and what to resolve names inside it against: the imports of the file that
// declares it, and its package ("" for the scanned sources, else an import path under the module).
type structDecl struct {
	st      *ast.StructType
	imports map[string]string
	pkg     string
}

// collectStructs adds each struct type f declares to into, with f's imports (local name to path).
func collectStructs(f *ast.File, pkg string, into map[string]structDecl) {
	imports := map[string]string{}
	for _, im := range f.Imports {
		p, err := strconv.Unquote(im.Path.Value)
		if err != nil {
			continue
		}
		name := p[strings.LastIndex(p, "/")+1:]
		if im.Name != nil {
			name = im.Name.Name
		}
		imports[name] = p
	}
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			if ts, ok := spec.(*ast.TypeSpec); ok {
				if st, ok := ts.Type.(*ast.StructType); ok {
					into[ts.Name.Name] = structDecl{st: st, imports: imports, pkg: pkg}
				}
			}
		}
	}
}

// pkgStructs is the struct types of the non-test files of the module package importPath, read from the repo
// (this test runs in internal/api). A path outside the module is not read.
func (src auditEmitSource) pkgStructs(importPath string) (map[string]structDecl, bool) {
	if m, ok := src.pkgs[importPath]; ok {
		return m, m != nil
	}
	rest, ok := strings.CutPrefix(importPath, auditModulePath)
	if !ok {
		src.pkgs[importPath] = nil
		return nil, false
	}
	paths, _ := filepath.Glob(filepath.Join("..", "..", rest, "*.go"))
	m := map[string]structDecl{}
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), p, nil, 0)
		if err != nil {
			continue
		}
		collectStructs(f, importPath, m)
	}
	src.pkgs[importPath] = m
	return m, true
}

// declNamed is the struct type name of package pkg ("" is the scanned sources).
func (src auditEmitSource) declNamed(pkg, name string) (structDecl, bool) {
	if pkg == "" {
		d, ok := src.structs[name]
		return d, ok
	}
	m, ok := src.pkgStructs(pkg)
	if !ok {
		return structDecl{}, false
	}
	d, ok := m[name]
	return d, ok
}

// structJSONKeys is the key names encoding/json writes for a struct, read the way it reads one:
//   - an exported field writes its tag name, or its Go name when the tag gives none (an untagged field, or a tag of
//     only options such as ",omitempty"); a field tagged "-" and an unexported field write nothing;
//   - an embedded field with a tag name is one key under that name; one without has its exported fields written as
//     the row's own, recursively, whether the embedded type is exported or not, and whether or not it is a pointer.
//
// Its type is read from the scanned sources or from a package of this module. What it cannot read as that (a type
// of another module, a type that is not a struct, a struct that embeds itself, a tag that does not unquote) answers
// a problem, and so does a key written twice (encoding/json keeps the shallowest and drops equals, which this does
// not follow), and the scan fails on it.
func (src auditEmitSource) structJSONKeys(d structDecl, seen map[*ast.StructType]bool) (keys []string, problem string) {
	if seen[d.st] {
		return nil, "it embeds itself"
	}
	seen[d.st] = true
	defer delete(seen, d.st)
	for _, f := range d.st.Fields.List {
		tag := ""
		if f.Tag != nil {
			raw, err := strconv.Unquote(f.Tag.Value)
			if err != nil {
				return nil, "it has a field tag that does not unquote: " + f.Tag.Value
			}
			tag = reflect.StructTag(raw).Get("json")
		}
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if len(f.Names) == 0 {
			if name != "" {
				keys = append(keys, name)
				continue
			}
			sub, problem := src.embeddedKeys(d, f.Type, seen)
			if problem != "" {
				return nil, problem
			}
			keys = append(keys, sub...)
			continue
		}
		for _, n := range f.Names {
			if n.IsExported() {
				keys = append(keys, cmp.Or(name, n.Name))
			}
		}
	}
	for i, k := range keys {
		if slices.Contains(keys[:i], k) {
			return nil, fmt.Sprintf("it writes the key %q more than once", k)
		}
	}
	return keys, ""
}

// embeddedKeys is the keys an untagged embedded field of type typ in d writes: those of the struct it names.
func (src auditEmitSource) embeddedKeys(d structDecl, typ ast.Expr, seen map[*ast.StructType]bool) ([]string, string) {
	if star, ok := typ.(*ast.StarExpr); ok {
		typ = star.X
	}
	pkg, name := d.pkg, ""
	switch t := typ.(type) {
	case *ast.Ident:
		name = t.Name
	case *ast.SelectorExpr:
		x, ok := t.X.(*ast.Ident)
		if !ok {
			return nil, "it embeds a type the scan cannot name"
		}
		if pkg = d.imports[x.Name]; pkg == "" {
			return nil, fmt.Sprintf("it embeds %s.%s, whose package it cannot find among the file's imports", x.Name, t.Sel.Name)
		}
		name = t.Sel.Name
	default:
		return nil, "it embeds a type the scan cannot name"
	}
	sub, ok := src.declNamed(pkg, name)
	if !ok {
		return nil, fmt.Sprintf("it embeds %s, which is not a struct of this module that the scan can read", name)
	}
	return src.structJSONKeys(sub, seen)
}

// structKeys is the keys of the named struct, when the scanned source declares it; one the scan cannot read is
// recorded as a problem and read as no keys.
func (src auditEmitSource) structKeys(name string) ([]string, bool) {
	d, ok := src.structs[name]
	if !ok {
		return nil, false
	}
	keys, problem := src.structJSONKeys(d, map[*ast.StructType]bool{})
	if problem != "" {
		*src.problems = append(*src.problems, fmt.Sprintf("struct %s is marshalled into an audit row and %s: list its keys by hand or marshal a map", name, problem))
		return nil, false
	}
	return keys, true
}

// keysOf is the top-level keys data expression e records in fn: a map literal's, mustJSON's argument's, a
// local map's (its literal, its index assignments, and those of each function it is passed to), or what a
// package function returns.
func (src auditEmitSource) keysOf(fn *ast.FuncDecl, e ast.Expr, depth int) []string {
	if depth > 4 {
		return nil
	}
	switch e := e.(type) {
	case *ast.CompositeLit:
		var out []string
		if id, ok := e.Type.(*ast.Ident); ok {
			if keys, ok := src.structKeys(id.Name); ok {
				return keys
			}
		}
		for _, el := range e.Elts {
			if kv, ok := el.(*ast.KeyValueExpr); ok {
				if s, ok := stringLit(kv.Key); ok {
					out = append(out, s)
				}
			}
		}
		return out
	case *ast.CallExpr:
		if sel, ok := e.Fun.(*ast.SelectorExpr); ok && isIdent(sel.X, "json") && sel.Sel.Name == "Marshal" && len(e.Args) == 1 {
			if lit, ok := e.Args[0].(*ast.CompositeLit); ok {
				if id, ok := lit.Type.(*ast.Ident); ok {
					if keys, ok := src.structKeys(id.Name); ok {
						return keys
					}
				}
			}
		}
		if id, ok := e.Fun.(*ast.Ident); ok {
			if id.Name == "mustJSON" && len(e.Args) == 1 {
				return src.keysOf(fn, e.Args[0], depth+1)
			}
			if callee, ok := src.funcs[id.Name]; ok && callee.Body != nil {
				var out []string
				ast.Inspect(callee.Body, func(n ast.Node) bool {
					if ret, ok := n.(*ast.ReturnStmt); ok && len(ret.Results) > 0 {
						out = append(out, src.keysOf(callee, ret.Results[0], depth+1)...)
					}
					return true
				})
				return out
			}
		}
	case *ast.Ident:
		return src.mapKeysIn(fn, e.Name, depth)
	}
	return nil
}

// mapKeysIn is every key fn sets on its map variable name, following it into the functions it is passed to
// and the package function it is assigned from (a datum built by a helper, as site_config.write's is).
func (src auditEmitSource) mapKeysIn(fn *ast.FuncDecl, name string, depth int) []string {
	var out []string
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for i, l := range n.Lhs {
				if li, ok := l.(*ast.Ident); ok && li.Name == name && i < len(n.Rhs) {
					switch rhs := n.Rhs[i].(type) {
					case *ast.CompositeLit, *ast.CallExpr:
						out = append(out, src.keysOf(fn, rhs, depth+1)...)
					}
				}
				if ix, ok := l.(*ast.IndexExpr); ok {
					if xi, ok := ix.X.(*ast.Ident); ok && xi.Name == name {
						if s, ok := stringLit(ix.Index); ok {
							out = append(out, s)
						}
					}
				}
			}
		case *ast.CallExpr:
			id, ok := n.Fun.(*ast.Ident)
			callee, found := src.funcs[func() string {
				if ok {
					return id.Name
				}
				return ""
			}()]
			if !found || callee.Body == nil || depth > 4 {
				return true
			}
			var params []string
			for _, f := range callee.Type.Params.List {
				for _, pn := range f.Names {
					params = append(params, pn.Name)
				}
			}
			for i, a := range n.Args {
				if ai, ok := a.(*ast.Ident); ok && ai.Name == name && i < len(params) {
					out = append(out, src.mapKeysIn(callee, params[i], depth+1)...)
				}
			}
		}
		return true
	})
	return out
}
