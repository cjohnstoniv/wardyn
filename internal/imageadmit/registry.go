// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package imageadmit checks container image signatures before a run starts. This file is the registry
// client: it reads manifests, referrers, legacy cosign tags and blobs from an OCI distribution registry.
package imageadmit

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/distribution/reference"
)

// Bounds on what one check will read from a registry.
const (
	MaxManifestBytes = 4 << 20 // a manifest or index
	MaxBlobBytes     = 1 << 20 // one signature or bundle blob
	MaxReferrers     = 64      // referrer descriptors returned
	MaxReferrerPages = 8       // pages of one referrers listing that are read
	// MaxReferrerBytes bounds all pages of one referrers listing together.
	MaxReferrerBytes = 8 << 20
	MaxRedirects     = 3
	maxTokenBytes    = 64 << 10
	defaultTimeout   = 20 * time.Second
)

const (
	ociIndex       = "application/vnd.oci.image.index.v1+json"
	ociManifest    = "application/vnd.oci.image.manifest.v1+json"
	dockerList     = "application/vnd.docker.distribution.manifest.list.v2+json"
	dockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
)

var (
	// ErrNotFound is a 404 for what was asked. Whether that means "unsigned" is the caller's call.
	ErrNotFound = errors.New("not found in the registry")
	// ErrDigestMismatch means bytes did not hash to the digest they were asked for or announced.
	ErrDigestMismatch = errors.New("content does not match its digest")
	// ErrMalformed means the registry answered a referrers index that does not parse: its content, not an outage.
	ErrMalformed = errors.New("not a valid referrers index")
	// ErrIncomplete accompanies the descriptors Referrers did read when it could not read the listing to its end:
	// a later page did not parse or was missing, a Link led off the registry's origin, a page, byte or descriptor
	// limit was reached with another page named, or matching descriptors were left out for the descriptor limit.
	// What was read is still returned; an absence of a signature among it is not proof of one.
	ErrIncomplete = errors.New("the referrers listing was not read to its end")
	// ErrTooLarge means a response exceeded its bound.
	ErrTooLarge = errors.New("response larger than its bound")

	sha256Re = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// Cause says why a registry could not be read, for the admission "unavailable" sentence.
type Cause string

const (
	CauseUnauthorized Cause = "unauthorized" // 401
	CauseForbidden    Cause = "forbidden"    // 403
	CauseUnreachable  Cause = "unreachable"  // connect or DNS failure
	CauseTLS          Cause = "tls"          // certificate not trusted
	CauseTimeout      Cause = "timeout"
	CauseServer       Cause = "server"    // 5xx, 429 or an unexpected status
	CauseRefused      Cause = "refused"   // a target the client will not contact
	CauseAuthFile     Cause = "auth_file" // the registry auth file could not be read when a credential was asked for
)

// Unavailable is a registry read that failed for a reason outside the image's content.
// Host is the host that answered or was refused (it can be a token realm or a redirect's destination, which the
// registry chose); Registry is the one the image ref names. Only Registry is ever printed. It never carries a
// credential.
type Unavailable struct {
	Cause         Cause
	Host          string
	Registry      string
	HasCredential bool // a credential for Registry was configured (meaningful for CauseUnauthorized)
	Withheld      bool // the 401 came from another origin a redirect led to, where Registry's credential is never sent
	Err           error
}

func (u *Unavailable) Error() string {
	switch u.Cause {
	case CauseUnauthorized:
		if u.Withheld {
			return "checking images from " + u.Registry + " got 401 from an address it redirected to, where its credential is not sent"
		}
		if !u.HasCredential {
			return "checking images from " + u.Registry + " got 401 and no credential is configured for it"
		}
		return "checking images from " + u.Registry + " got 401 for the configured credential"
	case CauseForbidden:
		return "checking images from " + u.Registry + " got 403"
	case CauseTLS:
		return fmt.Sprintf("a TLS certificate met while checking images from %s is not trusted", u.Registry)
	case CauseTimeout:
		return fmt.Sprintf("checking images from %s got no answer in time", u.Registry)
	case CauseRefused:
		if reason := u.ownReason(); reason != "" {
			return fmt.Sprintf("%s was not contacted: %s", u.Registry, reason)
		}
		return u.Registry + " was not contacted: it or an address it named is not one Wardyn contacts"
	case CauseAuthFile:
		return fmt.Sprintf("the credential for %s could not be looked up: %v", u.Registry, u.Err)
	}
	if reason := u.ownReason(); reason != "" {
		return fmt.Sprintf("%s could not be read: %s", u.Registry, reason)
	}
	return u.Registry + " could not be read"
}

// ownReason is Err's text when this package wrote all of it (a status code, a token realm refused before any
// request, the auth file's error); "" for a transport error, whose text holds the URL and addresses a redirect
// or realm named.
func (u *Unavailable) ownReason() string {
	var al authLookupError
	if errors.As(u.Err, &al) {
		return al.Error()
	}
	var ue *url.Error
	if u.Err == nil || u.Cause == CauseUnreachable || errors.As(u.Err, &ue) {
		return ""
	}
	return u.Err.Error()
}

// authLookupError is the auth file failing for a redirect destination. Its text is the auth file's error, never
// the destination, which the registry chose.
type authLookupError struct{ err error }

func (e authLookupError) Error() string {
	return "reading the credential for a redirect destination: " + e.err.Error()
}
func (e authLookupError) Unwrap() error { return e.err }

func (u *Unavailable) Unwrap() error { return u.Err }

// Ref names a repository on a registry, optionally with a tag or digest.
type Ref struct {
	Registry string // host or host:port, as dialled
	Repo     string
	Tag      string
	Digest   string // sha256:<hex>
}

// ParseRef parses a Docker-style reference. docker.io maps to registry-1.docker.io.
func ParseRef(s string) (Ref, error) {
	n, err := reference.ParseNormalizedNamed(s)
	if err != nil {
		return Ref{}, err
	}
	r := Ref{Registry: strings.ToLower(reference.Domain(n)), Repo: reference.Path(n)}
	if r.Registry == "docker.io" {
		r.Registry = "registry-1.docker.io"
	}
	if t, ok := n.(reference.Tagged); ok {
		r.Tag = t.Tag()
	}
	if d, ok := n.(reference.Digested); ok {
		r.Digest = d.Digest().String()
		if !sha256Re.MatchString(r.Digest) {
			return Ref{}, fmt.Errorf("only sha256 digests are supported, got %q", r.Digest)
		}
	}
	return r, nil
}

// Descriptor is an OCI content descriptor.
type Descriptor struct {
	MediaType    string            `json:"mediaType"`
	Digest       string            `json:"digest"`
	Size         int64             `json:"size"`
	ArtifactType string            `json:"artifactType,omitempty"`
	Annotations  map[string]string `json:"annotations,omitempty"`
	// Platform is what an index says of an image it lists; nil for any other descriptor.
	Platform *Platform `json:"platform,omitempty"`
}

// Platform is the operating system and architecture an index entry names.
type Platform struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
	Variant      string `json:"variant,omitempty"`
}

// Manifest is a parsed image manifest or index. Digest is computed from Raw, never taken from a header.
type Manifest struct {
	Digest       string
	MediaType    string
	ArtifactType string
	Raw          []byte
	// ContentType is the media type the registry answered with and BodyMediaType the one the body names; MediaType is
	// the body's, else the answer's.
	ContentType, BodyMediaType string
	Config                     Descriptor
	Layers                     []Descriptor
	Manifests                  []Descriptor
	Annotations                map[string]string
}

// RegistryOptions configures a RegistryClient.
type RegistryOptions struct {
	// Base is the transport to copy; it should be http.DefaultTransport after the daemon's trusted CA pool and
	// forward proxy were installed on it. Nil uses http.DefaultTransport.
	Base *http.Transport
	// Auth supplies credentials; nil means anonymous.
	Auth CredentialSource
	// Timeout bounds one HTTP exchange; zero means 20 s. The caller's context bounds the whole check.
	Timeout time.Duration
}

// RegistryClient reads an OCI distribution registry. https only; it follows at most three redirects and never
// carries Authorization across an origin change.
type RegistryClient struct {
	hc   *http.Client
	auth CredentialSource

	mu     sync.Mutex
	tokens map[string]cachedToken
}

type cachedToken struct {
	header  string
	expires time.Time
}

// NewRegistryClient returns a client whose dials are guarded (see guardedTransport).
func NewRegistryClient(o RegistryOptions) *RegistryClient {
	return newRegistryClient(o, defaultGuard())
}

func newRegistryClient(o RegistryOptions, g *targetGuard) *RegistryClient {
	base := o.Base
	if base == nil {
		base, _ = http.DefaultTransport.(*http.Transport)
	}
	if base == nil {
		base = &http.Transport{}
	}
	if o.Timeout == 0 {
		o.Timeout = defaultTimeout
	}
	c := &RegistryClient{auth: o.Auth, tokens: map[string]cachedToken{}}
	c.hc = &http.Client{Transport: guardedTransport(base, g), Timeout: o.Timeout, CheckRedirect: c.checkRedirect}
	return c
}

// checkRedirect refuses a non-https destination and a fourth hop. On ANY origin change (scheme, host
// including subdomains, port) Authorization is dropped and only a credential configured for the new
// destination is added, so a blob redirect to a CDN never carries the registry's token.
func (c *RegistryClient) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > MaxRedirects {
		return fmt.Errorf("stopped after %d redirects", MaxRedirects)
	}
	if req.URL.Scheme != "https" {
		return fmt.Errorf("%w: a redirect to an address that is not https", ErrRefusedTarget)
	}
	if req.Context().Value(identityReadKey{}) != nil {
		return fmt.Errorf("%w: the registry redirected a read made with the workload identity", ErrRefusedTarget)
	}
	if req.Context().Value(tokenRequestKey{}) != nil && originOf(req.URL) != originOf(via[len(via)-1].URL) {
		// A token request carries the registry's credential (a Basic header or a refresh token in the body,
		// which a 307 or 308 replays). It is never followed to another origin.
		return fmt.Errorf("%w: the token realm redirected to another origin", ErrRefusedTarget)
	}
	// Go copies the ORIGINAL request's headers onto every hop and keeps Authorization for subdomains and across
	// ports, so the copied header is never trusted. Each hop's Authorization is rebuilt from what is approved
	// for that exact origin: the header this client set for it (a Bearer from its own realm, a Basic it chose),
	// else the credential configured for it.
	req.Header.Del("Authorization")
	dest := originOf(req.URL)
	if g, ok := req.Context().Value(authzGrantKey{}).(authzGrant); ok && g.origin == dest {
		req.Header.Set("Authorization", g.header)
		return nil
	}
	if c.auth != nil {
		a, ok, err := c.auth.Lookup(normalizeHost(req.URL.Host))
		if err != nil {
			// Not an anonymous request: the destination may expect the credential that could not be read.
			return authLookupError{err}
		}
		if ok && a.Username != "" {
			req.SetBasicAuth(a.Username, a.Password)
		}
	}
	return nil
}

// authzGrant is an Authorization value this client set for one origin; redirects inherit it in the request context
// and reuse it only for that same origin.
type authzGrant struct{ origin, header string }

type authzGrantKey struct{}

// tokenRequestKey marks a request to a token realm in its context, which redirects inherit.
type tokenRequestKey struct{}

// identityReadKey marks a read of the repository a workload identity serves (repositoryTokenSource). Such a read
// follows no redirect: a same-origin redirect keeps the identity's bearer, and could carry it to another
// repository.
type identityReadKey struct{}

func originOf(u *url.URL) string {
	p := u.Port()
	if p == "" {
		p = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	return u.Scheme + "://" + strings.ToLower(u.Hostname()) + ":" + p
}

// Manifest fetches the manifest or index a ref names, by digest when it has one, else by tag (default latest),
// and computes its digest from the bytes. A Docker-Content-Digest header that disagrees, or a digest ref the
// bytes do not hash to, is refused.
func (c *RegistryClient) Manifest(ctx context.Context, ref Ref) (*Manifest, error) {
	id := ref.Digest
	if id == "" {
		if id = ref.Tag; id == "" {
			id = "latest"
		}
	}
	accept := strings.Join([]string{ociIndex, ociManifest, dockerList, dockerManifest}, ", ")
	body, hdr, err := c.fetch(ctx, ref, "manifests/"+id, nil, accept, MaxManifestBytes)
	if err != nil {
		return nil, err
	}
	return parseManifest(body, hdr, ref.Digest)
}

// ParseManifest is a registry's answer read as a Manifest: body, the Content-Type it came with and the digest asked for
// ("" for none). Its digest is computed from body.
func ParseManifest(body []byte, contentType, wantDigest string) (*Manifest, error) {
	return parseManifest(body, http.Header{"Content-Type": []string{contentType}}, wantDigest)
}

func parseManifest(body []byte, hdr http.Header, wantDigest string) (*Manifest, error) {
	got := sum256(body)
	if wantDigest != "" && got != wantDigest {
		// The digest asked for is not repeated: for a referrer it is a descriptor the registry served.
		return nil, fmt.Errorf("%w: the bytes are %s, not the digest asked for", ErrDigestMismatch, got)
	}
	if h := hdr.Get("Docker-Content-Digest"); strings.HasPrefix(h, "sha256:") && h != got {
		// The announced value is not repeated: a registry that was sent a Basic credential could echo it here.
		return nil, fmt.Errorf("%w: the registry announced another digest, the bytes are %s", ErrDigestMismatch, got)
	}
	var j struct {
		MediaType    string            `json:"mediaType"`
		ArtifactType string            `json:"artifactType"`
		Config       Descriptor        `json:"config"`
		Layers       []Descriptor      `json:"layers"`
		Manifests    []Descriptor      `json:"manifests"`
		Annotations  map[string]string `json:"annotations"`
	}
	if err := json.Unmarshal(body, &j); err != nil {
		return nil, fmt.Errorf("%w: manifest %s is not JSON", ErrManifestShape, got)
	}
	mt := j.MediaType
	ct, _, _ := strings.Cut(hdr.Get("Content-Type"), ";")
	ct = strings.TrimSpace(ct)
	if mt == "" {
		mt = ct
	}
	return &Manifest{Digest: got, MediaType: mt, ContentType: ct, BodyMediaType: j.MediaType, ArtifactType: j.ArtifactType, Raw: body, Config: j.Config,
		Layers: j.Layers, Manifests: j.Manifests, Annotations: j.Annotations}, nil
}

// Referrers lists the manifests that name subject, through the referrers API and, when the registry answers
// 404, the tag schema (sha256-<hex>). A non-empty artifactType filters, client-side as well, because the
// fallback and some registries ignore the query. A referrers listing is followed through its Link (rel="next")
// pages, resolved against the URL that answered the last page and followed only while the answer and the next page
// stay on the origin the registry was asked at; at most MaxReferrerPages and MaxReferrerBytes in all, and at most
// MaxReferrers descriptors are returned. When the listing cannot be read to its end (see ErrIncomplete) the
// descriptors read so far are returned with that error.
func (c *RegistryClient) Referrers(ctx context.Context, ref Ref, subject, artifactType string) ([]Descriptor, error) {
	if !sha256Re.MatchString(subject) {
		return nil, fmt.Errorf("subject %q is not a sha256 digest", subject)
	}
	var q url.Values
	if artifactType != "" {
		q = url.Values{"artifactType": {artifactType}}
	}
	origin := c.registryURL(ref, "referrers/"+subject, q)
	body, hdr, final, err := c.fetchURL(ctx, ref, origin, ociIndex, MaxManifestBytes)
	if errors.Is(err, ErrNotFound) {
		body, hdr, err = c.fetch(ctx, ref, "manifests/"+tagOf(subject), nil, ociIndex, MaxManifestBytes)
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		final = nil // the tag schema has no pages
	}
	var out []Descriptor
	read := int64(0)
	cut := false // a matching descriptor was left out for MaxReferrers
	for page := 1; ; page++ {
		if err != nil {
			if page > 1 && errors.Is(err, ErrNotFound) { // a page the registry named is missing
				return out, fmt.Errorf("%w: page %d is missing", ErrIncomplete, page)
			}
			if page > 1 && errors.Is(err, ErrTooLarge) {
				return out, fmt.Errorf("%w: page %d is over the byte bound", ErrIncomplete, page)
			}
			return nil, err
		}
		read += int64(len(body))
		m, perr := parseManifest(body, hdr, "")
		if perr != nil {
			if page > 1 { // the descriptors of the pages before it still count
				return out, fmt.Errorf("%w: page %d: %w", ErrIncomplete, page, ErrMalformed)
			}
			return nil, fmt.Errorf("%w: %w", ErrMalformed, perr)
		}
		for _, d := range m.Manifests {
			if artifactType != "" && d.ArtifactType != artifactType {
				continue
			}
			if len(out) < MaxReferrers {
				out = append(out, d)
			} else {
				cut = true
			}
		}
		next, named := nextPage(origin, final, hdr)
		switch {
		case !named && cut:
			return out, fmt.Errorf("%w: more than %d referrers named", ErrIncomplete, MaxReferrers)
		case !named:
			return out, nil
		case next == nil:
			return out, fmt.Errorf("%w: the next page is not on the registry's origin", ErrIncomplete)
		case len(out) >= MaxReferrers || page >= MaxReferrerPages || read >= MaxReferrerBytes:
			return out, fmt.Errorf("%w: a limit was reached with another page named", ErrIncomplete)
		}
		body, hdr, final, err = c.fetchURL(ctx, ref, next, ociIndex, min(MaxManifestBytes, MaxReferrerBytes-read))
	}
}

// nextPage is the page the response's Link header names as rel="next", and whether it names one. The link is
// resolved against final, the URL that answered (after any redirect), and is returned only while both final and the
// page stay on the origin of first, the URL the registry was asked at: the registry's credential is not another
// origin's, and a link must not steer the check to a host the registry did not choose. A link that does not parse,
// or leads off that origin, is named and nil.
func nextPage(first, final *url.URL, hdr http.Header) (*url.URL, bool) {
	if first == nil || final == nil {
		return nil, false
	}
	for _, h := range hdr.Values("Link") {
		target, found, malformed := linkNext(h)
		if malformed {
			return nil, true // a Link that cannot be read may hide the next page: the listing is not known to end
		}
		if !found {
			continue
		}
		if originOf(final) != originOf(first) {
			return nil, true
		}
		t, err := url.Parse(strings.TrimSpace(target))
		if err != nil {
			return nil, true
		}
		if t = final.ResolveReference(t); originOf(t) != originOf(first) {
			return nil, true
		}
		return t, true
	}
	return nil, false
}

// linkNext is the target of the first link-value of an RFC 8288 Link header whose rel names "next". The parameters'
// quoted strings may hold commas, semicolons and escaped quotes, which do not end a link-value or a parameter.
// Parameters follow the grammar: a token name, then optionally '=' and a token or a quoted string, which is not
// optional once '=' is there; a valueless extension parameter is fine. found is false for a header that names no
// next relation, and malformed is true, apart from that, for one that does not parse: the two are not the same, since a header that cannot be read may hide a next page.
func linkNext(h string) (target string, found, malformed bool) {
	i := 0
	for {
		for i < len(h) && (isLinkSpace(h[i]) || h[i] == ',') {
			i++
		}
		if i >= len(h) {
			return "", false, false
		}
		if h[i] != '<' {
			return "", false, true
		}
		end := strings.IndexByte(h[i:], '>')
		if end < 0 {
			return "", false, true
		}
		target := h[i+1 : i+end]
		i += end + 1
		next, relSeen := false, false
		for {
			i = skipLinkSpace(h, i)
			if i >= len(h) || h[i] == ',' {
				break
			}
			if h[i] != ';' {
				return "", false, true
			}
			name, val, hasValue, after, ok := linkParam(h, i+1)
			if !ok {
				return "", false, true
			}
			i = after
			if name != "rel" || relSeen {
				continue
			}
			relSeen = true
			rels := strings.Fields(val)
			if !hasValue || len(rels) == 0 { // rel names at least one relation type: bare or empty is unreadable
				return "", false, true
			}
			for _, f := range rels {
				if strings.EqualFold(f, "next") {
					next = true
				}
			}
		}
		if !relSeen { // RFC 8288 section 3.3: every link-value carries a rel; one without cannot be told from a hidden next page
			return "", false, true
		}
		if next {
			return target, true, false
		}
	}
}

// linkParam reads one link-param of h starting at i, just past its ';': a token name, then an optional '=' with a
// token or quoted-string value. It returns the lower-cased name, the value, whether an '=' was present, and the
// index after the param; ok is false when the param is malformed.
func linkParam(h string, i int) (name, val string, hasValue bool, after int, ok bool) {
	i = skipLinkSpace(h, i)
	start := i
	for i < len(h) && isTchar(h[i]) {
		i++
	}
	if i == start { // a parameter name is a token: not empty, not '='
		return "", "", false, i, false
	}
	name = strings.ToLower(h[start:i])
	i = skipLinkSpace(h, i)
	if i >= len(h) || h[i] != '=' {
		return name, "", false, i, true
	}
	i = skipLinkSpace(h, i+1)
	if i < len(h) && h[i] == '"' {
		var b strings.Builder
		for i++; i < len(h) && h[i] != '"'; i++ {
			if h[i] == '\\' && i+1 < len(h) {
				i++
			}
			b.WriteByte(h[i])
		}
		if i >= len(h) {
			return "", "", false, i, false
		}
		return name, b.String(), true, i + 1, true
	}
	start = i
	for i < len(h) && isTchar(h[i]) {
		i++
	}
	if i == start { // a value after '=' is a token or a quoted string, and is not optional
		return "", "", false, i, false
	}
	return name, h[start:i], true, i, true
}

func isLinkSpace(c byte) bool { return c == ' ' || c == '\t' }

func skipLinkSpace(h string, i int) int {
	for i < len(h) && isLinkSpace(h[i]) {
		i++
	}
	return i
}

// isTchar is a character of an HTTP token (RFC 9110 section 5.6.2), the grammar of a Link parameter's name and
// of its unquoted value.
func isTchar(c byte) bool {
	switch {
	case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		return true
	}
	return strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0
}

// LegacyTag fetches the cosign tag manifest sha256-<hex><suffix> for subject; suffix is ".sig" or ".att".
// The layers carry the payloads and the signature, certificate and bundle annotations.
func (c *RegistryClient) LegacyTag(ctx context.Context, ref Ref, subject, suffix string) (*Manifest, error) {
	if !sha256Re.MatchString(subject) {
		return nil, fmt.Errorf("subject %q is not a sha256 digest", subject)
	}
	if suffix != ".sig" && suffix != ".att" {
		return nil, fmt.Errorf("legacy tag suffix %q is not .sig or .att", suffix)
	}
	body, hdr, err := c.fetch(ctx, ref, "manifests/"+tagOf(subject)+suffix, nil, ociManifest+", "+dockerManifest, MaxManifestBytes)
	if err != nil {
		return nil, err
	}
	return parseManifest(body, hdr, "")
}

// Blob fetches the blob d describes (at most MaxBlobBytes) and verifies size and digest before returning it.
func (c *RegistryClient) Blob(ctx context.Context, ref Ref, d Descriptor) ([]byte, error) {
	if !sha256Re.MatchString(d.Digest) {
		return nil, errors.New("a blob descriptor's digest is not sha256")
	}
	if d.Size < 0 || d.Size > MaxBlobBytes {
		return nil, fmt.Errorf("%w: blob %s is %d bytes, the bound is %d", ErrTooLarge, d.Digest, d.Size, MaxBlobBytes)
	}
	body, _, err := c.fetch(ctx, ref, "blobs/"+d.Digest, nil, "", d.Size)
	if err != nil {
		return nil, err
	}
	if int64(len(body)) != d.Size || sum256(body) != d.Digest {
		return nil, fmt.Errorf("%w: blob %s", ErrDigestMismatch, d.Digest)
	}
	return body, nil
}

func tagOf(digest string) string { return "sha256-" + strings.TrimPrefix(digest, "sha256:") }

func sum256(b []byte) string { h := sha256.Sum256(b); return "sha256:" + hex.EncodeToString(h[:]) }

// fetch GETs https://<registry>/v2/<repo>/<path>, answering a 401 challenge once.
func (c *RegistryClient) fetch(ctx context.Context, ref Ref, path string, q url.Values, accept string, limit int64) ([]byte, http.Header, error) {
	body, hdr, _, err := c.fetchURL(ctx, ref, c.registryURL(ref, path, q), accept, limit)
	return body, hdr, err
}

func (c *RegistryClient) registryURL(ref Ref, path string, q url.Values) *url.URL {
	u := &url.URL{Scheme: "https", Host: ref.Registry, Path: "/v2/" + ref.Repo + "/" + path}
	if q != nil {
		u.RawQuery = q.Encode()
	}
	return u
}

// fetchURL GETs u, answering a 401 challenge once. It also returns the URL that answered, after any redirect.
func (c *RegistryClient) fetchURL(ctx context.Context, ref Ref, u *url.URL, accept string, limit int64) ([]byte, http.Header, *url.URL, error) {
	scope := "repository:" + ref.Repo + ":pull"
	// One choice of credential per read: a reload of the auth file during it takes effect on the next read.
	ch := c.choose(ref)
	src := ch.src
	key := tokenKey(src, ref.Registry, scope)
	authz := c.cachedToken(key)
	if src != nil {
		ctx = context.WithValue(ctx, identityReadKey{}, true)
	}
	for attempt := 0; ; attempt++ {
		rctx := ctx
		if authz != "" {
			rctx = context.WithValue(ctx, authzGrantKey{}, authzGrant{origin: originOf(u), header: authz})
		}
		req, err := http.NewRequestWithContext(rctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, nil, nil, err
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		if authz != "" {
			req.Header.Set("Authorization", authz)
		}
		resp, err := c.hc.Do(req)
		if err != nil {
			return nil, nil, nil, classify(err, ref.Registry, ref.Registry)
		}
		if resp.StatusCode == http.StatusUnauthorized && originOf(resp.Request.URL) != originOf(u) {
			// A redirect led to another origin and it sent the challenge, on the first request or after the
			// registry accepted its credential. The registry's credential is not that origin's and was not sent
			// there: answering would hand it to a realm the registry never chose.
			resp.Body.Close()
			un := ch.unavailable(CauseUnauthorized, resp.Request.URL.Host, ref, nil)
			un.Withheld = true
			return nil, nil, nil, un
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			if src != nil && authz != "" {
				// The registry rejected the identity's token before its expiry: forget it, so the one retry
				// below mints another.
				c.dropToken(key, authz)
				src.invalidate(strings.TrimPrefix(authz, "Bearer "), false)
			}
			challenge := resp.Header.Values("Www-Authenticate")
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
			resp.Body.Close()
			if authz, err = c.authorize(ctx, ref, challenge, scope, ch); err != nil {
				return nil, nil, nil, err
			}
			if authz != "" {
				continue
			}
			return nil, nil, nil, ch.unavailable(CauseUnauthorized, ref.Registry, ref, nil)
		}
		if resp.StatusCode == http.StatusUnauthorized && src != nil && authz != "" {
			// The token just minted for the retry was refused too: forget it and its refresh token, so the next
			// read exchanges the identity again and a role granted since is used without a restart.
			c.dropToken(key, authz)
			src.invalidate(strings.TrimPrefix(authz, "Bearer "), true)
		}
		final := resp.Request.URL
		body, hdr, err := c.finish(resp, ref, limit, ch)
		return body, hdr, final, err
	}
}

func (c *RegistryClient) finish(resp *http.Response, ref Ref, limit int64, ch credChoice) ([]byte, http.Header, error) {
	defer resp.Body.Close()
	answered := resp.Request.URL.Host
	switch {
	case resp.StatusCode == http.StatusOK:
		body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if err != nil {
			return nil, nil, classify(err, answered, ref.Registry)
		}
		if int64(len(body)) > limit {
			return nil, nil, fmt.Errorf("%w: more than %d bytes from %s", ErrTooLarge, limit, ref.Registry)
		}
		return body, resp.Header, nil
	case resp.StatusCode == http.StatusNotFound:
		return nil, nil, ErrNotFound
	case resp.StatusCode == http.StatusUnauthorized:
		return nil, nil, ch.unavailable(CauseUnauthorized, answered, ref, nil)
	case resp.StatusCode == http.StatusForbidden:
		return nil, nil, ch.unavailable(CauseForbidden, answered, ref, nil)
	}
	return nil, nil, ch.unavailable(CauseServer, answered, ref, fmt.Errorf("status %d", resp.StatusCode))
}

// unavailable is the read's failure, its HasCredential from the read's own credential choice.
func (ch credChoice) unavailable(cause Cause, host string, ref Ref, err error) *Unavailable {
	has := ch.src != nil || (ch.have && (ch.cred.Username != "" || ch.cred.IdentityToken != ""))
	return &Unavailable{Cause: cause, Host: host, Registry: ref.Registry, HasCredential: has, Err: err}
}

// credChoice is the credential one read uses, chosen once at its start: the auth file's entry for the registry
// (or the error looking it up), and src, the source that mints the token with a workload identity (ACRIdentity)
// when the read is one of the repository it serves and the file has no static credential (basic or
// identitytoken) for the host and could be read. With src the read is an identity read; else an ordinary one.
type credChoice struct {
	cred RegistryAuth
	have bool
	err  error
	src  repositoryTokenSource
}

func (c *RegistryClient) choose(ref Ref) credChoice {
	var ch credChoice
	if c.auth == nil {
		return ch
	}
	host := normalizeHost(ref.Registry)
	ch.cred, ch.have, ch.err = c.auth.Lookup(host)
	src, ok := c.auth.(repositoryTokenSource)
	static := ch.have && (ch.cred.Username != "" || ch.cred.IdentityToken != "")
	if ok && ch.err == nil && !static && src.serves(host, ref.Repo) {
		ch.src = src
	}
	return ch
}

// tokenKey is the token cache's key for a read of registry with scope: an identity read's tokens are kept apart
// from a static credential's, so neither is ever sent for the other.
func tokenKey(identity repositoryTokenSource, registry, scope string) string {
	if identity != nil {
		return "identity|" + registry + "|" + scope
	}
	return registry + "|" + scope
}

// classify maps a transport error to an Unavailable for registry, the one the image ref names. A caller's
// cancellation is returned as is.
func classify(err error, fallbackHost, registry string) error {
	host := fallbackHost
	var ue *url.Error
	if errors.As(err, &ue) {
		if u, perr := url.Parse(ue.URL); perr == nil && u.Host != "" {
			host = u.Host
		}
	}
	u := &Unavailable{Host: host, Registry: registry, Err: err, Cause: CauseUnreachable}
	var (
		unknownCA *x509.UnknownAuthorityError
		hostErr   x509.HostnameError
		invalid   x509.CertificateInvalidError
		verify    *tls.CertificateVerificationError
		nerr      net.Error
	)
	switch {
	case errors.Is(err, ErrRefusedTarget):
		u.Cause = CauseRefused
	case errors.As(err, &unknownCA), errors.As(err, &hostErr), errors.As(err, &invalid), errors.As(err, &verify):
		u.Cause = CauseTLS
	case errors.Is(err, context.Canceled):
		return err
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &nerr) && nerr.Timeout():
		u.Cause = CauseTimeout
	}
	return u
}

func (c *RegistryClient) cachedToken(key string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.tokens[key]
	if !ok || time.Now().After(t.expires) {
		return ""
	}
	return t.header
}

// authorize answers a 401 challenge and returns the Authorization header value, "" when there is nothing
// to send (no credential for a Basic challenge). A Bearer realm must be https; the credential configured for
// the registry goes to it only over https, and every realm is dialled through the same guard.
func (c *RegistryClient) authorize(ctx context.Context, ref Ref, challenges []string, scope string, ch credChoice) (string, error) {
	scheme, params := pickChallenge(challenges)
	cred, have := ch.cred, ch.have
	if ch.err != nil {
		// A local fault, not the image's content: the check fails as unavailable and is never kept.
		return "", &Unavailable{Cause: CauseAuthFile, Host: ref.Registry, Registry: ref.Registry, Err: ch.err}
	}
	switch scheme {
	case "basic":
		if !have || cred.Username == "" {
			return "", nil
		}
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(cred.Username+":"+cred.Password)), nil
	case "bearer":
	default:
		return "", nil
	}
	realm, err := url.Parse(params["realm"])
	if err != nil || realm.Host == "" || realm.User != nil {
		return "", &Unavailable{Cause: CauseRefused, Host: ref.Registry, Registry: ref.Registry, Err: fmt.Errorf("%w: the token realm is not a usable URL", ErrRefusedTarget)}
	}
	if realm.Scheme != "https" {
		return "", &Unavailable{Cause: CauseRefused, Host: realm.Host, Registry: ref.Registry, Err: fmt.Errorf("%w: the token realm is not https", ErrRefusedTarget)}
	}
	if ch.src != nil {
		return c.identityToken(ctx, ch.src, ref, realm, scope)
	}
	// The token is cached under the scope fetch computed, whatever spelling the challenge asks for.
	cacheScope := scope
	if s := params["scope"]; s != "" {
		scope = s
	}
	req, err := staticTokenRequest(ctx, realm, params["service"], scope, cred, have)
	if err != nil {
		return "", err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return "", classify(err, realm.Host, ref.Registry)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return "", ch.unavailable(CauseUnauthorized, realm.Host, ref, nil)
	case http.StatusForbidden:
		return "", ch.unavailable(CauseForbidden, realm.Host, ref, nil)
	default:
		return "", ch.unavailable(CauseServer, realm.Host, ref, fmt.Errorf("token request: status %d", resp.StatusCode))
	}
	var tok struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxTokenBytes)).Decode(&tok); err != nil {
		return "", ch.unavailable(CauseServer, realm.Host, ref, errors.New("token response is not JSON"))
	}
	if tok.Token == "" {
		tok.Token = tok.AccessToken
	}
	if tok.Token == "" {
		return "", ch.unavailable(CauseServer, realm.Host, ref, errors.New("token response has no token"))
	}
	header := "Bearer " + tok.Token
	ttl := time.Duration(min(max(tok.ExpiresIn, 30), 300)) * time.Second
	c.keepToken(ref.Registry+"|"+cacheScope, header, time.Now().Add(ttl))
	return header, nil
}

// staticTokenRequest asks realm for a token for scope with the auth file's credential: an identitytoken as a
// refresh token in a POST body, else a GET with the Basic credential, if any, approved for realm's origin alone.
// Its context marks it a token request, which redirects inherit.
func staticTokenRequest(ctx context.Context, realm *url.URL, service, scope string, cred RegistryAuth, have bool) (*http.Request, error) {
	ctx = context.WithValue(ctx, tokenRequestKey{}, true)
	if have && cred.IdentityToken != "" {
		form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {cred.IdentityToken}, "service": {service}, "scope": {scope}, "client_id": {"wardyn"}}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, realm.String(), strings.NewReader(form.Encode()))
		if req != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		return req, err
	}
	q := realm.Query()
	if service != "" {
		q.Set("service", service)
	}
	q.Set("scope", scope)
	realm.RawQuery = q.Encode()
	basic := ""
	if have && cred.Username != "" {
		basic = "Basic " + base64.StdEncoding.EncodeToString([]byte(cred.Username+":"+cred.Password))
		ctx = context.WithValue(ctx, authzGrantKey{}, authzGrant{origin: originOf(realm), header: basic})
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if req != nil && basic != "" {
		req.Header.Set("Authorization", basic)
	}
	return req, err
}

// identityToken answers a Bearer challenge for a repository src serves, with a token src mints at the registry
// itself. A realm on another host is refused: the identity's token goes only to the registry, and neither the
// realm nor the scope the challenge names is used. Its requests follow no redirect.
func (c *RegistryClient) identityToken(ctx context.Context, src repositoryTokenSource, ref Ref, realm *url.URL, scope string) (string, error) {
	if normalizeHost(realm.Host) != normalizeHost(ref.Registry) {
		return "", &Unavailable{Cause: CauseRefused, Host: realm.Host, Registry: ref.Registry, Err: fmt.Errorf("%w: the token realm is not the registry, so the workload identity is not used", ErrRefusedTarget)}
	}
	hc := *c.hc
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	tok, expires, err := src.repositoryToken(ctx, &hc, ref.Registry)
	if err != nil {
		return "", err
	}
	header := "Bearer " + tok
	if limit := time.Now().Add(300 * time.Second); expires.After(limit) {
		expires = limit
	}
	c.keepToken(tokenKey(src, ref.Registry, scope), header, expires)
	return header, nil
}

// repositoryTokenSource mints a repository's pull token itself (ACRIdentity), for the repositories it serves
// when the auth file has no entry for their host.
type repositoryTokenSource interface {
	serves(host, repo string) bool
	repositoryToken(ctx context.Context, hc *http.Client, registry string) (string, time.Time, error)
	invalidate(tok string, refresh bool)
}

// dropToken forgets the cached Bearer header for key when it is header.
func (c *RegistryClient) dropToken(key, header string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tokens[key].header == header {
		delete(c.tokens, key)
	}
}

// keepToken caches a Bearer header until expires. One client serves the daemon's life and every repository
// name under a covered prefix is its own scope, so a write first drops the expired entries and, at
// CacheEntries, one live entry: the map never holds more than one token lifetime's distinct scopes, capped.
// ponytail: a full sweep per write; a write follows a token round trip, which costs far more than 1024 checks.
func (c *RegistryClient) keepToken(key, header string, expires time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	maps.DeleteFunc(c.tokens, func(_ string, t cachedToken) bool { return now.After(t.expires) })
	if _, ok := c.tokens[key]; !ok && len(c.tokens) >= CacheEntries {
		for k := range c.tokens {
			delete(c.tokens, k)
			break
		}
	}
	c.tokens[key] = cachedToken{header: header, expires: expires}
}

var challengeParam = regexp.MustCompile(`(\w+)="([^"]*)"`)

// pickChallenge returns the first Bearer challenge, else the first Basic, with its key="value" parameters.
func pickChallenge(headers []string) (string, map[string]string) {
	pick := ""
	var params map[string]string
	for _, h := range headers {
		scheme, rest, _ := strings.Cut(strings.TrimSpace(h), " ")
		scheme = strings.ToLower(scheme)
		if scheme != "bearer" && scheme != "basic" || (pick == "bearer") || (pick == "basic" && scheme == "basic") {
			continue
		}
		pick, params = scheme, map[string]string{}
		for _, m := range challengeParam.FindAllStringSubmatch(rest, -1) {
			params[strings.ToLower(m[1])] = m[2]
		}
	}
	return pick, params
}
