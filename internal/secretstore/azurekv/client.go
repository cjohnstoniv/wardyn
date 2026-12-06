// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package azurekv

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/cliutil"
	"github.com/cjohnstoniv/wardyn/internal/hoptls"
	"github.com/cjohnstoniv/wardyn/internal/loopback"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/httpkv"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
)

// Auth modes (WARDYN_AZURE_AUTH).
const (
	// AuthWorkloadIdentity exchanges a projected Kubernetes token for an Entra
	// access token (a federated credential on the app registration or the
	// user-assigned identity).
	AuthWorkloadIdentity = "workload-identity"
	// AuthManagedIdentity asks the VM's instance metadata service.
	AuthManagedIdentity = "managed-identity"
)

const (
	// apiVersion is the Key Vault data-plane API version (design §2.3a.3).
	apiVersion = "2025-07-01"
	// scope and resource name Key Vault to Entra (v2 endpoint, and IMDS);
	// hsmScope and hsmResource name Managed HSM, whose data plane is its own
	// audience: a Key Vault token is refused there, and the reverse.
	scope       = "https://vault.azure.net/.default"
	resource    = "https://vault.azure.net"
	hsmScope    = "https://managedhsm.azure.net/.default"
	hsmResource = "https://managedhsm.azure.net"
	// hsmSuffix is the host suffix of a Managed HSM.
	hsmSuffix = ".managedhsm.azure.net"
	// imdsURL is the managed-identity endpoint every Azure VM serves. It is
	// link-local plain HTTP by design and is never sent through a proxy.
	imdsURL = "http://169.254.169.254/metadata/identity/oauth2/token"
)

// retries is how many times a 429, a 5xx or a network failure is retried
// before the call counts as transient (design §2.3a.2, shared with vaultkv).
const retries = 3

// refreshEvery bounds the token refreshes a 401 triggers.
const refreshEvery = 30 * time.Second

// client is a minimal Key Vault Secrets client: stdlib only, its own TLS
// config, one Entra access token it refreshes before expiry. It never logs or
// returns a request body, so a value it writes can never reach an error or a
// log line.
type client struct {
	base    *url.URL // https://<vault>.vault.azure.net
	host    string   // lowercase; the <vault-host> of every ref
	http    *http.Client
	timeout time.Duration
	backoff time.Duration

	auth               string
	authority          *url.URL
	tenant, clientID   string
	federatedTokenFile string
	imds               string
	imdsHTTP           *http.Client

	// hsm: the token's audience is Managed HSM, not Key Vault.
	hsm bool

	mu        sync.Mutex
	token     string
	refreshAt time.Time
	// group is the weakest key-exchange group of any connection that carried a
	// wrapkey or unwrapkey to the vault since boot (the Entra and IMDS
	// connections, key reads and signs are not it): a classical group once seen
	// stays, so a later hybrid handshake cannot hide it. groupSeen is false
	// while none is observed: plain loopback http, or no data-key call yet.
	group     tls.CurveID
	groupSeen bool

	refreshMu   sync.Mutex // serialises token fetches; guards lastAttempt and lastErr
	lastAttempt time.Time  // when the last token fetch began, whether or not it succeeded
	lastErr     error      // that fetch's failure; nil when it succeeded
}

// kvError is a non-2xx answer (other than the 404 callers interpret). status
// 0 is a transport failure. msg is Key Vault's own message, which names the
// secret at most, never its value.
type kvError struct {
	op        string
	status    int
	code, msg string
	// inner is the answer's innererror code (ForbiddenByRbac, KeyDisabled).
	inner string
	cause error
}

func (e *kvError) Error() string {
	switch {
	case e.status == 0:
		return fmt.Sprintf("key vault %s: %v", e.op, e.cause)
	case e.code != "":
		return fmt.Sprintf("key vault %s: %d %s: %s", e.op, e.status, e.code, e.msg)
	default:
		return fmt.Sprintf("key vault %s: %d", e.op, e.status)
	}
}

// Unwrap makes a transient failure match secretstore.ErrUnavailable. 401 and
// 403 are definitive on purpose: revoking Wardyn's role at the vault must
// bite at once (design rule 21).
func (e *kvError) Unwrap() []error {
	switch {
	case httpkv.Transient(e.status):
		return []error{secretstore.ErrUnavailable}
	case e.status == http.StatusUnauthorized || e.status == http.StatusForbidden:
		return []error{kek.ErrAccess, e.cause}
	}
	return []error{e.cause}
}

func statusOf(err error) int {
	var ke *kvError
	if errors.As(err, &ke) {
		return ke.status
	}
	return -1
}

// tokenError is a failure to get an Entra token. At boot it fails the start;
// at runtime it is transient, whatever the endpoint answered (design §2.3a.3).
// Entra answers invalid_client for passing conditions too (AADSTS700024, an
// assertion outside its valid time, while the kubelet refreshes it), so a
// refusal rides the K8 grace; the vault's own 401/403 is the definitive
// revocation signal (rule 21).
type tokenError struct{ err error }

func (e *tokenError) Error() string   { return "entra token: " + e.err.Error() }
func (e *tokenError) Unwrap() []error { return []error{secretstore.ErrUnavailable, e.err} }

// oauthError is a token endpoint's non-2xx answer: its status and OAuth error
// code, and the first line of its description (never the request).
type oauthError struct {
	status     int
	code, desc string
}

func (e *oauthError) Error() string {
	if e.code == "" {
		return fmt.Sprintf("token endpoint %d", e.status)
	}
	return fmt.Sprintf("token endpoint %d: %s: %s", e.status, e.code, e.desc)
}

// httpsURL parses setting's value and refuses plain http:// to anything but
// a loopback host (the CS-7 rule): the vault answers with the values, and the
// token endpoint with a bearer token for all of them.
func httpsURL(setting, raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("%s %q is not an http(s) URL", setting, raw)
	}
	if u.Scheme == "http" && !loopback.Host(u.Hostname()) {
		return nil, fmt.Errorf("%s %q is plain http:// to a non-loopback host; use https://", setting, raw)
	}
	return u, nil
}

func newClient(cfg Config) (*client, error) {
	base, err := httpsURL("WARDYN_AZURE_KV_URL", cfg.VaultURL)
	if err != nil {
		return nil, err
	}
	if base.Path != "" {
		return nil, fmt.Errorf("WARDYN_AZURE_KV_URL %q has a path; give the vault's base URL (https://<vault>.vault.azure.net)", cfg.VaultURL)
	}
	c := &client{
		base: base, host: strings.ToLower(base.Host), timeout: cfg.Timeout, backoff: 200 * time.Millisecond,
		auth: cfg.Auth, tenant: cfg.TenantID, clientID: cfg.ClientID, federatedTokenFile: cfg.FederatedTokenFile,
		imds: imdsURL, hsm: cfg.hsm || strings.HasSuffix(strings.ToLower(base.Hostname()), hsmSuffix),
	}
	if c.timeout <= 0 {
		c.timeout = 5 * time.Second
	}
	switch cfg.Auth {
	case AuthWorkloadIdentity:
		if cfg.TenantID == "" || cfg.ClientID == "" {
			return nil, fmt.Errorf("WARDYN_AZURE_TENANT_ID and WARDYN_AZURE_CLIENT_ID are required with WARDYN_AZURE_AUTH=%s", AuthWorkloadIdentity)
		}
		if strings.ContainsAny(cfg.TenantID, "/?#") {
			return nil, fmt.Errorf("WARDYN_AZURE_TENANT_ID %q is not a tenant id", cfg.TenantID)
		}
		if cfg.FederatedTokenFile == "" {
			return nil, fmt.Errorf("no federated token file: set WARDYN_AZURE_FEDERATED_TOKEN_FILE, or run where the workload identity webhook sets AZURE_FEDERATED_TOKEN_FILE")
		}
		host := cfg.AuthorityHost
		if host == "" {
			host = "https://login.microsoftonline.com"
		}
		if c.authority, err = httpsURL("WARDYN_AZURE_AUTHORITY_HOST", host); err != nil {
			return nil, err
		}
	case AuthManagedIdentity:
		// Link-local and never proxied: a proxy would see the token.
		c.imdsHTTP = &http.Client{Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	default:
		return nil, fmt.Errorf("WARDYN_AZURE_AUTH %q is not %q or %q", cfg.Auth, AuthWorkloadIdentity, AuthManagedIdentity)
	}
	tlsCfg, err := tlsConfig(cfg.CACertFile)
	if err != nil {
		return nil, err
	}
	// A clone of the boot transport keeps WARDYN_DAEMON_PROXY_URL and its
	// NO_PROXY; the TLS config is always this client's own.
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tlsCfg
	c.http = &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return c, nil
}

func (c *client) scope() string {
	if c.hsm {
		return hsmScope
	}
	return scope
}

func (c *client) resource() string {
	if c.hsm {
		return hsmResource
	}
	return resource
}

func hybridGroup(g tls.CurveID) bool {
	switch g {
	case tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024:
		return true
	}
	return false
}

// dekOpKey marks a context as carrying a wrapkey or unwrapkey call, the
// operations whose connection a plaintext data key crosses. Its value is the
// call's dekOp, which holds the weakest group the call's connections
// negotiated until the caller decides it counts.
type dekOpKey struct{}

type dekOp struct {
	op string
	mu sync.Mutex
	// group is the weakest group any attempt's connection negotiated; seen is
	// false while none was a TLS connection.
	group tls.CurveID
	seen  bool
}

// dekTrace watches the connection a wrapkey or unwrapkey attempt uses, the
// moment it is obtained and before the request body is written. The rule is
// asymmetric. A classical group is recorded at once: the plaintext data key goes
// out on a wrap's connection, and comes back on an unwrap's, whether or not an
// answer ever arrives, and a lost answer is retried on a connection that may
// negotiate better. A hybrid group is only remembered on the call, and counts
// when the call completes (see dekOp.complete): a handshake alone is no
// evidence. The connection is the transport's own *tls.Conn, so this holds
// through a CONNECT proxy and on a reused HTTP/2 connection alike. A plain-http
// connection has no group and records nothing.
func (c *client) dekTrace(m *dekOp) *httptrace.ClientTrace {
	return &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		tc, ok := info.Conn.(*tls.Conn)
		if !ok {
			return
		}
		// A negotiated TLS connection with no key-exchange group reported
		// (CurveID 0) is classical: it is a TLS link, and not a hybrid one.
		g := tc.ConnectionState().CurveID
		m.mu.Lock()
		if !m.seen || (hybridGroup(m.group) && !hybridGroup(g)) {
			m.group, m.seen = g, true
		}
		m.mu.Unlock()
		if !hybridGroup(g) {
			c.noteGroup(g)
		}
	}}
}

// complete counts the weakest group the call's connections negotiated, once
// the call has completed: a wrap when any answer arrived, an unwrap when a
// validated data key came back (KEK.crypt). A weaker group was already recorded
// at its connection, so this adds only a hybrid one, and only on that evidence.
func (c *client) complete(m *dekOp) {
	m.mu.Lock()
	g, seen := m.group, m.seen
	m.mu.Unlock()
	if seen {
		c.noteGroup(g)
	}
}

// noteGroup records a negotiated group, keeping the weakest seen: a classical
// group (an unreported one included) replaces a hybrid one and is never
// replaced by a hybrid one, for the life of the process.
func (c *client) noteGroup(g tls.CurveID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.groupSeen || (hybridGroup(c.group) && !hybridGroup(g)) {
		c.group, c.groupSeen = g, true
	}
}

// linkGroup is the weakest key-exchange group of any connection that carried a
// wrapkey or unwrapkey to the vault since boot, and whether it is hybrid (a
// post-quantum KEM beside a classical exchange). "" when none has been observed;
// a TLS connection that reported no group reads as classical.
func (c *client) linkGroup() (string, bool) {
	c.mu.Lock()
	g, seen := c.group, c.groupSeen
	c.mu.Unlock()
	switch {
	case !seen:
		return "", false
	case g == 0:
		return "unreported", false
	}
	return g.String(), hybridGroup(g)
}

// tlsConfig adds caFile (WARDYN_TRUSTED_CA_FILE) to the system roots.
func tlsConfig(caFile string) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: hoptls.MinClientTLSVersion}
	if caFile == "" {
		return cfg, nil
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("read the trusted CA bundle: %w", err)
	}
	pool, err := hoptls.SystemPoolWith(pem)
	if err != nil {
		return nil, fmt.Errorf("the trusted CA bundle %s holds no PEM certificate", caFile)
	}
	cfg.RootCAs = pool
	return cfg, nil
}

// accessToken returns the cached token, fetching a new one when less than
// five minutes (or half its life, if shorter) remain.
func (c *client) accessToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	tok, at := c.token, c.refreshAt
	c.mu.Unlock()
	if tok != "" && time.Now().Before(at) {
		return tok, nil
	}
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	c.mu.Lock()
	tok, at = c.token, c.refreshAt
	c.mu.Unlock()
	if tok != "" && time.Now().Before(at) {
		return tok, nil // another caller fetched it meanwhile
	}
	return c.fetch(ctx)
}

// forceRefresh answers a 401 met with token used: it reports whether a retry
// can use a different token. A new one is fetched at most once per
// refreshEvery, counting attempts that failed, since an identity the vault no
// longer accepts, or an identity provider that is down, would otherwise cost a
// token exchange per call. When it reports false, cause is the token failure
// that left the call without a fresh token (the one just met, or the one that
// began the window), and nil when a fresh token was fetched and the vault
// still refused it.
func (c *client) forceRefresh(ctx context.Context, used string) (retry bool, cause error) {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	c.mu.Lock()
	cur := c.token
	c.mu.Unlock()
	if cur != used {
		return true, nil // fetched by another caller since
	}
	if time.Since(c.lastAttempt) < refreshEvery {
		return false, c.lastErr
	}
	_, err := c.fetch(ctx)
	return err == nil, err
}

// fetch gets a new token. Callers hold refreshMu. The attempt is stamped
// before the exchange, so a failed one throttles forceRefresh too.
func (c *client) fetch(ctx context.Context) (string, error) {
	var (
		tok string
		ttl time.Duration
		err error
	)
	c.lastAttempt, c.lastErr = time.Now(), nil
	if c.auth == AuthManagedIdentity {
		tok, ttl, err = c.fromIMDS(ctx)
	} else {
		tok, ttl, err = c.fromFederatedToken(ctx)
	}
	if err != nil {
		c.lastErr = &tokenError{err}
		return "", c.lastErr
	}
	margin := 5 * time.Minute
	if ttl/2 < margin {
		margin = ttl / 2
	}
	c.mu.Lock()
	c.token, c.refreshAt = tok, time.Now().Add(ttl-margin)
	c.mu.Unlock()
	return tok, nil
}

type tokenResp struct {
	AccessToken string          `json:"access_token"`
	ExpiresIn   json.RawMessage `json:"expires_in"` // a number from Entra, a string from IMDS
	Error       string          `json:"error"`
	Description string          `json:"error_description"`
}

func (r tokenResp) parse(from string) (string, time.Duration, error) {
	secs, err := strconv.Atoi(strings.Trim(string(r.ExpiresIn), `"`))
	if r.AccessToken == "" || err != nil || secs <= 0 {
		return "", 0, fmt.Errorf("%s returned no usable access token", from)
	}
	return r.AccessToken, time.Duration(secs) * time.Second, nil
}

// fromFederatedToken is the documented client-credentials exchange with a
// federated credential. The projected token is re-read at every exchange:
// the kubelet refreshes it in place.
func (c *client) fromFederatedToken(ctx context.Context) (string, time.Duration, error) {
	b, err := cliutil.ReadSecretFile("WARDYN_AZURE_FEDERATED_TOKEN_FILE", c.federatedTokenFile)
	if err != nil {
		return "", 0, err
	}
	assertion := strings.TrimSpace(string(b))
	if assertion == "" {
		return "", 0, fmt.Errorf("the federated token file %s is empty", c.federatedTokenFile)
	}
	form := url.Values{
		"client_id":             {c.clientID},
		"scope":                 {c.scope()},
		"grant_type":            {"client_credentials"},
		"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"},
		"client_assertion":      {assertion},
	}
	u := c.authority.JoinPath(c.tenant, "oauth2", "v2.0", "token").String()
	var r tokenResp
	if err := c.tokenCall(ctx, c.http, func(ctx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(form.Encode()))
		if err == nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		return req, err
	}, &r); err != nil {
		return "", 0, err
	}
	return r.parse("the Entra token endpoint")
}

// fromIMDS asks the VM's managed identity for a Key Vault token. ClientID,
// when set, selects a user-assigned identity.
func (c *client) fromIMDS(ctx context.Context) (string, time.Duration, error) {
	q := url.Values{"api-version": {"2018-02-01"}, "resource": {c.resource()}}
	if c.clientID != "" {
		q.Set("client_id", c.clientID)
	}
	u := c.imds + "?" + q.Encode()
	var r tokenResp
	if err := c.tokenCall(ctx, c.imdsHTTP, func(ctx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err == nil {
			req.Header.Set("Metadata", "true")
		}
		return req, err
	}, &r); err != nil {
		return "", 0, err
	}
	return r.parse("the instance metadata service")
}

// tokenCall sends a token request with the same retries as a vault call. An
// error names the endpoint's error code and description, never the request.
func (c *client) tokenCall(ctx context.Context, hc *http.Client, build func(context.Context) (*http.Request, error), out *tokenResp) error {
	status, raw, _, _, err := c.send(ctx, hc, "token", build)
	if err != nil {
		return err
	}
	_ = json.Unmarshal(raw, out)
	if status/100 != 2 {
		return &oauthError{status: status, code: out.Error, desc: firstLine(out.Description)}
	}
	return nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(line)
}

// send makes one request, retrying a transient answer (429, 5xx, network)
// with backoff, honouring Retry-After up to 10 s. It returns the last answer
// and whether it came from a retry (an earlier attempt may have landed): a
// transport failure is the only error.
func (c *client) send(ctx context.Context, hc *http.Client, op string, build func(context.Context) (*http.Request, error)) (int, []byte, http.Header, bool, error) {
	var (
		status int
		raw    []byte
		hdr    http.Header
		err    error
	)
	retried := httpkv.Retry(ctx, retries, c.backoff, func() (bool, time.Duration) {
		status, raw, hdr, err = c.sendOnce(ctx, hc, build)
		return err != nil || httpkv.Transient(status), httpkv.RetryAfter(hdr, 10*time.Second)
	})
	if err != nil {
		return 0, nil, nil, retried, &kvError{op: op, cause: err}
	}
	return status, raw, hdr, retried, nil
}

func (c *client) sendOnce(ctx context.Context, hc *http.Client, build func(context.Context) (*http.Request, error)) (int, []byte, http.Header, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	req, err := build(ctx)
	if err != nil {
		return 0, nil, http.Header{}, err
	}
	// Only the connection a wrapkey or unwrapkey uses to the vault counts: it
	// is the one a plaintext data key crosses. The identity provider's token
	// exchange shares this client but not that connection, and a sign or a key
	// read moves no data key. The trace records the connection before the body
	// is written, so a lost answer cannot hide it.
	if m, _ := ctx.Value(dekOpKey{}).(*dekOp); m != nil && hc == c.http && strings.EqualFold(req.URL.Host, c.host) {
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), c.dekTrace(m)))
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, nil, http.Header{}, err
	}
	defer resp.Body.Close()
	if m, _ := ctx.Value(dekOpKey{}).(*dekOp); m != nil && m.op == "wrapkey" && hc == c.http && strings.EqualFold(req.URL.Host, c.host) {
		c.complete(m) // a wrap's plaintext went out and an answer came back
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, resp.Header, err
	}
	return resp.StatusCode, raw, resp.Header, nil
}

// call makes one Key Vault call on path (relative to the vault, no leading
// "/", or an absolute nextLink on this vault). The status is returned with a
// nil error for 2xx and 404, which callers interpret; every other answer is a
// *kvError. A 401 fetches a new token (bounded) and retries once; when no new
// token can be had the answer is that token failure, not the 401.
func (c *client) call(ctx context.Context, method, path string, in, out any) (int, error) {
	status, _, err := c.callRetried(ctx, method, path, in, out)
	return status, err
}

// callRetried is call that also reports whether the answer followed a retry
// of the same request: an earlier attempt may have landed unseen, so a 404 to
// a DELETE can mean "my first attempt already deleted it".
func (c *client) callRetried(ctx context.Context, method, path string, in, out any) (int, bool, error) {
	u, err := c.url(path)
	if err != nil {
		return 0, false, err
	}
	var body []byte
	if in != nil {
		if body, err = json.Marshal(in); err != nil {
			return 0, false, fmt.Errorf("key vault %s: encode: %w", method, err)
		}
	}
	op := method + " " + u.Path
	status, raw, used, retried, err := c.authed(ctx, method, u.String(), op, body)
	if err == nil && status == http.StatusUnauthorized {
		refreshed, cause := c.forceRefresh(ctx, used)
		switch {
		case refreshed:
			var again bool
			status, raw, _, again, err = c.authed(ctx, method, u.String(), op, body)
			retried = retried || again
		case cause != nil:
			return 0, retried, cause // the token could not be renewed: transient, and says why
		}
	}
	if err != nil {
		return 0, retried, err
	}
	switch {
	case status == http.StatusNotFound:
		return status, retried, nil
	case status/100 != 2:
		var e struct {
			Error struct {
				Code       string `json:"code"`
				Message    string `json:"message"`
				InnerError struct {
					Code string `json:"code"`
				} `json:"innererror"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		return status, retried, &kvError{op: op, status: status, code: e.Error.Code, msg: firstLine(e.Error.Message), inner: e.Error.InnerError.Code}
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return status, retried, fmt.Errorf("key vault %s: decode: %w", op, err)
		}
	}
	return status, retried, nil
}

func (c *client) authed(ctx context.Context, method, u, op string, body []byte) (int, []byte, string, bool, error) {
	tok, err := c.accessToken(ctx)
	if err != nil {
		return 0, nil, "", false, err
	}
	status, raw, _, retried, err := c.send(ctx, c.http, op, func(ctx context.Context) (*http.Request, error) {
		var r io.Reader
		if body != nil {
			r = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, u, r)
		if err != nil {
			return nil, err
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		return req, nil
	})
	return status, raw, tok, retried, err
}

// sameOrigin reports whether u names the same origin as base: the same scheme,
// host (case-insensitive) and effective port, so a link that spells out the
// default port (https://v.vault.azure.net:443/...) still matches a base that
// omits it. A link carrying userinfo never matches.
func sameOrigin(base, u *url.URL) bool {
	return u.User == nil && u.Scheme == base.Scheme && httpkv.SameHost(u.Hostname(), base.Hostname()) && httpkv.EffectivePort(u) == httpkv.EffectivePort(base)
}

// url resolves path against the vault, adding the API version. An absolute
// URL (a list's nextLink) must name this vault exactly: the bearer token is
// never sent anywhere else.
func (c *client) url(path string) (*url.URL, error) {
	var u *url.URL
	if strings.HasPrefix(path, "https://") || strings.HasPrefix(path, "http://") {
		p, err := url.Parse(path)
		if err != nil || !sameOrigin(c.base, p) {
			return nil, fmt.Errorf("key vault: refusing to follow a link off this vault (%s)", c.base.Host)
		}
		u = p
	} else {
		p, err := url.Parse(path)
		if err != nil {
			return nil, fmt.Errorf("key vault: bad path %q: %w", path, err)
		}
		u = c.base.ResolveReference(&url.URL{Path: "/" + p.Path, RawQuery: p.RawQuery})
	}
	q := u.Query()
	if q.Get("api-version") == "" {
		q.Set("api-version", apiVersion)
		u.RawQuery = q.Encode()
	}
	return u, nil
}
