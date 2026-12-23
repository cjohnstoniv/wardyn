// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/certbundle"
)

// testCA is a CA and a leaf it signed for 127.0.0.1 and localhost.
type testCA struct {
	ca, leaf *x509.Certificate
	caKey    *ecdsa.PrivateKey
	leafKey  *ecdsa.PrivateKey
	caFile   string // the CA as a PEM file
}

func newTestCA(t *testing.T, cn string) testCA {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(365 * 24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	f := filepath.Join(t.TempDir(), "bundle.pem")
	if err := os.WriteFile(f, certbundle.Encode([]*x509.Certificate{ca}), 0o600); err != nil {
		t.Fatal(err)
	}
	tc := testCA{ca: ca, caKey: caKey, caFile: f}
	tc.leaf, tc.leafKey = tc.mintLeaf(t, []net.IP{net.ParseIP("127.0.0.1")}, "localhost")
	return tc
}

// mintLeaf is a server certificate tc signed for ips and dns.
func (tc testCA) mintLeaf(t *testing.T, ips []net.IP, dns ...string) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "org leaf"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IPAddresses: ips, DNSNames: dns,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature,
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, tc.ca, &leafKey.PublicKey, tc.caKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(leafDER)
	return leaf, leafKey
}

// serve is an https server presenting tc's leaf; its /healthz publishes fps.
func (tc testCA) serve(t *testing.T, fps []string) *httptest.Server {
	t.Helper()
	return tc.serveLeaf(t, tc.leaf, tc.leafKey, fps)
}

func (tc testCA) serveLeaf(t *testing.T, leaf *x509.Certificate, leafKey *ecdsa.PrivateKey, fps []string) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			body := map[string]any{"status": "ok"}
			if fps != nil {
				body["org_ca_fingerprints"] = fps
			}
			_ = json.NewEncoder(w).Encode(body)
		}
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{leaf.Raw}, PrivateKey: leafKey}}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

// isolateStore points the anchor store at a fresh directory.
func isolateStore(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("AppData", filepath.Join(home, "appdata"))
}

func addNonInteractive(t *testing.T, src, org string, fps ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := caAdd(&out, strings.NewReader(""), src, org, fps, time.Now())
	return out.String(), err
}

// TestAnchor_UsedOnlyForItsOrg: an anchor stored for org A verifies A, and is
// absent from the client for org B (the same server under another host name),
// from a host org A's transport dials that is not A, and from the runnerd
// download client (an origin with no anchors gets the default transport).
func TestAnchor_UsedOnlyForItsOrg(t *testing.T) {
	isolateStore(t)
	tc := newTestCA(t, "Corp Inspection Root")
	srv := tc.serve(t, nil)
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	orgA := srv.URL // https://127.0.0.1:<port>
	orgB := "https://localhost:" + strconv.Itoa(port)

	if _, err := orgClient(orgA, 5*time.Second).Get(orgA + "/healthz"); err == nil {
		t.Fatal("org A verified before any anchor was added")
	}
	if out, err := addNonInteractive(t, tc.caFile, orgA, certbundle.Fingerprint(tc.ca)); err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if resp, err := orgClient(orgA, 5*time.Second).Get(orgA + "/healthz"); err != nil {
		t.Fatalf("org A through its anchor: %v", err)
	} else {
		resp.Body.Close()
	}
	if _, err := orgClient(orgB, 5*time.Second).Get(orgB + "/healthz"); !isUnknownAuthority(err) {
		t.Fatalf("org B trusted org A's anchor: %v", err)
	}
	// Org A's transport reaching a host whose certificate (signed by the same
	// CA) does not name org A keeps to the system roots.
	otherLeaf, otherKey := tc.mintLeaf(t, nil, "localhost")
	other := tc.serveLeaf(t, otherLeaf, otherKey, nil)
	otherURL := "https://localhost:" + strconv.Itoa(other.Listener.Addr().(*net.TCPAddr).Port)
	if _, err := orgClient(orgA, 5*time.Second).Get(otherURL + "/healthz"); !isUnknownAuthority(err) {
		t.Fatalf("org A's anchor vouched for another host on its transport: %v", err)
	}
	if c := orgClient("https://github.com", 0); c.Transport != nil {
		t.Fatalf("an origin with no anchors got its own transport %T, want the default", c.Transport)
	}
}

func isUnknownAuthority(err error) bool {
	var ua x509.UnknownAuthorityError
	return errors.As(err, &ua)
}

// TestAnchor_ScopedByTheHostDialled: an anchor vouches for a connection to its
// organisation's host only, decided by the host dialled and not by the names
// the certificate carries. Every peer here presents one certificate the CA
// signed for 127.0.0.1, 192.0.2.10, localhost and org.example.
func TestAnchor_ScopedByTheHostDialled(t *testing.T) {
	isolateStore(t)
	tc := newTestCA(t, "Corp Inspection Root")
	leaf, key := tc.mintLeaf(t, []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("192.0.2.10")}, "localhost", "org.example")
	port := strconv.Itoa(tc.serveLeaf(t, leaf, key, nil).Listener.Addr().(*net.TCPAddr).Port)
	client := func(origin, proxy string) *http.Client {
		c := orgClientTrusting(origin, 5*time.Second, []*x509.Certificate{tc.ca})
		if proxy != "" {
			pu, _ := url.Parse(proxy)
			c.Transport.(*http.Transport).Proxy = http.ProxyURL(pu)
		}
		return c
	}
	for _, org := range []struct{ origin, get string }{
		{"https://127.0.0.1:" + port, "https://127.0.0.1:" + port},
		{"https://LocalHost.:" + port, "https://localhost:" + port},
	} {
		resp, err := client(org.origin, "").Get(org.get + "/healthz")
		if err != nil {
			t.Fatalf("org %s through its anchor: %v", org.origin, err)
		}
		resp.Body.Close()
	}
	for _, other := range []struct{ name, origin, proxy, get string }{
		{"another host the certificate names", "https://127.0.0.1:" + port, "", "https://localhost:" + port},
		{"an IP address for an org named by host", "https://localhost:" + port, "", "https://127.0.0.1:" + port},
		{"an https proxy", "https://org.example", "https://localhost:" + port, "https://org.example"},
		{"an https proxy at an IP address for an org at another", "https://192.0.2.10", "https://127.0.0.1:" + port, "https://192.0.2.10"},
	} {
		if _, err := client(other.origin, other.proxy).Get(other.get + "/healthz"); !isUnknownAuthority(err) {
			t.Errorf("%s: %v, want the system roots alone", other.name, err)
		}
	}
}

// TestToOrgHost: the address branches one loopback address cannot reach.
func TestToOrgHost(t *testing.T) {
	tc := newTestCA(t, "Corp Root")
	for _, c := range []struct {
		name, serverName, host, proxy string
		ips                           []string
		want                          bool
	}{
		{"the org's name, other case and a trailing dot", "org.example", "Org.Example.", "", nil, true},
		{"another name", "proxy.example", "org.example", "", nil, false},
		{"an address for an org named by host", "", "org.example", "", []string{"10.0.0.5"}, false},
		{"the org's IPv6 address", "", "fd00::5", "", []string{"fd00::5"}, true},
		{"another address", "", "10.0.0.5", "", []string{"10.0.0.9"}, false},
		{"an https proxy's other address, also named", "", "10.0.0.5", "https://[fd00::9]:3128", []string{"10.0.0.5", "fd00::9"}, false},
		{"an https proxy's other address in fullwidth digits, also named", "", "10.0.0.5", "https://\uff11\uff10.\uff10.\uff10.\uff19:3128", []string{"10.0.0.5", "10.0.0.9"}, false},
		{"an https proxy's other address, not named", "", "10.0.0.5", "https://10.0.0.9:3128", []string{"10.0.0.5"}, true},
		{"a named https proxy", "", "10.0.0.5", "https://proxy.example:3128", []string{"10.0.0.5"}, true},
		{"an https proxy at the org's address", "", "10.0.0.5", "https://10.0.0.5:3128", []string{"10.0.0.5"}, true},
		{"an http proxy", "", "10.0.0.5", "http://10.0.0.9:3128", []string{"10.0.0.5", "10.0.0.9"}, true},
	} {
		var ips []net.IP
		for _, ip := range c.ips {
			ips = append(ips, net.ParseIP(ip))
		}
		leaf, _ := tc.mintLeaf(t, ips)
		var proxy *url.URL
		if c.proxy != "" {
			proxy, _ = url.Parse(c.proxy)
		}
		cs := tls.ConnectionState{ServerName: c.serverName, PeerCertificates: []*x509.Certificate{leaf}}
		if got := toOrgHost(cs, c.host, proxy); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	// A zoned address is dialled with no server name too, and since go 1.27
	// the handshake checks it against the certificate's IP addresses, zone dropped.
	zoned, _ := tc.mintLeaf(t, []net.IP{net.ParseIP("10.0.0.5"), net.ParseIP("fe80::9")})
	zp, _ := url.Parse("https://[fe80::9%25eth0]:3128")
	if toOrgHost(tls.ConnectionState{PeerCertificates: []*x509.Certificate{zoned}}, "10.0.0.5", zp) {
		t.Error("an https proxy at a zoned address the certificate names: true, want false")
	}
}

// TestAnchor_StoreModeEnforced: the store is 0400 in 0700, and at use a
// group-writable file or directory fails every request closed.
func TestAnchor_StoreModeEnforced(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix modes")
	}
	isolateStore(t)
	tc := newTestCA(t, "Corp Root")
	srv := tc.serve(t, nil)
	if out, err := addNonInteractive(t, tc.caFile, srv.URL, certbundle.Fingerprint(tc.ca)); err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	path, _, _ := anchorFile(srv.URL)
	fi, _ := os.Stat(path)
	di, _ := os.Stat(filepath.Dir(path))
	if fi.Mode().Perm() != 0o400 || di.Mode().Perm() != 0o700 {
		t.Fatalf("store modes file %04o dir %04o, want 0400 in 0700", fi.Mode().Perm(), di.Mode().Perm())
	}
	for _, tweak := range []struct {
		name string
		do   func()
		undo func()
	}{
		{"file 0620", func() { _ = os.Chmod(path, 0o620) }, func() { _ = os.Chmod(path, 0o400) }},
		{"dir 0770", func() { _ = os.Chmod(filepath.Dir(path), 0o770) }, func() { _ = os.Chmod(filepath.Dir(path), 0o700) }},
	} {
		tweak.do()
		_, err := orgClient(srv.URL, 5*time.Second).Get(srv.URL + "/healthz")
		var refused *anchorRefusedError
		if !errors.As(err, &refused) || !strings.Contains(err.Error(), path) {
			t.Errorf("%s: %v, want a refusal naming %s", tweak.name, err, path)
		}
		if h := caHint(err); !strings.Contains(h, "wardyn ca remove") {
			t.Errorf("%s: hint %q", tweak.name, h)
		}
		tweak.undo()
	}
}

func TestCAAdd_FingerprintRules(t *testing.T) {
	isolateStore(t)
	tc := newTestCA(t, "Corp Root")
	srv := tc.serve(t, nil)
	stored := func() bool { p, _, _ := anchorFile(srv.URL); _, err := os.Stat(p); return err == nil }

	orig := stdinIsTerminal
	t.Cleanup(func() { stdinIsTerminal = orig })
	stdinIsTerminal = func() bool { return false }
	if _, err := addNonInteractive(t, tc.caFile, srv.URL); err == nil || !strings.Contains(err.Error(), "--fingerprint") || stored() {
		t.Fatalf("non-interactive without --fingerprint: %v (stored %v)", err, stored())
	}
	wrong := "sha256:" + strings.Repeat("00", 32)
	if _, err := addNonInteractive(t, tc.caFile, srv.URL, wrong); err == nil || stored() {
		t.Fatalf("wrong fingerprint: %v (stored %v)", err, stored())
	}
	if _, err := addNonInteractive(t, tc.caFile, srv.URL, certbundle.Fingerprint(tc.ca), wrong); err == nil || stored() {
		t.Fatalf("an extra unmatched fingerprint: %v (stored %v)", err, stored())
	}
	two := filepath.Join(t.TempDir(), "two.pem")
	second := newTestCA(t, "Second Root")
	if err := os.WriteFile(two, certbundle.Encode([]*x509.Certificate{tc.ca, second.ca}), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := addNonInteractive(t, two, srv.URL, certbundle.Fingerprint(tc.ca)); err == nil || stored() {
		t.Fatalf("a CA without its --fingerprint: %v (stored %v)", err, stored())
	}

	// At a terminal: none published states trust on first use; a "no" adds nothing.
	stdinIsTerminal = func() bool { return true }
	var out bytes.Buffer
	if err := caAdd(&out, strings.NewReader("n\n"), tc.caFile, srv.URL, nil, time.Now()); err == nil || stored() {
		t.Fatalf("declined: %v (stored %v)", err, stored())
	}
	if !strings.Contains(out.String(), msgTOFU) || !strings.Contains(out.String(), certbundle.Fingerprint(tc.ca)) {
		t.Fatalf("prompt without a published fingerprint:\n%s", out.String())
	}
	out.Reset()
	if err := caAdd(&out, strings.NewReader("y\n"), tc.caFile, srv.URL, nil, time.Now()); err != nil || !stored() {
		t.Fatalf("accepted: %v (stored %v)\n%s", err, stored(), out.String())
	}

	published := tc.serve(t, []string{certbundle.Fingerprint(tc.ca)})
	out.Reset()
	if err := caAdd(&out, strings.NewReader("y\n"), tc.caFile, published.URL, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), msgTOFU) || !strings.Contains(out.String(), msgCompare) {
		t.Fatalf("prompt with a published fingerprint:\n%s", out.String())
	}
}

func TestCAAdd_LeafIsNamedAndNotAdded(t *testing.T) {
	isolateStore(t)
	tc := newTestCA(t, "Corp Root")
	f := filepath.Join(t.TempDir(), "leaf.pem")
	if err := os.WriteFile(f, certbundle.Encode([]*x509.Certificate{tc.leaf}), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := addNonInteractive(t, f, "https://org.example", certbundle.Fingerprint(tc.leaf))
	if err == nil || !strings.Contains(out, "not added: not a CA certificate") {
		t.Fatalf("leaf: %v\n%s", err, out)
	}
}

// TestCAVerify_NamesTheSigner: through the anchor the chain is named as
// intercepted by the root; without it, an unknown authority with the add line.
func TestCAVerify_NamesTheSigner(t *testing.T) {
	isolateStore(t)
	tc := newTestCA(t, "Corp Inspection Root")
	srv := tc.serve(t, nil)
	var out bytes.Buffer
	if err := caVerify(&out, srv.URL); err == nil || !strings.Contains(out.String(), "unknown authority CN=Corp Inspection Root: add it with `wardyn ca add`") {
		t.Fatalf("without the anchor: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "presented: CN=org leaf") {
		t.Fatalf("chain not printed:\n%s", out.String())
	}
	if o, err := addNonInteractive(t, tc.caFile, srv.URL, certbundle.Fingerprint(tc.ca)); err != nil {
		t.Fatalf("add: %v\n%s", err, o)
	}
	out.Reset()
	if err := caVerify(&out, srv.URL); err != nil || !strings.Contains(out.String(), "the organisation's CA CN=Corp Inspection Root") ||
		!strings.Contains(out.String(), "either intercepts this connection or issued the server's own certificate") {
		t.Fatalf("through the anchor: %v\n%s", err, out.String())
	}
}

func TestCAHint_NamesThePresentedRoot(t *testing.T) {
	isolateStore(t)
	tc := newTestCA(t, "Corp Root")
	srv := tc.serve(t, nil)
	_, err := orgClient(srv.URL, 5*time.Second).Get(srv.URL)
	h := caHint(err)
	// The server sends only its leaf, so the chain presented ends there.
	if !strings.Contains(h, "CN=org leaf") || !strings.Contains(h, certbundle.Fingerprint(tc.leaf)) || !strings.Contains(h, "wardyn ca add") {
		t.Fatalf("hint %q", h)
	}
	if caHint(errors.New("other")) != "" {
		t.Fatal("hint for an unrelated error")
	}
}

// TestCertNamesPrintEscaped: a subject or issuer carrying control bytes prints them escaped, in a reviewed
// bundle and in the hint for a presented chain, so they cannot rewrite the fingerprint line beside them.
func TestCertNamesPrintEscaped(t *testing.T) {
	isolateStore(t)
	tc := newTestCA(t, "Corp\x1b[2KRoot")
	var out strings.Builder
	printCert(&out, tc.ca)
	if strings.Contains(out.String(), "\x1b") || !strings.Contains(out.String(), `Corp\x1b[2KRoot`) {
		t.Errorf("printCert = %q, want the escape written as text", out.String())
	}
	if got := certName(tc.ca.Subject); got != `CN=Corp\x1b[2KRoot` {
		t.Errorf("certName = %q", got)
	}
}

// clientBuilderRE is a construction that would miss the anchors: a client or
// transport literal, the default client, or a helper that uses it.
var clientBuilderRE = regexp.MustCompile(`http\.(Client|Transport)\{|new\(http\.(Client|Transport)\)|http\.Default(Client|Transport)|http\.(Get|Head|Post|PostForm)\(`)

func clientBuilderViolations(files map[string]string) []string {
	var out []string
	for name, src := range files {
		if name == "orgclient.go" {
			continue
		}
		for i, line := range strings.Split(src, "\n") {
			if t := strings.TrimSpace(line); strings.HasPrefix(t, "//") {
				continue
			}
			if clientBuilderRE.MatchString(line) {
				out = append(out, name+":"+strconv.Itoa(i+1)+": "+strings.TrimSpace(line))
			}
		}
	}
	return out
}

// TestOrgClient_IsTheOnlyClientBuilder: no non-test file of cmd/wardyn but
// orgclient.go builds an HTTP client or transport, so every dial carries the
// organisation's anchors and the no-redirect rule.
func TestOrgClient_IsTheOnlyClientBuilder(t *testing.T) {
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, n := range names {
		if strings.HasSuffix(n, "_test.go") {
			continue
		}
		b, err := os.ReadFile(n)
		if err != nil {
			t.Fatal(err)
		}
		files[n] = string(b)
	}
	if len(files) < 20 || files["orgclient.go"] == "" {
		t.Fatalf("read %d files; the census is vacuous", len(files))
	}
	if v := clientBuilderViolations(files); len(v) > 0 {
		t.Fatalf("build clients through orgClient (orgclient.go) instead:\n%s", strings.Join(v, "\n"))
	}
	if v := missingHTTPClient(t, files); len(v) > 0 {
		t.Fatalf("give each of these an HTTPClient from orgClient (without one the library falls back to its own default):\n%s", strings.Join(v, "\n"))
	}
	// Planted twin: one violation of each shape must trip the guard.
	for _, plant := range []string{
		"var c = &http.Client{Timeout: 1}", "t := http.Transport{}", "x := new(http.Client)",
		"http.DefaultClient.Do(req)", "resp, err := http.Get(u)", "t := http.DefaultTransport.(*http.Transport).Clone()",
	} {
		if v := clientBuilderViolations(map[string]string{"planted.go": "package main\n" + plant + "\n"}); len(v) != 1 {
			t.Errorf("planted %q: %v, want one violation", plant, v)
		}
	}
}

// missingHTTPClient is every websocket.DialOptions or sdk.Client literal in
// files that sets no HTTPClient: coder/websocket then dials with
// http.DefaultClient, and pkg/client with its own client, both past the anchors.
func missingHTTPClient(t *testing.T, files map[string]string) []string {
	t.Helper()
	var out []string
	for name, src := range files {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			sel, ok := lit.Type.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok || !(pkg.Name == "websocket" && sel.Sel.Name == "DialOptions" || pkg.Name == "sdk" && sel.Sel.Name == "Client") {
				return true
			}
			for _, el := range lit.Elts {
				if kv, ok := el.(*ast.KeyValueExpr); ok {
					if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "HTTPClient" {
						return true
					}
				}
			}
			out = append(out, fset.Position(lit.Pos()).String()+": "+pkg.Name+"."+sel.Sel.Name+" without HTTPClient")
			return true
		})
	}
	return out
}

func TestOrgClient_LiteralsCarryHTTPClient(t *testing.T) {
	for _, tc := range []struct {
		src  string
		want int
	}{
		{"conn, _, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPHeader: h})", 1},
		{"c := &sdk.Client{BaseURL: u, Token: tok}", 1},
		{"c := sdk.Client{}", 1},
		{"conn, _, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPClient: orgClient(u, 0)})", 0},
		{"c := &sdk.Client{BaseURL: u, HTTPClient: orgClient(u, 0)}", 0},
	} {
		src := "package main\nfunc f() {\n" + tc.src + "\n_ = c\n}\n"
		if strings.Contains(tc.src, "websocket") {
			src = "package main\nfunc f() {\n" + tc.src + "\n_, _ = conn, err\n}\n"
		}
		if v := missingHTTPClient(t, map[string]string{"planted.go": src}); len(v) != tc.want {
			t.Errorf("planted %q: %v, want %d violation(s)", tc.src, v, tc.want)
		}
	}
}

// TestAnchor_StoreWithAProblemEntryIsRefused: a store hand-edited to hold
// only a leaf never anchors trust: with no usable CA left it is refused at use.
func TestAnchor_StoreWithAProblemEntryIsRefused(t *testing.T) {
	isolateStore(t)
	tc := newTestCA(t, "Corp Root")
	srv := tc.serve(t, nil)
	path, _, _ := anchorFile(srv.URL)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, certbundle.Encode([]*x509.Certificate{tc.leaf}), 0o400); err != nil {
		t.Fatal(err)
	}
	_, err := orgClient(srv.URL, 5*time.Second).Get(srv.URL + "/healthz")
	var refused *anchorRefusedError
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), "no usable CA certificate") {
		t.Fatalf("a leaf in the store: %v, want a refusal", err)
	}
	if h := caHint(err); !strings.Contains(h, "wardyn ca remove") {
		t.Fatalf("hint %q", h)
	}

	// An expired CA beside a valid one is skipped with one warning per
	// process, and the valid one still anchors.
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(9), Subject: pkix.Name{CommonName: "Expired Root"},
		NotBefore: time.Now().Add(-48 * time.Hour), NotAfter: time.Now().Add(-time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	expired, _ := x509.ParseCertificate(der)
	_ = os.Chmod(path, 0o600)
	if err := os.WriteFile(path, certbundle.Encode([]*x509.Certificate{expired, tc.ca}), 0o400); err != nil {
		t.Fatal(err)
	}
	var warned bytes.Buffer
	orig := anchorWarnings
	anchorWarnings = &warned
	t.Cleanup(func() { anchorWarnings = orig })
	for i := 0; i < 2; i++ {
		resp, err := orgClient(srv.URL, 5*time.Second).Get(srv.URL + "/healthz")
		if err != nil {
			t.Fatalf("expired beside valid: %v", err)
		}
		resp.Body.Close()
	}
	if n := strings.Count(warned.String(), certbundle.Fingerprint(expired)); n != 1 || !strings.Contains(warned.String(), "expired") {
		t.Fatalf("warnings %q, want one naming the expired fingerprint", warned.String())
	}
}

func TestCAAdd_RefusesPlainHTTPOrg(t *testing.T) {
	isolateStore(t)
	tc := newTestCA(t, "Corp Root")
	if _, err := addNonInteractive(t, tc.caFile, "http://org.example", certbundle.Fingerprint(tc.ca)); err == nil || !strings.Contains(err.Error(), "not https://") {
		t.Fatalf("http --org: %v, want a refusal", err)
	}
	if p, _, _ := anchorFile("http://org.example"); func() bool { _, err := os.Stat(p); return err == nil }() {
		t.Fatal("an anchor was stored for an http origin")
	}
}

// TestCA_NoInsecureSkipVerify: the trust code never turns verification off.
func TestCA_NoInsecureSkipVerify(t *testing.T) {
	paths, _ := filepath.Glob(filepath.Join("..", "..", "internal", "certbundle", "*.go"))
	paths = append(paths, "ca.go", "orgclient.go")
	if len(paths) < 4 {
		t.Fatalf("found %v; the guard is vacuous", paths)
	}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "InsecureSkipVerify") && !strings.HasSuffix(p, "_test.go") {
			t.Errorf("%s mentions InsecureSkipVerify", p)
		}
	}
}
