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
}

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

// requestHostReads is the line of each read of a request's Host field inside fd.
func requestHostReads(fset *token.FileSet, fd *ast.FuncDecl) []int {
	reqs := map[string]bool{}
	addParams := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, field := range fl.List {
			if isHTTPRequestPtr(field.Type) {
				for _, n := range field.Names {
					reqs[n.Name] = true
				}
			}
		}
	}
	addParams(fd.Recv)
	addParams(fd.Type.Params)
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			addParams(n.Type.Params)
		case *ast.AssignStmt:
			if len(n.Rhs) == 1 && makesRequest(n.Rhs[0], reqs) && len(n.Lhs) >= 1 {
				if id, ok := n.Lhs[0].(*ast.Ident); ok {
					reqs[id.Name] = true
				}
			}
		case *ast.ValueSpec:
			if isHTTPRequestPtr(n.Type) {
				for _, id := range n.Names {
					reqs[id.Name] = true
				}
			}
		}
		return true
	})
	written := map[*ast.SelectorExpr]bool{}
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if as, ok := n.(*ast.AssignStmt); ok {
			for _, l := range as.Lhs {
				if sel, ok := l.(*ast.SelectorExpr); ok {
					written[sel] = true
				}
			}
		}
		return true
	})
	var out []int
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Host" || written[sel] {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); ok && reqs[id.Name] {
			out = append(out, fset.Position(sel.Pos()).Line)
		}
		return true
	})
	return out
}

// isHTTPRequestPtr reports whether t is *http.Request.
func isHTTPRequestPtr(t ast.Expr) bool {
	star, ok := t.(*ast.StarExpr)
	if !ok {
		return false
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Request" {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == "http"
}

// makesRequest reports whether e is a call that returns a request: http.NewRequest, http.NewRequestWithContext, or
// Clone or WithContext of a request already known.
func makesRequest(e ast.Expr, reqs map[string]bool) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	if !ok {
		return false
	}
	switch sel.Sel.Name {
	case "NewRequest", "NewRequestWithContext":
		return id.Name == "http"
	case "Clone", "WithContext":
		return reqs[id.Name]
	}
	return false
}
