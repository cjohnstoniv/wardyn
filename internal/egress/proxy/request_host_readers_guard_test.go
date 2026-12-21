// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// classifiedRequestHostReaders is every call site, in the four trees the injection guard walks, that reads the Host field of an
// *http.Request, keyed like classifiedHostReaders (file, function, the occurrence of that same line text in the
// function, and the trimmed line), with why that read is the right one. A request's Host is what the sender
// wrote: the guard exists so that a new reader says whether it may trust that name for a decision, or only
// forwards or logs it. A new or edited reader goes here, with its decision, before the guard passes.
var classifiedRequestHostReaders = map[string]string{
	"internal/egress/proxy/aws_sigv4.go:awsSigV4Sign: host := out.Host":                                                                                                                     "forwards: the host the proxy built for the upstream request, signed as sent; no decision reads it",
	"internal/egress/proxy/decision_spool.go:admitSpoolHTTP: if r.URL == nil || 6*(len(r.URL.String())+len(r.Host)+len(r.Method)) > runnerspool.MaxRecordBytes-4096 {":                      "logs: the length of the name, to size the audit record; no decision reads it",
	"internal/egress/proxy/decision_spool.go:recordTooLarge: host = r.Host":                                                                                                                 "logs: the name of the oversize row, when the URL has none; no decision reads it",
	"internal/egress/proxy/decision_spool.go:spoolReservationBytes: return min(int64(2*6*(len(r.URL.String())+len(r.Host)+len(r.Method))+spoolRecordEnvelope), runnerspool.MaxRecordBytes)": "logs: the length of the name, to size the audit record; no decision reads it",
	"internal/egress/proxy/desktop_signin_lane.go:serveSignin: host, port := splitHostPort(r.Host, 443)":                                                                                    "trusted: names the destination a desktop sign-in request is judged and forwarded for; the request was addressed to this proxy's own listener",
	"internal/egress/proxy/mcp_broker.go:handleMCPBroker: host, port := splitHostPort(r.Host, 80)":                                                                                          "logs: replaced by the bound server's own host and port when the token names one; the fallback only labels the row",
	"internal/egress/proxy/mitm.go:serveMITMRequest: authority := r.Host":                                                                                                                   "forwards: the authority the organisation's engine is sent, which judges it itself; the MITM tunnel's own host decided the route",
	"internal/egress/proxy/proxy.go:handleConnect: host, port := splitHostPort(r.Host, 443)":                                                                                                "trusted: the CONNECT target is the destination every policy, host-rule and injection check runs on",
	"internal/egress/proxy/proxy.go:targetPortInRange: targets := []string{r.Host, r.RequestURI}":                                                                                           "trusted: the CONNECT target's port is range-checked before any decision reads it; a refusal is the only outcome",
	"internal/egress/proxy/via_org.go:viaOrgADOGitRoute: return route, r.Host, ok":                                                                                                          "forwards: the authority reported to the organisation, which reads the git path itself",
	"internal/egress/proxy/via_org.go:viaOrgRouteFor: authority := r.Host":                                                                                                                  "trusted: the authority a CONNECT or origin-form request names, matched against the via_org routes",
	"internal/egress/proxy/via_org.go:viaOrgRouteFor: return p.viaOrgRoutes[i], r.Host, true":                                                                                               "forwards: the authority reported to the organisation, for a route the grant id already chose",
	"internal/api/attach.go:refuseLocalModeAttach: if s.cfg.LocalMode && !isLoopbackHost(r.Host) {":                                                                                         "trusted: refuses a non-loopback Host in local mode (the DNS-rebinding guard); a forged Host can only meet the loopback peer check beside it",
	"internal/api/csrf.go:originIsRequestHost: return ok && asciiEqualFold(host, r.Host)":                                                                                                   "trusted: local mode's Origin check, which compares the Origin's host with the name the request arrived on, and only after the loopback Host gate",
	"internal/api/csrf.go:originNamesThisDeployment: if asciiEqualFold(host, r.Host) {":                                                                                                     "trusted: one of the names an Origin may carry, beside the configured redirect host; a mismatch refuses",
	"internal/api/http.go:humanOrAdminAuth: if !isLoopbackHost(r.Host) {":                                                                                                                   "trusted: refuses a non-loopback Host on the no-auth local surface (the DNS-rebinding guard)",
	"internal/api/record.go:promotableRecordHosts: if h := egressEntryHost(r.Host); hostrules.ValidApprovedHost(h) {":                                                                       "forwards: the name is only added to the set of hosts left out of promotion, so a spoofed Host can suppress a promotion and never cause one",
	"internal/api/security_headers.go:securityHeaders: h.Set(\"Content-Security-Policy\", fmt.Sprintf(csp, uiForm, cspConnectSrc(r.Host)+uiBind, mediaSrc))":                                "forwards: the name goes into connect-src only after cspSafeHost accepts it, else 'self'",
	"internal/api/uigateway.go:uiEnterCommon: if want := s.uiRunOrigin(runID); want != \"\" && !strings.EqualFold(r.Host, want) {":                                                          "trusted: refuses an enter served on a host other than the run's own origin; a wrong Host only refuses",
	"internal/api/uigateway.go:uiEnterCommon: s.auditUIRefusedBounded(runID, app, map[string]any{\"reason\": \"wrong host for run\", \"host\": r.Host})":                                    "logs: the refused Host in a bounded audit row; no decision reads it",
	"internal/api/uigateway_inbound.go:uiCrossSite: if err != nil || !strings.EqualFold(u.Host, r.Host) || (scheme != \"\" && !strings.EqualFold(u.Scheme, scheme)) {":                      "trusted: the cross-site test compares the Origin's host with the request's; a mismatch is cross-site and refused",
	"internal/api/uigateway_inbound.go:uiOwnOrigin: if err != nil || u.Host == \"\" || !strings.EqualFold(u.Host, r.Host) {":                                                                "trusted: an Origin whose host is not the request's is not the gateway's own origin, so the caller treats it as not own",
	"internal/api/uigateway_proxy.go:uiRewrite: pr.Out.Header.Set(\"Origin\", \"http://\"+pr.Out.Host)":                                                                                     "outbound: the Host the relay set itself on its own outbound request (localhost and the app's port), reused as the app's Origin; no client-supplied name is read",
}

// Known residuals, which the guard does not see: a request held in a struct field (x.r.Host), one returned by a
// function it does not recognise, and one passed through an interface or a generic parameter. A reader of any of
// those needs its own review.
//
// TestRequestHostReadersAreClassified fails on a read of an *http.Request's Host field that is not in the table
// above, and on a table entry no read matches any more. A request is the parameter or receiver of that type, or a
// variable made by http.NewRequest, http.NewRequestWithContext, Clone or WithContext; a write to the field is not
// a read.
func TestRequestHostReadersAreClassified(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	var unclassified []string
	seen := map[string]bool{}
	// The same trees as TestInjectionHostReadersAreClassified, each its own files only.
	for _, dir := range []string{"internal/egress/proxy", "internal/api", "internal/placement", "internal/runner"} {
		files, err := filepath.Glob(filepath.Join(root, dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range files {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			src, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(string(src), "\n")
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, src, 0)
			if err != nil {
				t.Fatal(err)
			}
			rel := dir + "/" + filepath.Base(path)
			count := map[string]int{}
			for _, decl := range f.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Body == nil {
					continue
				}
				for _, line := range requestHostReads(fset, fd) {
					text := strings.TrimSpace(lines[line-1])
					site := rel + ":" + fd.Name.Name
					count[site+": "+text]++
					if n := count[site+": "+text]; n > 1 {
						site += "#" + strconv.Itoa(n)
					}
					key := site + ": " + text
					seen[key] = true
					if _, ok := classifiedRequestHostReaders[key]; !ok {
						unclassified = append(unclassified, key+" (line "+strconv.Itoa(line)+")")
					}
				}
			}
		}
	}
	sort.Strings(unclassified)
	if len(unclassified) > 0 {
		t.Errorf("reads of an *http.Request's Host with no decision in classifiedRequestHostReaders (trusted for a decision, or only forwarded or logged):\n%s",
			strings.Join(unclassified, "\n"))
	}
	for key := range classifiedRequestHostReaders {
		if !seen[key] {
			t.Errorf("classifiedRequestHostReaders entry %q matches no read: drop or update it", key)
		}
	}
}

// hostKind is what a name is bound to in a scope, for the guard.
type hostKind uint8

const (
	kindOther    hostKind = iota // anything else, and a name that hides a request's
	kindRequest                  // an *http.Request
	kindProxyReq                 // an httputil.ProxyRequest, whose In and Out are requests
	kindRequests                 // a slice, array or map of *http.Request: ranging over it binds requests
)

// hostScope is one lexical scope of names. A name bound here, whatever it is bound to, hides the outer one.
type hostScope struct {
	parent *hostScope
	names  map[string]hostKind
}

func (s *hostScope) lookup(name string) hostKind {
	for ; s != nil; s = s.parent {
		if k, ok := s.names[name]; ok {
			return k
		}
	}
	return kindOther
}

// set binds name here when define (a declaration), else rebinds the nearest scope that holds it.
func (s *hostScope) set(name string, k hostKind, define bool) {
	if name == "_" {
		return
	}
	if !define {
		for sc := s; sc != nil; sc = sc.parent {
			if _, ok := sc.names[name]; ok {
				sc.names[name] = k
				return
			}
		}
	}
	s.names[name] = k
}

// hostWalker is an ast.Visitor that follows which names are requests through the scopes of one function.
type hostWalker struct {
	scope   *hostScope
	written map[*ast.SelectorExpr]bool // fields assigned to: a write is not a read
	reads   *[]*ast.SelectorExpr
}

func (w *hostWalker) child() *hostWalker {
	return &hostWalker{scope: &hostScope{parent: w.scope, names: map[string]hostKind{}}, written: w.written, reads: w.reads}
}

// typeKind is the kind a declared type gives its name.
func typeKind(t ast.Expr) hostKind {
	switch t := t.(type) {
	case *ast.ArrayType:
		if typeKind(t.Elt) == kindRequest {
			return kindRequests
		}
	case *ast.MapType:
		if typeKind(t.Value) == kindRequest {
			return kindRequests
		}
	}
	if star, ok := t.(*ast.StarExpr); ok && isPkgSel(star.X, "http", "Request") {
		return kindRequest
	}
	if isPkgSel(t, "httputil", "ProxyRequest") {
		return kindProxyReq
	}
	if star, ok := t.(*ast.StarExpr); ok && isPkgSel(star.X, "httputil", "ProxyRequest") {
		return kindProxyReq
	}
	return kindOther
}

func isPkgSel(e ast.Expr, pkg, name string) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == pkg
}

// exprKind is what e is: a request, a proxy request, or anything else. A request is a name bound to one, the In or
// Out of a proxy request, a call that returns one (http.NewRequest, NewRequestWithContext, or Clone or WithContext
// of a request), or the address of an http.Request literal.
func (w *hostWalker) exprKind(e ast.Expr) hostKind {
	switch e := e.(type) {
	case *ast.ParenExpr:
		return w.exprKind(e.X)
	case *ast.Ident:
		return w.scope.lookup(e.Name)
	case *ast.SelectorExpr:
		if (e.Sel.Name == "In" || e.Sel.Name == "Out") && w.exprKind(e.X) == kindProxyReq {
			return kindRequest
		}
	case *ast.UnaryExpr:
		if lit, ok := e.X.(*ast.CompositeLit); ok && e.Op == token.AND && isPkgSel(lit.Type, "http", "Request") {
			return kindRequest
		}
	case *ast.CallExpr:
		if id, ok := e.Fun.(*ast.Ident); ok && id.Name == "new" && len(e.Args) == 1 && isPkgSel(e.Args[0], "http", "Request") {
			return kindRequest
		}
		sel, ok := e.Fun.(*ast.SelectorExpr)
		if !ok {
			return kindOther
		}
		switch sel.Sel.Name {
		case "NewRequest", "NewRequestWithContext":
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == "http" {
				return kindRequest
			}
		case "Clone", "WithContext":
			if w.exprKind(sel.X) == kindRequest {
				return kindRequest
			}
		}
	}
	return kindOther
}

func (w *hostWalker) bindParams(fl *ast.FieldList) {
	if fl == nil {
		return
	}
	for _, f := range fl.List {
		for _, n := range f.Names {
			w.scope.set(n.Name, typeKind(f.Type), true)
		}
	}
}

func (w *hostWalker) Visit(n ast.Node) ast.Visitor {
	switch n := n.(type) {
	case *ast.FuncDecl:
		c := w.child()
		c.bindParams(n.Recv)
		c.bindParams(n.Type.Params)
		c.bindParams(n.Type.Results) // a named result is a binding too
		return c
	case *ast.FuncLit:
		c := w.child()
		c.bindParams(n.Type.Params)
		c.bindParams(n.Type.Results)
		return c
	case *ast.BlockStmt, *ast.IfStmt, *ast.ForStmt, *ast.SwitchStmt, *ast.CaseClause, *ast.CommClause:
		return w.child()
	case *ast.TypeSwitchStmt:
		// switch r := v.(type): r is bound in each clause, to a request when the clause names *http.Request alone.
		c := w.child()
		if n.Init != nil {
			ast.Walk(c, n.Init)
		}
		name := ""
		switch a := n.Assign.(type) {
		case *ast.AssignStmt:
			if id, ok := a.Lhs[0].(*ast.Ident); ok {
				name = id.Name
			}
			ast.Walk(c, a.Rhs[0])
		case *ast.ExprStmt:
			ast.Walk(c, a.X)
		}
		for _, st := range n.Body.List {
			cc, ok := st.(*ast.CaseClause)
			if !ok {
				continue
			}
			cw := c.child()
			if name != "" {
				k := hostKind(kindOther)
				if len(cc.List) == 1 {
					k = typeKind(cc.List[0])
				}
				cw.scope.set(name, k, true)
			}
			for _, b := range cc.Body {
				ast.Walk(cw, b)
			}
		}
		return nil
	case *ast.RangeStmt:
		// The range expression is read under the names as they were; the key and value bind for the body only.
		ast.Walk(w, n.X)
		c := w.child()
		if n.Tok == token.DEFINE {
			for i, e := range []ast.Expr{n.Key, n.Value} {
				if id, ok := e.(*ast.Ident); ok {
					k := hostKind(kindOther)
					if i == 1 && w.exprKind(n.X) == kindRequests {
						k = kindRequest
					}
					c.scope.set(id.Name, k, true)
				}
			}
		}
		ast.Walk(c, n.Body)
		return nil
	case *ast.AssignStmt:
		// A plain assignment writes the field; a compound one (+=, say) reads it as well.
		if n.Tok == token.ASSIGN || n.Tok == token.DEFINE {
			for _, l := range n.Lhs {
				if sel, ok := l.(*ast.SelectorExpr); ok {
					w.written[sel] = true
				}
			}
		}
		// The right side is read under the names as they were; the left side then binds, and its own
		// sub-expressions (an index, say) are read under the new ones.
		for _, e := range n.Rhs {
			ast.Walk(w, e)
		}
		define := n.Tok == token.DEFINE
		kinds := make([]hostKind, len(n.Lhs))
		for i := range n.Lhs {
			switch {
			case len(n.Rhs) == len(n.Lhs):
				kinds[i] = w.exprKind(n.Rhs[i])
			case len(n.Rhs) == 1 && i == 0:
				kinds[i] = w.exprKind(n.Rhs[0]) // a call returning the request first
			}
		}
		for i, l := range n.Lhs {
			// An assignment to a name that is already bound only ever makes it a request, never hides one.
			if id, ok := l.(*ast.Ident); ok && (define || kinds[i] != kindOther) {
				w.scope.set(id.Name, kinds[i], define)
			}
		}
		for _, l := range n.Lhs {
			ast.Walk(w, l)
		}
		return nil
	case *ast.ValueSpec:
		for _, e := range n.Values {
			ast.Walk(w, e)
		}
		for i, id := range n.Names {
			k := hostKind(kindOther)
			switch {
			case n.Type != nil:
				k = typeKind(n.Type)
			case len(n.Values) == len(n.Names):
				k = w.exprKind(n.Values[i])
			}
			w.scope.set(id.Name, k, true)
		}
		return nil
	case *ast.SelectorExpr:
		if n.Sel.Name == "Host" && !w.written[n] && w.exprKind(n.X) == kindRequest {
			*w.reads = append(*w.reads, n)
		}
	}
	return w
}

// requestHostReads is the line of each read of a request's Host field inside fd.
func requestHostReads(fset *token.FileSet, fd *ast.FuncDecl) []int {
	var sels []*ast.SelectorExpr
	w := &hostWalker{scope: &hostScope{names: map[string]hostKind{}}, written: map[*ast.SelectorExpr]bool{}, reads: &sels}
	ast.Walk(w, fd)
	var out []int
	for _, sel := range sels {
		out = append(out, fset.Position(sel.Pos()).Line)
	}
	return out
}

// TestRequestHostReadsFindsEveryForm pins what the guard sees: a request named by a parameter, an alias, a proxy
// request's In and Out (by value or pointer), a clone and a literal, and what it does not: a write, a name that
// hides a request's in an inner scope, and a Host of anything else.
func TestRequestHostReadsFindsEveryForm(t *testing.T) {
	src := `package p

import (
	"net/http"
	"net/http/httputil"
	"net/url"
)

func read(r *http.Request, u *url.URL) {
	_ = r.Host // 1
	_ = u.Host
}

func proxyPtr(pr *httputil.ProxyRequest) {
	_ = pr.Out.Host // 2
	_ = pr.In.Host  // 3
	pr.Out.Host = "x"
	_ = pr.Out.URL.Host
}

func proxyVal(pr httputil.ProxyRequest) {
	_ = pr.Out.Host // 4
}

func aliases(r *http.Request, pr *httputil.ProxyRequest) {
	a := r
	_ = a.Host // 5
	b := pr.Out
	_ = b.Host // 6
	var c *http.Request = r
	_ = c.Host // 7
	d := r.Clone(r.Context())
	_ = d.Host // 8
	e := r.WithContext(r.Context())
	_ = e.Host // 9
	f, _ := http.NewRequest("GET", "x", nil)
	_ = f.Host // 10
	g := &http.Request{}
	_ = g.Host // 11
	var h = pr.In
	_ = h.Host // 12
}

func closures(r *http.Request) {
	func(q *http.Request) {
		_ = q.Host // 13
	}(r)
	_ = func() string { return r.Host }() // 14
}

func shadowed(r *http.Request, items []*url.URL) {
	for _, r := range items {
		_ = r.Host
	}
	{
		r := &url.URL{}
		_ = r.Host
	}
	if r := (*url.URL)(nil); r != nil {
		_ = r.Host
	}
	_ = r.Host // 15
}

func rhsFirst(r *http.Request) {
	{
		r := func(h string) *url.URL { return &url.URL{Host: h} }(r.Host) // 16
		_ = r.Host
	}
}

func written(r *http.Request) {
	r.Host = "x"
	m := map[string]int{}
	m[r.Host] = 1 // 17
	r.Host += "y" // 18
}

func rangeFirst(r []*http.Request) {
	for r := range r { // the range expression is read before r is bound
		_ = r
	}
	for _, q := range r {
		_ = q.Host // 19
	}
	for _, r := range r {
		_ = r.Host // 20
	}
}

func named() (r *http.Request) {
	_ = r.Host // 21
	return
}

func typeSwitch(v any) {
	switch r := v.(type) {
	case *http.Request:
		_ = r.Host // 22
	case *url.URL:
		_ = r.Host
	}
}

func hostOfRange(h *http.Request) {
	for range h.Host { // 23
	}
}
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, decl := range f.Decls {
		if fd, ok := decl.(*ast.FuncDecl); ok {
			for _, line := range requestHostReads(fset, fd) {
				_, mark, _ := strings.Cut(strings.Split(src, "\n")[line-1], "// ")
				got = append(got, mark)
			}
		}
	}
	want := []string{"1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11", "12", "13", "14", "15", "16", "17", "18", "19", "20", "21", "22", "23"}
	sort.Strings(got)
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("reads found %v, want %v", got, want)
	}
}
