// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package egresslist

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync"
	"testing"
	"time"
)

// testCA issues leaf certificates that name only the DNS names given, so a handshake verified against any
// other name fails.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &testCA{cert: cert, key: key, pool: pool}
}

func (ca *testCA) leaf(t *testing.T, names ...string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: names[0]},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), DNSNames: names,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// httpsProxyFixture is an https forward proxy whose certificate names only "localhost", tunnelling every
// CONNECT to an origin whose certificate names only originName. It records the CONNECT targets and the SNI
// the origin saw.
type httpsProxyFixture struct {
	opts FetchOptions

	mu      sync.Mutex
	targets []string
	snis    []string
	// proxyAuth is each CONNECT's Proxy-Authorization; originAuth is each origin request's.
	proxyAuth  []string
	originAuth []string
}

// newHTTPSProxyFixture is an https proxy whose certificate names proxyCertName, reached as localhost with
// userinfo (empty, or "user:password@") in its URL, in front of an origin whose certificate names originName.
func newHTTPSProxyFixture(t *testing.T, originName, proxyCertName, userinfo string) *httpsProxyFixture {
	t.Helper()
	ca := newTestCA(t)
	f := &httpsProxyFixture{}
	originCert := ca.leaf(t, originName)
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.originAuth = append(f.originAuth, r.Header.Get("Proxy-Authorization"))
		f.mu.Unlock()
		_, _ = io.WriteString(w, "a.example\n")
	}))
	origin.TLS = &tls.Config{
		Certificates: []tls.Certificate{originCert},
		GetCertificate: func(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
			f.mu.Lock()
			f.snis = append(f.snis, h.ServerName)
			f.mu.Unlock()
			return &originCert, nil
		},
	}
	origin.StartTLS()
	t.Cleanup(origin.Close)

	proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		f.mu.Lock()
		f.targets = append(f.targets, r.Host)
		f.proxyAuth = append(f.proxyAuth, r.Header.Get("Proxy-Authorization"))
		f.mu.Unlock()
		up, err := net.Dial("tcp", origin.Listener.Addr().String())
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			_ = up.Close()
			return
		}
		_, _ = rw.WriteString("HTTP/1.1 200 Connection established\r\n\r\n")
		_ = rw.Flush()
		go func() { _, _ = io.Copy(up, conn); _ = up.Close() }()
		_, _ = io.Copy(conn, up)
		_ = conn.Close()
	}))
	proxy.TLS = &tls.Config{Certificates: []tls.Certificate{ca.leaf(t, proxyCertName)}}
	proxy.StartTLS()
	t.Cleanup(proxy.Close)

	_, port, _ := net.SplitHostPort(proxy.Listener.Addr().String())
	pu, _ := url.Parse("https://" + userinfo + "localhost:" + port)
	f.opts = FetchOptions{
		Base: &http.Transport{Proxy: http.ProxyURL(pu), TLSClientConfig: &tls.Config{RootCAs: ca.pool}},
		lookup: func(context.Context, string) ([]net.IP, error) {
			return []net.IP{publicIP}, nil
		},
		dial: func(context.Context, string, string) (net.Conn, error) {
			t.Error("a direct dial happened with a proxy configured")
			return nil, net.ErrClosed
		},
	}
	return f
}

func (f *httpsProxyFixture) seen() (targets, snis []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.targets...), append([]string(nil), f.snis...)
}

// (c2c) Through an https proxy, the proxy's handshake is verified against the proxy's own name and the
// origin's against the list name, sent as SNI, while the CONNECT still names the checked address.
func TestGuardedFetchThroughHTTPSProxyKeepsEachHopsName(t *testing.T) {
	f := newHTTPSProxyFixture(t, listHost, "localhost", "")
	body, err := FetchHTTPS(context.Background(), listURL, f.opts)
	if err != nil || string(body) != "a.example\n" {
		t.Fatalf("through the https proxy: %q, %v", body, err)
	}
	targets, snis := f.seen()
	want := net.JoinHostPort(publicIP.String(), "443")
	if len(targets) != 1 || targets[0] != want {
		t.Errorf("CONNECT targets %q; want only the checked address %q", targets, want)
	}
	if len(snis) != 1 || snis[0] != listHost {
		t.Errorf("origin SNI %q; want only %q", snis, listHost)
	}
}

// (c2d) Through an https proxy, an origin whose certificate does not name the list host still fails TLS, after
// the proxy's own handshake and the CONNECT succeeded.
func TestGuardedFetchThroughHTTPSProxyRefusesWrongOriginName(t *testing.T) {
	f := newHTTPSProxyFixture(t, "other.example", "localhost", "")
	_, err := FetchHTTPS(context.Background(), listURL, f.opts)
	wantClass(t, err, ClassFetchTLS)
	if targets, _ := f.seen(); len(targets) != 1 {
		t.Errorf("CONNECT targets %q; want one, so the failure is the origin's handshake", targets)
	}
}

// (c2e) An https proxy whose certificate names the list host instead of its own name fails TLS at the proxy's
// own handshake: the proxy is verified against the host its URL names, so it never gets a CONNECT.
func TestGuardedFetchThroughHTTPSProxyRefusesProxyCertForListHost(t *testing.T) {
	f := newHTTPSProxyFixture(t, listHost, listHost, "")
	body, err := FetchHTTPS(context.Background(), listURL, f.opts)
	wantClass(t, err, ClassFetchTLS)
	if targets, _ := f.seen(); len(targets) != 0 || len(body) != 0 {
		t.Errorf("body %q, CONNECT targets %q; want neither, the proxy's certificate refused first", body, targets)
	}
}

// (c2f) The proxy URL's credentials go only to the verified proxy, as Proxy-Authorization on the CONNECT, and
// never reach the origin; a proxy whose certificate does not name it never gets them.
func TestGuardedFetchThroughHTTPSProxySendsCredentialsOnlyToTheProxy(t *testing.T) {
	const auth = "Basic dTpwLXNlY3JldA==" // u:p-secret
	f := newHTTPSProxyFixture(t, listHost, "localhost", "u:p-secret@")
	body, err := FetchHTTPS(context.Background(), listURL, f.opts)
	if err != nil || string(body) != "a.example\n" {
		t.Errorf("through the https proxy with credentials: %q, %v", body, err)
	}
	f.mu.Lock()
	proxyAuth, originAuth := slices.Clone(f.proxyAuth), slices.Clone(f.originAuth)
	f.mu.Unlock()
	if !slices.Equal(proxyAuth, []string{auth}) {
		t.Errorf("CONNECT Proxy-Authorization %q; want only %q", proxyAuth, auth)
	}
	if !slices.Equal(originAuth, []string{""}) {
		t.Errorf("origin Proxy-Authorization %q; want one request without it", originAuth)
	}

	wrong := newHTTPSProxyFixture(t, listHost, listHost, "u:p-secret@")
	_, err = FetchHTTPS(context.Background(), listURL, wrong.opts)
	wantClass(t, err, ClassFetchTLS)
	wrong.mu.Lock()
	defer wrong.mu.Unlock()
	if len(wrong.proxyAuth) != 0 || len(wrong.originAuth) != 0 {
		t.Errorf("an unverified proxy got Proxy-Authorization %q, the origin %q; want neither", wrong.proxyAuth, wrong.originAuth)
	}
}
