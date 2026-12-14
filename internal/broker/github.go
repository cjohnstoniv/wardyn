// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bradleyfalzon/ghinstallation/v2"
	gh "github.com/google/go-github/v88/github"

	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// GitHubMinterConfig names the secrets holding the GitHub App credentials.
type GitHubMinterConfig struct {
	// AppIDSecret is the secretstore name holding the numeric App ID (ASCII).
	AppIDSecret string
	// PrivateKeySecret is the secretstore name holding the PEM private key.
	PrivateKeySecret string
	// Transport carries every request the minter makes to GitHub, the App client's and the token clients'. Nil is
	// http.DefaultTransport.
	Transport http.RoundTripper
}

// githubMinter is the production GitHubMinter. It reads the App credentials
// lazily on the first mint, then caches the app-authenticated go-github
// client, so adding App secrets after wardynd started needs no restart. The
// App private key never leaves this process.
type githubMinter struct {
	// store is always the operator namespace: the GitHub App credential is
	// operator-provisioned, not per-member.
	store secretstore.Store
	cfg   GitHubMinterConfig

	mu           sync.Mutex
	appClient    *gh.Client       // nil until the first successful lazy init
	credHash     [32]byte         // sha256(appID||0||pem) appClient was built from
	installByOrg map[string]int64 // cache: owner -> installation id
	// baseURL, when set, overrides the go-github API base URL. Test seam only.
	baseURL string
	// httpTimeout overrides githubClientTimeout. Test seam only; zero means
	// githubClientTimeout.
	httpTimeout time.Duration
}

// githubClientTimeout bounds the WHOLE mint, not each hop: MintInstallationToken
// runs while mint() prepares the credential, so a blackholed api.github.com
// would otherwise hold the mint unbounded. Applied twice — as the http.Client Timeout (per round trip) and as
// the derived ctx (per mint) — so a tighter caller deadline still wins.
const githubClientTimeout = 15 * time.Second

// transport is the round tripper under every GitHub client this minter builds.
func (m *githubMinter) transport() http.RoundTripper {
	if m.cfg.Transport != nil {
		return m.cfg.Transport
	}
	return http.DefaultTransport
}

// timeout returns this minter's HTTP client budget: the test seam when set,
// else the production const.
func (m *githubMinter) timeout() time.Duration {
	if m.httpTimeout > 0 {
		return m.httpTimeout
	}
	return githubClientTimeout
}

// NewGitHubMinter builds a LAZY GitHubMinter: it validates the secret names
// but does NOT read the App credentials until the first mint. When the
// secrets are genuinely absent at mint time the mint fails closed.
func NewGitHubMinter(store secretstore.Store, cfg GitHubMinterConfig) (GitHubMinter, error) {
	if cfg.AppIDSecret == "" || cfg.PrivateKeySecret == "" {
		return nil, errors.New("broker: github minter requires app id and private key secret names")
	}
	return &githubMinter{
		store:        store,
		cfg:          cfg,
		installByOrg: make(map[string]int64),
	}, nil
}

// client returns the app-authenticated go-github client, re-reading the App
// credentials on EVERY mint and rebuilding only when their content hash
// changed — this is what picks up a rotated github-app-id/key without a
// restart. A read failure fails closed and retries next mint.
func (m *githubMinter) client(ctx context.Context) (*gh.Client, error) {
	rctx := secretstore.WithPurpose(ctx, secretstore.PurposeBrokerMint)
	idRaw, err := m.store.Get(rctx, m.cfg.AppIDSecret)
	if err != nil {
		return nil, fmt.Errorf("broker: read github app id secret: %w", err)
	}
	pem, err := m.store.Get(rctx, m.cfg.PrivateKeySecret)
	if err != nil {
		return nil, fmt.Errorf("broker: read github app private key: %w", err)
	}
	h := sha256.New()
	h.Write(idRaw)
	h.Write([]byte{0})
	h.Write(pem)
	hash := [32]byte(h.Sum(nil))

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.appClient != nil && hash == m.credHash {
		return m.appClient, nil
	}
	appID, err := strconv.ParseInt(strings.TrimSpace(string(idRaw)), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("broker: parse github app id: %w", err)
	}
	atr, err := ghinstallation.NewAppsTransport(m.transport(), appID, pem)
	if err != nil {
		return nil, fmt.Errorf("broker: build github apps transport: %w", err)
	}
	opts := []gh.ClientOptionsFunc{gh.WithHTTPClient(&http.Client{Transport: cappedAnswers{atr}, Timeout: m.timeout(), CheckRedirect: sameHostRedirect})}
	if m.baseURL != "" {
		opts = append(opts, gh.WithURLs(&m.baseURL, nil))
	}
	c, err := gh.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("broker: build github client: %w", err)
	}
	if m.appClient != nil {
		// A credential rotation invalidates the per-owner installation-id
		// cache too, rather than self-healing reactively after a 401/404.
		clear(m.installByOrg)
	}
	m.appClient = c
	m.credHash = hash
	return c, nil
}

// MintInstallationToken mints a short-lived installation token scoped to the
// given repositories with the given (already-clamped) permissions. All repos
// must share one owner (installation). ttl is informational only: GitHub
// fixes token TTL at ~1h, so its returned expiry is authoritative.
func (m *githubMinter) MintInstallationToken(ctx context.Context, repos []string, permissions map[string]string, ttl time.Duration) (string, time.Time, error) {
	if len(repos) == 0 {
		return "", time.Time{}, errors.New("broker: github token requires at least one repo")
	}
	owner, names, err := splitRepos(repos)
	if err != nil {
		return "", time.Time{}, err
	}
	// One ceiling for the whole mint (see githubClientTimeout), so
	// VerifyRefRuleset's probe mint is bounded too. Tighter caller deadline still wins.
	ctx, cancel := context.WithTimeout(ctx, m.timeout())
	defer cancel()
	client, err := m.client(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	instID, err := m.installationID(ctx, client, owner, names[0])
	if err != nil {
		return "", time.Time{}, err
	}

	perms, err := toInstallationPermissions(permissions)
	if err != nil {
		return "", time.Time{}, err
	}
	opts := &gh.InstallationTokenOptions{
		Repositories: names,
		Permissions:  perms,
	}
	tok, _, err := client.Apps.CreateInstallationToken(ctx, instID, opts)
	if err != nil {
		m.dropStaleInstallation(client, owner, err)
		return "", time.Time{}, fmt.Errorf("broker: create installation token: %w", err)
	}
	exp := time.Now().Add(defaultMaxTTL)
	if tok.ExpiresAt != nil {
		if t := tok.ExpiresAt.GetTime(); t != nil {
			exp = *t
		}
	}
	return tok.GetToken(), exp, nil
}

// Revoke hands token back to GitHub, authenticated AS THE TOKEN ITSELF —
// hence its own client rather than the app-authenticated one.
//
// WithoutCancel is load-bearing: callers reach this after something already
// went wrong, often with an already-expired ctx — exactly when a live token
// would otherwise linger for GitHub's full ~1h. Empty token is a no-op.
func (m *githubMinter) Revoke(ctx context.Context, token string) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refRevokeTimeout)
	defer cancel()
	return m.revokeWithin(rctx, token)
}

// revokeWithin hands token back under ctx as given: ctx alone bounds the call. Empty token is a no-op.
func (m *githubMinter) revokeWithin(ctx context.Context, token string) error {
	if token == "" {
		return nil
	}
	c, err := m.tokenClient(token)
	if err != nil {
		return fmt.Errorf("broker: build github client for revoke: %w", err)
	}
	if _, err := c.Apps.RevokeInstallationToken(ctx); err != nil {
		return fmt.Errorf("broker: revoke installation token: %w", err)
	}
	return nil
}

// errGitHubRedirect is a GitHub answer that sent a call made with the App's key or an installation token to
// another host.
var errGitHubRedirect = errors.New("broker: github redirected to another host, which is not followed")

// sameHostRedirect is the redirect rule of every GitHub client here: follow one only within the scheme and host the
// first request called (GitHub answers a renamed repository with one), and at most ten. The App client's transport
// signs every request it sends with the App's key, and a token client's sets the token on each, so a redirect to
// any other host would hand that credential to whatever host the answer names.
func sameHostRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 || req.URL.Scheme != via[0].URL.Scheme || req.URL.Host != via[0].URL.Host {
		return errGitHubRedirect
	}
	return nil
}

// tokenClient is a GitHub client authenticated as token, on the sameHostRedirect rule, its answers capped as the
// App client's are.
func (m *githubMinter) tokenClient(token string) (*gh.Client, error) {
	sameHost := &http.Client{Transport: cappedAnswers{m.transport()}, CheckRedirect: sameHostRedirect}
	opts := []gh.ClientOptionsFunc{gh.WithHTTPClient(sameHost), gh.WithAuthToken(token), gh.WithTimeout(m.timeout())}
	if m.baseURL != "" {
		opts = append(opts, gh.WithURLs(&m.baseURL, nil))
	}
	return gh.NewClient(opts...)
}

// githubMaxAnswerBytes bounds the body of every answer the App client and the token clients read, so no answer
// GitHub or anything posing as it sends can hold more than this in memory. The largest real answer these calls get
// is a token answer, which repeats each repository the token covers as a full repository object: about 6 KiB
// each, and a token covers at most 500, so about 3 MiB. A root listing stops at 1,000 entries of under 1 KiB, and
// a repository, an installation, a page of 100 branches or of 100 branch rules is tens of KiB. 16 MiB is over five
// times the largest of them. ReadFile's own cap on a contents answer's body is far below it and still applies
// first; ReadFile reports a contents answer either cap refuses as TooLarge (readContents).
const githubMaxAnswerBytes = 16 << 20

// ErrGitHubAnswerTooLarge fails the read of an answer whose body passes githubMaxAnswerBytes.
var ErrGitHubAnswerTooLarge = errors.New("broker: github answer is larger than any answer this client reads")

// cappedAnswers is a transport whose answers fail their read with ErrGitHubAnswerTooLarge once their body passes
// githubMaxAnswerBytes. The read stops there, and the client closes the connection rather than read the rest. An
// answer whose Content-Length passes the cap fails before any of its body is read, so it fails even when the
// decoder would finish a value before the cap and leave the rest unread. An answer with no length is judged by
// what is read of it.
type cappedAnswers struct{ base http.RoundTripper }

func (t cappedAnswers) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp.Body == nil {
		return resp, err
	}
	if resp.ContentLength > githubMaxAnswerBytes {
		_ = resp.Body.Close()
		return nil, ErrGitHubAnswerTooLarge
	}
	resp.Body = &cappedBody{ReadCloser: resp.Body, left: githubMaxAnswerBytes}
	return resp, nil
}

// cappedBody passes on at most left bytes of its body, and fails every read once the body has more. Each read
// fills p unless the body ends or fails first. The SDK's JSON decoder moves its whole unread buffer on each short
// read while a value is still open, so short reads of one large value cost time that grows with the square of its
// size; under the race detector a value near the cap then takes longer than the read's deadline.
type cappedBody struct {
	io.ReadCloser
	left int64
	over bool
}

func (b *cappedBody) Read(p []byte) (int, error) {
	if b.over {
		return 0, ErrGitHubAnswerTooLarge
	}
	if int64(len(p)) > b.left+1 {
		p = p[:b.left+1]
	}
	var n int
	var err error
	for n < len(p) && err == nil {
		var k int
		k, err = b.ReadCloser.Read(p[n:])
		n += k
	}
	if int64(n) > b.left {
		b.over = true
		return int(b.left), ErrGitHubAnswerTooLarge
	}
	b.left -= int64(n)
	return n, err
}

// ErrGitHubRefused marks a GitHub answer that refused the App (401, 403, 404
// or 422): not installed on the repository, missing the permission, or no
// such repository.
var ErrGitHubRefused = errors.New("broker: github refused the app")

// ListBranches lists repo's ("owner/name") branches: at most limit names, the
// default branch, and whether more exist.
//
// It mints its own token outside mint(), like VerifyRefRuleset: one
// repository, contents:read (what a private repository's branch list needs),
// and nothing else. GitHub fixes an installation token's life at ~1h and it
// cannot be shortened, so the token is handed back once read; that revoke is
// best effort, and a failed one leaves the token live until GitHub expires it.
// The token never leaves this function.
func (m *githubMinter) ListBranches(ctx context.Context, repo string, limit int) ([]string, string, bool, error) {
	owner, names, err := splitRepos([]string{repo})
	if err != nil {
		return nil, "", false, err
	}
	tok, _, err := m.MintInstallationToken(ctx, []string{repo}, map[string]string{"contents": "read"}, defaultMaxTTL)
	if err != nil {
		return nil, "", false, githubRefusal(err)
	}
	defer func() { _ = m.Revoke(ctx, tok) }()
	ctx, cancel := context.WithTimeout(ctx, m.timeout())
	defer cancel()
	c, err := m.tokenClient(tok)
	if err != nil {
		return nil, "", false, fmt.Errorf("broker: build github client: %w", err)
	}
	r, _, err := c.Repositories.Get(ctx, owner, names[0])
	if err != nil {
		return nil, "", false, githubRefusal(err)
	}
	var out []string
	lo := &gh.BranchListOptions{ListOptions: gh.ListOptions{PerPage: 100}}
	for {
		page, resp, err := c.Repositories.ListBranches(ctx, owner, names[0], lo)
		if err != nil {
			return nil, "", false, githubRefusal(err)
		}
		for _, b := range page {
			out = append(out, b.GetName())
		}
		if len(out) >= limit {
			return out[:limit], r.GetDefaultBranch(), len(out) > limit || resp.NextPage != 0, nil
		}
		if resp.NextPage == 0 {
			return out, r.GetDefaultBranch(), false, nil
		}
		lo.Page = resp.NextPage
	}
}

// InstallationPermissions reads the App's own grant on the installation that
// covers repo, through the App-authenticated client: GitHub reports it on the
// installation itself.
func (m *githubMinter) InstallationPermissions(ctx context.Context, repo string) (map[string]string, error) {
	owner, names, err := splitRepos([]string{repo})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, m.timeout())
	defer cancel()
	client, err := m.client(ctx)
	if err != nil {
		return nil, err
	}
	instID, err := m.installationID(ctx, client, owner, names[0])
	if err != nil {
		return nil, err
	}
	inst, _, err := client.Apps.GetInstallation(ctx, instID)
	if err != nil {
		m.dropStaleInstallation(client, owner, err)
		return nil, githubRefusal(fmt.Errorf("broker: read installation for %s: %w", owner, err))
	}
	b, err := json.Marshal(inst.GetPermissions())
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("broker: decode installation permissions: %w", err)
	}
	return out, nil
}

// githubRefusal wraps err in ErrGitHubRefused when GitHub itself answered it
// with a refusal status; any other error passes through unchanged.
func githubRefusal(err error) error {
	var ghErr *gh.ErrorResponse
	if errors.As(err, &ghErr) && ghErr.Response != nil {
		switch ghErr.Response.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusUnprocessableEntity:
			return fmt.Errorf("%w: %w", ErrGitHubRefused, err)
		}
	}
	return err
}

// installationID resolves (and caches) the installation id for owner via the
// repository installation lookup. The lookup runs outside the lock, so a
// rotation can replace client meanwhile: the id is cached only while client is
// still the current one, never under the App that replaced it.
func (m *githubMinter) installationID(ctx context.Context, client *gh.Client, owner, repo string) (int64, error) {
	m.mu.Lock()
	if id, ok := m.installByOrg[owner]; ok {
		m.mu.Unlock()
		return id, nil
	}
	m.mu.Unlock()

	inst, _, err := client.Apps.GetRepositoryInstallation(ctx, owner, repo)
	if err != nil {
		return 0, fmt.Errorf("broker: find installation for %s/%s: %w", owner, repo, err)
	}
	id := inst.GetID()
	if id == 0 {
		return 0, fmt.Errorf("%w: broker: no installation for %s", ErrGitHubRefused, owner)
	}
	m.mu.Lock()
	if m.appClient == client {
		m.installByOrg[owner] = id
	}
	m.mu.Unlock()
	return id, nil
}

// dropStaleInstallation forgets owner's cached installation id when err, an
// answer to a call made through client, says it no longer resolves, so the NEXT
// call re-resolves it. A rotation's replaced client drops nothing: the cache
// then holds the new App's ids.
func (m *githubMinter) dropStaleInstallation(client *gh.Client, owner string, err error) {
	if isStaleInstallation(err) {
		m.mu.Lock()
		if m.appClient == client {
			delete(m.installByOrg, owner)
		}
		m.mu.Unlock()
	}
}

// isStaleInstallation reports whether err is a GitHub 401/404 response — what
// GitHub returns for an installation id that no longer resolves.
func isStaleInstallation(err error) bool {
	var ghErr *gh.ErrorResponse
	if !errors.As(err, &ghErr) || ghErr.Response == nil {
		return false
	}
	switch ghErr.Response.StatusCode {
	case http.StatusUnauthorized, http.StatusNotFound:
		return true
	default:
		return false
	}
}

// githubErrClass names a failed GitHub call for a log line by its kind alone, one of a closed set, with GitHub's answer
// status (0 when none came back), as listCredErrClass names a secret store's. GitHub's message and errors, and any
// body a proxy in the way answered with, are the provider's own text and can echo what the call carried, so a log
// line takes these two and never err itself.
func githubErrClass(err error) (class string, status int) {
	var (
		ghErr    *gh.ErrorResponse
		rateErr  *gh.RateLimitError
		abuseErr *gh.AbuseRateLimitError
		netErr   net.Error
	)
	switch {
	case errors.As(err, &rateErr):
		return "github_rate_limited", respStatus(rateErr.Response)
	case errors.As(err, &abuseErr):
		return "github_secondary_rate_limited", respStatus(abuseErr.Response)
	case errors.As(err, &ghErr):
		return "github_status", respStatus(ghErr.Response)
	case errors.Is(err, errGitHubRedirect):
		return "redirect_refused", 0
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout", 0
	case errors.Is(err, context.Canceled):
		return "canceled", 0
	case errors.As(err, &netErr):
		return "transport", 0
	}
	return "other", 0
}

// respStatus is r's status code, 0 for no response.
func respStatus(r *http.Response) int {
	if r == nil {
		return 0
	}
	return r.StatusCode
}

// splitRepos validates "owner/name" form (exactly two segments; a GitHub repo
// name cannot contain "/"), requires a single shared owner, and returns owner
// plus bare names. Gates both policy-write validation and minting, and must
// agree with githubScopeRepos (api package) or a bad shape could dispatch a
// run with neither the broker route nor the injected host deny. Entries are trimmed as
// githubScopeRepos trims them, and owners compare case-insensitively, as GitHub does.
func splitRepos(repos []string) (owner string, names []string, err error) {
	for _, r := range repos {
		parts := strings.Split(strings.TrimSpace(r), "/")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return "", nil, fmt.Errorf("broker: repo %q is not in owner/name form", r)
		}
		if owner == "" {
			owner = parts[0]
		} else if !strings.EqualFold(owner, parts[0]) {
			return "", nil, fmt.Errorf("broker: all repos in one grant must share an owner (got %q and %q)", owner, parts[0])
		}
		names = append(names, parts[1])
	}
	return owner, names, nil
}

// ValidateGitHubScopeShape rejects a github_token grant scope that mintGitHub
// would refuse at mint time — shape only (owner/name repos sharing one owner;
// recognized permission keys), using the same predicates minting uses so the
// two can never drift apart. The permissions ceiling is separately enforced
// by clampGitHubPermissions before minting.
//
// An empty scope is valid: eligible_grants are templates and the run supplies
// the concrete repos.
func ValidateGitHubScopeShape(scope json.RawMessage) error {
	if len(scope) == 0 {
		return nil
	}
	var sc githubScope
	if err := json.Unmarshal(scope, &sc); err != nil {
		return fmt.Errorf("broker: decode github scope: %w", err)
	}
	if sc.API || len(sc.Capabilities) > 0 {
		return errors.New("broker: api and capabilities are set only by the GitHub CLI component, never by a policy")
	}
	if _, _, err := splitRepos(sc.Repos); err != nil {
		return err
	}
	if sc.ReadRefs != nil {
		if err := types.ValidateGitHubReadRefs(*sc.ReadRefs); err != nil {
			return fmt.Errorf("broker: github scope read_refs: %w", err)
		}
	}
	_, err := toInstallationPermissions(sc.Permissions)
	return err
}

// toInstallationPermissions maps a string->string permission map onto the
// typed go-github struct via a JSON round-trip, so permission names track
// go-github's json tags rather than a hand-written switch over ~100 fields.
func toInstallationPermissions(perms map[string]string) (*gh.InstallationPermissions, error) {
	if len(perms) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(perms)
	if err != nil {
		return nil, fmt.Errorf("broker: encode permissions: %w", err)
	}
	var ip gh.InstallationPermissions
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields() // reject perms GitHub would not recognize (fail closed)
	if err := dec.Decode(&ip); err != nil {
		return nil, fmt.Errorf("broker: unknown github permission in scope: %w", err)
	}
	return &ip, nil
}
