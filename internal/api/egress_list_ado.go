// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The Azure DevOps list source: where its destination resolves, the two reads its credential version may make,
// and the version a fetch reads with. A version's token is sent only to the repository the version names: one GET
// of the repository for its default branch when no ref is set, then one item GET of the one path.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egresslist"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	// listCredStagedMaxAge is how long a staged version no pending change names is kept before the sweep retires it.
	listCredStagedMaxAge = time.Hour
	// listCredMaxDays bounds a version's expires_on, as Azure DevOps bounds a token's lifetime to a year.
	listCredMaxDays = 365
)

// credentialPutBound bounds a staging's secret write. The row's put_deadline is a minute past it, for clock skew. A
// variable only so a test can reach the deadline.
var credentialPutBound = 30 * time.Second

// listADOTransport, when set, carries the Azure DevOps reads in place of the guarded transport: a test's stand-in
// for the network. nil (every deployment) is egresslist.GuardedTransport over http.DefaultTransport.
var listADOTransport http.RoundTripper

// listCredBlob is a version's stored secret.
type listCredBlob struct {
	V         int       `json:"v"`
	Token     string    `json:"token"`
	ExpiresOn time.Time `json:"expires_on"`
	StoredAt  time.Time `json:"stored_at"`
}

// listFingerprint is an Azure DevOps destination as it resolves: the provider row (present, enabled and of type
// azure_devops), the API base, the project and the repository, from the repository URL.
type listFingerprint struct {
	ProviderRow string `json:"provider_row"`
	Base        string `json:"base"`
	Project     string `json:"project"`
	Repository  string `json:"repository"`
	RepoURL     string `json:"-"`
}

// resolveListADO resolves a destination as adoBranchTarget does, from the row with no owner. class is
// ado_row_missing when the row is gone, disabled or not azure_devops, and ado_refused when the row cannot resolve
// the repository.
func resolveListADO(sc types.SiteConfig, providerRow, repo string) (listFingerprint, string) {
	row, ok := gitProviderRowByID(sc, providerRow)
	if !ok || row.Disabled || row.Kind != types.GitProviderAzureDevOps {
		return listFingerprint{}, egresslist.ClassADORowMissing
	}
	// A repository URL carrying a name, password, token or query is never a destination: the URL is stored and
	// shown as written.
	if _, err := egresslist.ValidateURL(repo); err != nil {
		return listFingerprint{}, egresslist.ClassADORefused
	}
	if v := admitRepoURL(sc, repo); !v.Admitted || v.Provider.ID != row.ID {
		return listFingerprint{}, egresslist.ClassADORefused
	}
	a := adoEntraRun{rowID: row.ID}
	if host, collection, ok := adoServerAddress(row); ok {
		a.serverHost, a.org = host, collection
	} else if org, ok := adoOrganisationOf(repo); ok {
		a.org = org
	} else {
		return listFingerprint{}, egresslist.ClassADORefused
	}
	base, project, name, ok := adoBranchTarget(sc, a, repo)
	if !ok {
		return listFingerprint{}, egresslist.ClassADORefused
	}
	return listFingerprint{ProviderRow: row.ID, Base: base, Project: project, Repository: name, RepoURL: repo}, ""
}

// credFingerprint is the destination a version was staged for.
func credFingerprint(c types.EgressListCredential, repo string) listFingerprint {
	return listFingerprint{ProviderRow: c.ProviderRow, Base: c.Base, Project: c.Project, Repository: c.Repository, RepoURL: repo}
}

// credServes reports whether version c was staged for the destination fp, ref and path.
func credServes(c types.EgressListCredential, fp listFingerprint, ref, path string) bool {
	return credFingerprint(c, fp.RepoURL) == fp && c.Ref == ref && c.Path == path
}

// listCredDestination is a version's destination as the routes serve it.
func listCredDestination(c types.EgressListCredential) map[string]string {
	return map[string]string{"provider_row": c.ProviderRow, "base": c.Base, "project": c.Project, "repository": c.Repository,
		"ref": c.Ref, "path": c.Path}
}

// adoListRead reads the one file with a token that has no expiry of its own (a version being staged).
func (s *Server) adoListRead(ctx context.Context, fp listFingerprint, ref, path, token string) ([]byte, error) {
	return s.adoListReadUntil(ctx, fp, ref, path, token, time.Time{})
}

// adoListReadUntil reads the one file: the repository's default branch when ref is empty, then the item. The error
// is an *egresslist.Error, or a *listStoreError when the guard's configuration could not be read. A non-zero
// expires is the token's expiry on the server's clock: it is checked before each request, bounds the reads'
// lifetime, and a read that fails once it has passed is credential_expired.
func (s *Server) adoListReadUntil(ctx context.Context, fp listFingerprint, ref, path, token string, expires time.Time) ([]byte, error) {
	rt := listADOTransport
	if rt == nil {
		opts, err := s.listFetchOptions(ctx)
		if err != nil {
			return nil, &listStoreError{err}
		}
		if opts.Base == nil {
			return nil, &egresslist.Error{Class: egresslist.ClassFetchFailed}
		}
		guarded := egresslist.GuardedTransport(opts.Base, opts)
		if c, ok := guarded.(interface{ CloseIdleConnections() }); ok {
			defer c.CloseIdleConnections()
		}
		rt = guarded
	}
	expired := func() error {
		if !expires.IsZero() && !s.cfg.Now().Before(expires) {
			return &egresslist.Error{Class: egresslist.ClassCredentialExpired}
		}
		return nil
	}
	bound := egresslist.FetchTimeout
	if !expires.IsZero() {
		bound = min(bound, expires.Sub(s.cfg.Now()))
	}
	ctx, cancel := context.WithTimeout(ctx, max(bound, 0))
	defer cancel()
	client := &http.Client{Transport: rt, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(target string, out any) error {
		if err := expired(); err != nil {
			return err
		}
		err := adoListGet(ctx, client, target, token, out)
		if err != nil && expired() != nil {
			return expired()
		}
		return err
	}
	repoURL := fp.Base + "/" + url.PathEscape(fp.Project) + "/_apis/git/repositories/" + url.PathEscape(fp.Repository)
	if ref == "" {
		var meta struct {
			DefaultBranch string `json:"defaultBranch"`
		}
		if err := get(repoURL+"?api-version="+adoBranchAPIVersion, &meta); err != nil {
			return nil, err
		}
		if ref = strings.TrimPrefix(meta.DefaultBranch, "refs/heads/"); ref == "" {
			return nil, &egresslist.Error{Class: egresslist.ClassFetchFailed}
		}
	}
	q := url.Values{"path": {"/" + path}, "includeContent": {"true"}, "versionDescriptor.version": {ref},
		"versionDescriptor.versionType": {"branch"}, "api-version": {adoBranchAPIVersion}}
	// Content keeps whether the answer carried it: a file that is present and empty is not an answer with no file.
	var item struct {
		Content       *string `json:"content"`
		GitObjectType string  `json:"gitObjectType"`
		IsFolder      bool    `json:"isFolder"`
	}
	if err := get(repoURL+"/items?"+q.Encode(), &item); err != nil {
		return nil, err
	}
	switch {
	case item.IsFolder || (item.GitObjectType != "" && item.GitObjectType != "blob"):
		return nil, &egresslist.Error{Class: egresslist.ClassADORefused}
	case item.Content == nil:
		return nil, &egresslist.Error{Class: egresslist.ClassFetchFailed}
	case len(*item.Content) > egresslist.MaxBodyBytes:
		return nil, &egresslist.Error{Class: egresslist.ClassFetchTooLarge}
	}
	return []byte(*item.Content), nil
}

// listCredMaskValues is every form of a list source token that is masked: the token, its encoded credential and
// the Basic authorization value a read sends, as the personal-token injection masks them. Masking matches bytes
// only, so the encoded forms are registered beside the token.
func listCredMaskValues(token string) [][]byte {
	return [][]byte{[]byte(token), []byte(base64.StdEncoding.EncodeToString([]byte(":" + token))), []byte(adoOwnPATHeaderValue(token))}
}

// adoListGet is one GET carrying the token. The answer is capped above the largest file's encoding.
func adoListGet(ctx context.Context, client *http.Client, target, token string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return &egresslist.Error{Class: egresslist.ClassFetchFailed}
	}
	req.Header.Set("Authorization", adoOwnPATHeaderValue(token))
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return egresslist.Classify(err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case adoPATTransientStatus(resp.StatusCode):
		return &egresslist.Error{Class: egresslist.ClassFetchFailed}
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return &egresslist.Error{Class: egresslist.ClassADORefused}
	case resp.StatusCode != http.StatusOK:
		return &egresslist.Error{Class: egresslist.ClassFetchStatus}
	}
	limit := int64(egresslist.MaxBodyBytes*adoFileJSONFactor + 4096)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	switch {
	case err != nil:
		return egresslist.Classify(err)
	case int64(len(raw)) > limit:
		return &egresslist.Error{Class: egresslist.ClassFetchTooLarge}
	case json.Unmarshal(raw, out) != nil:
		return &egresslist.Error{Class: egresslist.ClassFetchFailed}
	}
	return nil
}

// fetchADOBody reads an azure_devops source's file with the version b names, after the checks that send nothing:
// no version (credential_missing), a destination that differs from the definition or the row's resolution now
// (credential_destination_changed, or ado_row_missing), and a past expiry (credential_expired). The fence is what
// the read relied on.
func (s *Server) fetchADOBody(ctx context.Context, name string, b listSourceBody) ([]byte, *listFence, error) {
	if b.CredentialID == nil {
		return nil, nil, &egresslist.Error{Class: egresslist.ClassCredentialMissing}
	}
	st, err := s.readListState(ctx, name)
	if err != nil {
		return nil, nil, err
	}
	c, ok := findListCred(st.creds, *b.CredentialID)
	if !ok || c.State == types.ListCredentialRetired || c.State == types.ListCredentialWriting {
		return nil, nil, &egresslist.Error{Class: egresslist.ClassCredentialMissing}
	}
	fp, class := resolveListADO(st.site, b.ProviderRow, b.Repo)
	if class == egresslist.ClassADORowMissing {
		return nil, nil, &egresslist.Error{Class: class}
	}
	if class != "" || !credServes(c, fp, b.Ref, b.Path) {
		return nil, nil, &egresslist.Error{Class: egresslist.ClassCredentialDestinationChanged}
	}
	fence := &listFence{fp: fp, credID: c.ID}
	if !s.cfg.Now().Before(c.ExpiresOn) {
		return nil, fence, &egresslist.Error{Class: egresslist.ClassCredentialExpired}
	}
	sec, ok := s.serviceGrantOperatorSecrets()
	if !ok {
		return nil, fence, &egresslist.Error{Class: egresslist.ClassCredentialMissing}
	}
	raw, err := sec.Get(secretstore.WithPurpose(ctx, secretstore.PurposeEgressListRefresh), c.SecretName)
	if err != nil {
		if errors.Is(err, secretstore.ErrNotFound) {
			return nil, fence, &egresslist.Error{Class: egresslist.ClassCredentialMissing}
		}
		return nil, fence, listCredReadErr(err)
	}
	var blob listCredBlob
	if json.Unmarshal(raw, &blob) != nil || !maskableServiceSecret(blob.Token) {
		return nil, fence, &egresslist.Error{Class: egresslist.ClassCredentialMissing}
	}
	if !s.listCredMasked(c.SecretName) {
		// A version staged on another replica is masked here before this replica holds its value in a request.
		if err := s.registerListCredMask(s.serviceGrantMaskGeneration(ctx), c.SecretName, blob.Token); err != nil {
			return nil, fence, err
		}
	}
	body, err := s.adoListReadUntil(ctx, fp, b.Ref, b.Path, blob.Token, c.ExpiresOn)
	return body, fence, err
}

func findListCred(creds []types.EgressListCredential, id uuid.UUID) (types.EgressListCredential, bool) {
	for _, c := range creds {
		if c.ID == id {
			return c, true
		}
	}
	return types.EgressListCredential{}, false
}

// activeListCred is the source's active version, if it names one that is active.
func activeListCred(st listState, cur types.EgressListSource) (types.EgressListCredential, bool) {
	if cur.CredentialID == nil {
		return types.EgressListCredential{}, false
	}
	c, ok := findListCred(st.creds, *cur.CredentialID)
	return c, ok && c.State == types.ListCredentialActive
}

// pickListCredential is the version rule. A direct write's version must be a staged one of this name, or the
// source's active one, and serve the body's destination as it resolves now: otherwise 400 list_source_invalid. A
// held apply also takes, for a named version retired since by a rotation, the source's active version when it
// serves the held destination; anything else is store.ErrGovernanceChangeStale.
func pickListCredential(st listState, cur types.EgressListSource, exists bool, b listSourceBody, held bool) (types.EgressListCredential, error) {
	refuse := func(msg string) (types.EgressListCredential, error) {
		if held {
			return types.EgressListCredential{}, errStaleCredential
		}
		return types.EgressListCredential{}, writeRefusal(http.StatusBadRequest, reasonListSourceInvalid, "invalid list source: credential_id: %s", msg)
	}
	fp, class := resolveListADO(st.site, b.ProviderRow, b.Repo)
	if class != "" {
		return refuse("the provider row does not resolve the repository (" + class + ")")
	}
	c, ok := findListCred(st.creds, *b.CredentialID)
	active, hasActive := activeListCred(st, cur)
	switch {
	case ok && (c.State == types.ListCredentialStaged || (hasActive && exists && c.ID == active.ID)):
	case held && ok && c.State == types.ListCredentialRetired && hasActive && credServes(active, fp, b.Ref, b.Path):
		c = active
	default:
		return refuse("not a staged version of this source, nor its active one")
	}
	if !credServes(c, fp, b.Ref, b.Path) {
		return refuse("the version was staged for another destination")
	}
	return c, nil
}

// errStaleCredential is a held apply whose version rule finds no version to use.
var errStaleCredential = errors.New("api: no credential version serves the held definition")
