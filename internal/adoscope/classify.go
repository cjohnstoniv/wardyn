// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package adoscope

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/cjohnstoniv/wardyn/internal/headerfold"
)

// Request is ONE candidate Azure DevOps request, as much of it as a classifier
// can be given without buffering the whole body. A struct rather than a
// parameter list because Org is a property of the row, not of the request,
// and cannot be guessed from the bytes.
type Request struct {
	// Method is the HTTP method as it arrived on the request line. An
	// override header may RAISE it — see Classify.
	Method string
	// Host is the request's host WITHOUT a port.
	Host string
	// Path is the request's path, still percent-encoded and WITHOUT the query string.
	Path string
	// RawQuery is the request's query string as it arrived. Only Update Ref
	// reads it: that route names its ref in ?filter=, not in the body.
	RawQuery string
	// Header may be nil. Keys are compared case-insensitively, so
	// wire-spelling vs. canonicalised map keys read the same way.
	Header http.Header
	// BodyPeek is the first MaxBodyPeek bytes of the body, or nil. A route
	// that needs the body and cannot see all of it is REFUSED, never
	// classified on the visible prefix.
	BodyPeek []byte
	// Org is the organisation the provider row pinned. REQUIRED: an unpinned
	// request is refused.
	Org string
	// BodyWithheld marks a request whose body the caller has not read. A
	// route classified by the body fails with ErrNeedsBody instead, and the
	// caller peeks and asks again.
	BodyWithheld bool
}

// ErrNeedsBody is Classify's answer for a BodyWithheld request on a route it
// classifies by the body: peek the body, clear BodyWithheld and ask again.
var ErrNeedsBody = errors.New("adoscope: this route is classified on its body")

// ErrNoRef is Classify's answer for a ref move whose ref it cannot read — no
// name, or more than one candidate spelling — so the caller's ref rule has
// nothing to apply to.
var ErrNoRef = errors.New("adoscope: the request names no ref this catalogue can check")

// Verdict is one classification.
type Verdict struct {
	// Capability is the ONE access this request needs.
	Capability Capability
	// Refs are the full ref names a ref move creates or moves — always set
	// for one, so the caller can hold them to the run's branch namespace.
	Refs []string
}

// readMethods are the methods that cannot change anything.
var readMethods = []string{http.MethodGet, http.MethodHead, http.MethodOptions}

// writeMethods are the methods that can.
var writeMethods = []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}

// Classify names the ONE capability req needs, or refuses req. It refuses
// only where no capability could be honest: a non-Azure-DevOps host, a
// mismatched organisation, an obscured path, an undocumented method
// override, a git-over-HTTP endpoint, or a body the peek cannot see whole.
// Everything else classifies, and an unrecognized write classifies as the
// non-grantable CapUnclassifiedWrite.
//
// GIT-OVER-HTTP IS OUT OF SCOPE and refused by name: the ref names a push
// carries live in a pack protocol this catalogue does not parse, so no
// answer here could tell a clone from a push outside the run's own branch.
func Classify(req Request) (Verdict, error) {
	method, err := effectiveMethod(req.Method, req.Header)
	if err != nil {
		return Verdict{}, err
	}
	if method == http.MethodOptions {
		if err := optionsCarriesNoBody(req); err != nil {
			return Verdict{}, err
		}
	}
	r, err := parseRoute(req.Host, req.Path, req.Org)
	if err != nil {
		return Verdict{}, err
	}
	// Denied areas are checked BEFORE the method: a GET of the token area is
	// a read of exactly the thing no lane may see.
	if c, ok := deniedAreas[r.area]; ok {
		return Verdict{Capability: c}, nil
	}
	if method == http.MethodOptions {
		return locationDiscovery(r), nil
	}
	if identityPickerSearch(method, r) {
		return Verdict{Capability: CapIdentityRead}, nil
	}
	if slices.Contains(readMethods, method) || readWrite(method, r) {
		if a, ok := readAreaOf(r); ok {
			return Verdict{Capability: a.cap}, nil
		}
		return Verdict{Capability: CapUnclassifiedRead}, nil
	}
	return classifyWrite(method, r, req)
}

// locationDiscovery classifies an OPTIONS request: the SDKs' API
// location-discovery call. Returns route templates, not data, and needs no
// scope, so it is CapDiscovery. Admitted only on discovery shapes (API root, or one area's location
// at org/project level); otherwise an unclassified read. Any area name is
// accepted, including ones readAreas doesn't list, because OPTIONS can't
// carry a write — a body and every override header are refused before routing.
func locationDiscovery(r route) Verdict {
	if (r.apis == 0 || r.apis == 1) && r.at(2) == "" {
		return Verdict{Capability: CapDiscovery}
	}
	return Verdict{Capability: CapUnclassifiedRead}
}

// optionsCarriesNoBody refuses an OPTIONS request that carries, or declares,
// a body. Discovery sends none, and a body is the only place a write could
// hide on a method the service is otherwise told is a read.
func optionsCarriesNoBody(req Request) error {
	if req.BodyWithheld {
		return ErrNeedsBody
	}
	if len(req.BodyPeek) > 0 {
		return fmt.Errorf("adoscope: an OPTIONS request carries a body — discovery sends none")
	}
	n, known, err := declaredLength(req.Header)
	if err != nil {
		return err
	}
	if known && n > 0 {
		return fmt.Errorf("adoscope: an OPTIONS request declares a %d-byte body — discovery sends none", n)
	}
	if len(headerValues(req.Header, "Transfer-Encoding")) > 0 {
		return fmt.Errorf("adoscope: an OPTIONS request declares a streamed body — discovery sends none")
	}
	return nil
}

// effectiveMethod is the method the SERVER will act on, not always the one on
// the request line: Azure DevOps honours X-HTTP-Method-Override, so a POST
// carrying `X-HTTP-Method-Override: PATCH` is a PATCH.
//
// AN OVERRIDE MAY ONLY RAISE: on a POST it must name a write, refused rather
// than ignored otherwise — a POSTed push must not classify as a READ on the
// word of a header the caller controls.
func effectiveMethod(method string, h http.Header) (string, error) {
	base := strings.ToUpper(strings.TrimSpace(method))
	if !knownMethod(base) {
		return "", fmt.Errorf("adoscope: %q is not an HTTP method this catalogue classifies", method)
	}
	if k, ok := punctuatedOverride(h); ok {
		return "", fmt.Errorf("adoscope: %q reads as X-HTTP-Method-Override to some servers — which method the server acts on is not knowable", k)
	}
	ov := headerValues(h, methodOverrideHeader)
	switch {
	case len(ov) == 0:
		return base, nil
	case len(ov) > 1:
		return "", fmt.Errorf("adoscope: %d X-HTTP-Method-Override values — which one the server acts on is not knowable", len(ov))
	}
	over := strings.ToUpper(strings.TrimSpace(ov[0]))
	switch {
	case base == http.MethodOptions:
		// OPTIONS is a read precisely because nothing can ride on it, so any
		// override is refused outright.
		return "", fmt.Errorf("adoscope: X-HTTP-Method-Override on an OPTIONS request — discovery takes no override")
	case !knownMethod(over):
		return "", fmt.Errorf("adoscope: X-HTTP-Method-Override: %q is not an HTTP method", ov[0])
	case base != http.MethodPost:
		// Off a POST the header is undocumented: an override naming the
		// method already on the line, or a read, is IGNORED; one that would
		// turn this into a DIFFERENT write is refused.
		if over == base || slices.Contains(readMethods, over) {
			return base, nil
		}
		return "", fmt.Errorf("adoscope: X-HTTP-Method-Override: %q on a %s — the header raises only a POST", ov[0], base)
	case !slices.Contains(writeMethods, over):
		return "", fmt.Errorf("adoscope: X-HTTP-Method-Override: %q would lower a POST to a read — an override may only raise", ov[0])
	}
	return over, nil
}

// headerValues is h's values for name, matched CASE-INSENSITIVELY — Header.Values
// canonicalises the key given but not keys already in the map, hiding a non-canonical spelling.
func headerValues(h http.Header, name string) []string {
	var out []string
	for k, v := range h {
		if strings.EqualFold(k, name) {
			out = append(out, v...)
		}
	}
	return out
}

// methodOverrideHeader is the one header Azure DevOps reads a method override from.
const methodOverrideHeader = "X-HTTP-Method-Override"

// punctuatedOverride is a header key that differs from X-HTTP-Method-Override only in punctuation (not in
// case alone): a server that reads it as the override would act on a method this gate never classified, and
// the request goes out with the header unchanged, so it is refused.
func punctuatedOverride(h http.Header) (string, bool) {
	want := headerfold.Fold(methodOverrideHeader)
	for k := range h {
		if headerfold.Fold(k) == want && !strings.EqualFold(k, methodOverrideHeader) {
			return k, true
		}
	}
	return "", false
}

// knownMethod reports whether m is a method this catalogue has an opinion
// about. TRACE and CONNECT are deliberately absent: neither is an Azure DevOps API call.
func knownMethod(m string) bool {
	return slices.Contains(readMethods, m) || slices.Contains(writeMethods, m)
}

// route is one request's path, decoded and split at the _apis boundary.
type route struct {
	// host is the lowercased host.
	host string
	// segs is every decoded, lowercased path segment after the organisation,
	// the form an id (a project, a repository) is read in.
	segs []string
	// folded is segs under foldSegment, the form every structural segment (an
	// area, a resource, a sub-resource) is compared in.
	folded []string
	// apis is the index of "_apis" in segs, or -1.
	apis int
	// area is the segment after _apis ("git", "wit", …), or "".
	area string
	// res is the segment after the area, or "".
	res string
}

// at is the segment n positions after _apis — at(1) is the area, at(2) the
// resource, and so on — or "". EVERY route rule indexes through this rather
// than searching segments: a repository named "items" by its creator must
// not make its deletion read as a code write.
func (r route) at(n int) string {
	if r.apis < 0 {
		return ""
	}
	if i := r.apis + n; i >= 0 && i < len(r.folded) {
		return r.folded[i]
	}
	return ""
}

// id is at for a segment read as a name, not structure: lowercased only.
func (r route) id(n int) string {
	if r.apis < 0 {
		return ""
	}
	if i := r.apis + n; i >= 0 && i < len(r.segs) {
		return r.segs[i]
	}
	return ""
}

// foldSegment is strings.ToLower, except that a rune whose Unicode simple-fold
// orbit holds an ASCII letter becomes that letter: U+017F (long s) is "s" and
// U+212A (Kelvin sign) is "k", as a case-insensitive router may match them, so
// "workitemſ" is compared as the "workitems" it can route to.
func foldSegment(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= utf8.RuneSelf {
			for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
				if f < utf8.RuneSelf {
					return unicode.ToLower(f)
				}
			}
		}
		return unicode.ToLower(r)
	}, s)
}

// parseRoute decodes path, pins it to org, and splits it at _apis. Decoding
// refuses rather than resolves three things: percent-encoding that hides
// structure, a segment decoding to contain a separator, and a "." or ".."
// segment (Azure DevOps resolves these server-side; refusing is simpler and
// safer than RFC 3986 resolution). "Segment" also splits on "\\" (isPathSeparator).
func parseRoute(host, rawPath, org string) (route, error) {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if !azureDevOpsHost(h) {
		return route{}, fmt.Errorf("adoscope: %q is not an Azure DevOps host", host)
	}
	if strings.TrimSpace(org) == "" {
		return route{}, fmt.Errorf("adoscope: no organisation pinned — an unpinned request cannot be classified")
	}
	segs, err := decodeSegments(rawPath)
	if err != nil {
		return route{}, err
	}
	if slices.Contains(segs, "_git") {
		return route{}, fmt.Errorf("adoscope: %q is a git-over-HTTP endpoint — the transport is gated on its own, not classified here", rawPath)
	}
	segs, err = pinOrg(h, segs, org)
	if err != nil {
		return route{}, err
	}
	return splitAtAPIs(h, segs), nil
}

// azureDevOpsHost reports whether h is one of the hosts that accept Entra
// tokens: dev.azure.com and its service subdomains, or a legacy
// <org>.visualstudio.com. An Azure DevOps Server host is absent on purpose —
// it doesn't accept Entra tokens at all.
func azureDevOpsHost(h string) bool {
	return h == "dev.azure.com" || strings.HasSuffix(h, ".dev.azure.com") ||
		strings.HasSuffix(h, ".visualstudio.com")
}

// isPathSeparator reports whether c ends a path segment to Azure DevOps.
// BACKSLASH IS ONE: the service routes "\\" exactly as it routes "/", so a
// classifier that splits on "/" alone reads a different path from the one
// the service will serve.
func isPathSeparator(c rune) bool { return c == '/' || c == '\\' }

// decodeSegments splits rawPath into decoded, lowercased segments, refusing the
// shapes parseRoute documents. One leading and one trailing separator are
// allowed; any other empty part ("/org//_apis") is refused, as ghscope refuses
// it, because a service that collapses it reads a different path. Each segment
// is decoded by UnescapeName (names.go), shared by every door that reads an
// Azure DevOps name.
func decodeSegments(rawPath string) ([]string, error) {
	rest := rawPath
	if r, ok := cutSeparator(rest, true); ok {
		rest = r
	}
	if rest == "" {
		return nil, nil
	}
	if r, ok := cutSeparator(rest, false); ok {
		if rest = r; rest == "" {
			return nil, fmt.Errorf("adoscope: path %q has an empty segment", rawPath)
		}
	}
	var out []string
	start := 0
	for i := 0; i <= len(rest); i++ {
		if i < len(rest) && !isPathSeparator(rune(rest[i])) {
			continue
		}
		if i == start {
			return nil, fmt.Errorf("adoscope: path %q has an empty segment", rawPath)
		}
		seg, err := UnescapeName(rest[start:i])
		if err != nil {
			return nil, err
		}
		out = append(out, strings.ToLower(seg))
		start = i + 1
	}
	return out, nil
}

// cutSeparator drops one path separator from the front (or the back) of s.
func cutSeparator(s string, front bool) (string, bool) {
	if s == "" {
		return s, false
	}
	if front && isPathSeparator(rune(s[0])) {
		return s[1:], true
	}
	if !front && isPathSeparator(rune(s[len(s)-1])) {
		return s[:len(s)-1], true
	}
	return s, false
}

// pinOrg checks the request's organisation against the row's and returns the
// segments AFTER it. On dev.azure.com the organisation is the first path
// segment; on a legacy visualstudio.com host it is the first host label and
// the path carries none. The comparison is case-insensitive because Azure
// DevOps' own URLs are.
func pinOrg(host string, segs []string, org string) ([]string, error) {
	want := strings.ToLower(strings.TrimSpace(org))
	if strings.HasSuffix(host, ".visualstudio.com") {
		if label, _, _ := strings.Cut(host, "."); label != want {
			return nil, fmt.Errorf("adoscope: host names organisation %q, row pins %q", label, org)
		}
		return segs, nil
	}
	if len(segs) == 0 {
		return nil, fmt.Errorf("adoscope: path names no organisation, row pins %q", org)
	}
	if segs[0] != want {
		return nil, fmt.Errorf("adoscope: path names organisation %q, row pins %q", segs[0], org)
	}
	return segs[1:], nil
}

// splitAtAPIs finds the _apis boundary and names the area and resource after
// it. A path with no _apis (the web UI) yields an empty area, which reads as
// the fail-closed answer for a write.
func splitAtAPIs(host string, segs []string) route {
	folded := make([]string, len(segs))
	for i, s := range segs {
		folded[i] = foldSegment(s)
	}
	r := route{host: host, segs: segs, folded: folded, apis: slices.Index(folded, "_apis")}
	r.area, r.res = r.at(1), r.at(2)
	return r
}

// deniedAreas is the area -> refusal table, refused for EVERY method,
// including reads. SECURITY: the token family is deliberately WIDE — a lane
// that can obtain a second credential (session-token, delegated-auth,
// web-platform-auth, not just the documented PAT door) is a lane that can leave the lane.
var deniedAreas = map[string]Capability{
	"tokens":              CapDeniedTokens,
	"token":               CapDeniedTokens,
	"tokenadmin":          CapDeniedTokens,
	"tokenadministration": CapDeniedTokens,
	"accesstokens":        CapDeniedTokens,
	"delegatedauth":       CapDeniedTokens,
	"webplatformauth":     CapDeniedTokens,
	"hooks":               CapDeniedServiceHooks,
	"servicehooks":        CapDeniedServiceHooks,
	"extensionmanagement": CapDeniedExtensions,
	"gallery":             CapDeniedExtensions,
	"contribution":        CapDeniedInternal,
}

// readWrite reports whether r is one of the POSTs that only READ. Azure
// DevOps uses POST for queries whose input is too big for a query string;
// treating method as intent would charge a work-item query the same
// capability as an edit. Closed, short, and POSITIONAL: every entry is a
// documented query endpoint matched where the route puts it. Only a POST is
// one: a PUT, PATCH or DELETE to the same path is not a documented query.
func readWrite(method string, r route) bool {
	if method != http.MethodPost {
		return false
	}
	switch r.area {
	case "wit":
		// wiql, workitemsbatch, and reporting/workitemrevisions (Read Reporting Revisions Post).
		return r.res == "wiql" || r.res == "workitemsbatch" ||
			r.res == "reporting" && r.at(3) == "workitemrevisions"
	case "git":
		// {project}/_apis/git/repositories/{repositoryId}/{resource}
		return r.res == "repositories" && slices.Contains(gitQueryResources, r.at(4))
	case "graph":
		// Subject Query and Subject Lookup on vssps resolve people and groups.
		return r.res == "subjectquery" || r.res == "subjectlookup"
	case "search":
		// Search lives on its own host (almsearch.dev.azure.com, or the legacy
		// <org>.almsearch.visualstudio.com); "search" under dev.azure.com is
		// not a documented query door.
		return strings.HasPrefix(r.host, "almsearch.") || strings.HasSuffix(r.host, ".almsearch.visualstudio.com")
	}
	return false
}

// identityPickerSearch reports the identity picker's search, POST _apis/IdentityPicker/Identities at the
// organisation and nothing else: Azure DevOps' own clients send it to find a person, and it returns directory
// identities, so it is CapIdentityRead. Not a readWrite entry, and not in readAreas: every other method and
// every other IdentityPicker path (its most-recently-used list under Identities/{id} is written) keeps the
// verdict it had, and the route is undocumented, so nothing wider is read into it.
func identityPickerSearch(method string, r route) bool {
	return method == http.MethodPost && r.apis == 0 && r.area == "identitypicker" && r.res == "identities" && r.at(3) == ""
}

// gitQueryResources are the repository sub-resources whose POST only reads:
// Pull Request Query, Get Commits Batch, Get Items Batch and Get Blobs Zip.
var gitQueryResources = []string{"pullrequestquery", "commitsbatch", "itemsbatch", "blobs"}

// classifyWrite names the capability a write needs, by area. DEFAULT is
// CapUnclassifiedWrite: a new area is refused until someone adds it here,
// rather than inheriting whatever the nearest area was granted.
func classifyWrite(method string, r route, req Request) (Verdict, error) {
	if packagePublish(r) {
		return Verdict{Capability: packagingWrite(method, r)}, nil
	}
	switch r.area {
	case "wit":
		return witWrite(method, r, req)
	case "git":
		return gitWrite(method, r, req)
	case "policy":
		return Verdict{Capability: CapPolicyAdmin}, nil
	case "accesscontrollists", "accesscontrolentries", "securitynamespaces",
		"securityroles", "permissions", "identities", "graph":
		return Verdict{Capability: CapSecurityAdmin}, nil
	case "serviceendpoint":
		return Verdict{Capability: CapServiceEndpointAdmin}, nil
	case "build":
		return Verdict{Capability: buildWrite(r)}, nil
	case "pipelines":
		return Verdict{Capability: pipelinesWrite(r)}, nil
	case "release":
		return Verdict{Capability: releaseWrite(r)}, nil
	case "wiki":
		return Verdict{Capability: CapWikiWrite}, nil
	case "packaging", "packages":
		if method != http.MethodDelete && packageBatch(r) {
			return packageBatchWrite(req)
		}
		return Verdict{Capability: packagingWrite(method, r)}, nil
	case "projects", "projectcollections":
		return Verdict{Capability: CapProjectAdmin}, nil
	}
	return Verdict{Capability: CapUnclassifiedWrite}, nil
}

// packageProtocols are the feed protocols a package client publishes through.
var packageProtocols = []string{"npm", "nuget", "pypi", "maven", "upack"}

// packagePublish reports whether r is a package client's own feed route on
// the packages host: [{project}/]_packaging/{feed}/{protocol}/…, with no
// _apis segment.
func packagePublish(r route) bool {
	if r.apis >= 0 || (r.host != "pkgs.dev.azure.com" && !strings.HasSuffix(r.host, ".pkgs.visualstudio.com")) {
		return false
	}
	i := slices.Index(r.folded, "_packaging")
	return (i == 0 || i == 1) && i+2 < len(r.folded) && slices.Contains(packageProtocols, r.folded[i+2])
}

// witAdminResources are the work-item resources whose every write is
// CapWorkAdmin: bulk delete, the recycle bin, area and iteration paths, and
// the organisation's fields and tags.
var witAdminResources = []string{"workitemsdelete", "recyclebin", "classificationnodes", "fields", "tags"}

// witWrite is the work-item area: CapWorkAdmin for deleting work items and
// for the organisation-wide resources, CapWorkWrite for everything else. The
// $batch door is the widest of its operations — see batchCapability.
func witWrite(method string, r route, req Request) (Verdict, error) {
	if r.res == "$batch" {
		c, err := batchCapability(req)
		if err != nil {
			return Verdict{}, err
		}
		return Verdict{Capability: c}, nil
	}
	return Verdict{Capability: witWriteCapability(method, r.res, r.at(4))}, nil
}

// witWriteCapability classifies one work-item write by its method, its
// resource and the segment after the resource's id: a DELETE of a work item
// itself (one, destroyed, or many by ?ids=) is CapWorkAdmin, a DELETE of a
// comment on one is not.
func witWriteCapability(method, res, sub string) Capability {
	if slices.Contains(witAdminResources, res) || (method == http.MethodDelete && res == "workitems" && sub == "") {
		return CapWorkAdmin
	}
	return CapWorkWrite
}

// packagingWrite is Wardyn's split of the packaging area: deleting a package
// or touching a feed object (create, update, delete, permissions, views,
// retention, the feed recycle bin) is CapPackagingManage; publishing and
// editing a package version is CapPackagingWrite. Azure DevOps' scopes do not
// draw this line everywhere (a package batch deletes under
// vso.packaging_write), so the classifier holds it, by the body where one
// route carries both (packageBatchWrite).
func packagingWrite(method string, r route) Capability {
	if method == http.MethodDelete {
		return CapPackagingManage
	}
	if r.area == "packaging" {
		switch r.res {
		case "feedrecyclebin", "globalpermissions":
			return CapPackagingManage
		case "feeds":
			if r.at(3) == "" || !slices.Contains(packageProtocols, r.at(4)) || r.at(5) == "recyclebin" {
				return CapPackagingManage
			}
		}
	}
	return CapPackagingWrite
}

// gitCodeWriteResources are the git sub-resources that change code without
// moving a ref, touching a branch policy or the repository object itself.
var gitCodeWriteResources = []string{"items", "commits", "merges", "suggestions"}

// gitGeneratedRefResources create the branch their body names in
// generatedRefName (Cherry Picks and Reverts – Create): a ref move.
var gitGeneratedRefResources = []string{"cherrypicks", "reverts"}

// gitWrite is the git area, carrying four capabilities behind one scope: the
// repository object (CapRepoAdmin), its policies (CapPolicyAdmin), its pull
// requests (pr_create, pr_vote, pr_complete, or policy_bypass when the body asks to bypass policy), and
// its refs (CapCodeWrite, with the refs the request names). POSITIONAL split, since one segment is a caller-chosen repository name.
func gitWrite(method string, r route, req Request) (Verdict, error) {
	switch r.res {
	case "repositories":
		return gitRepositoryWrite(method, r, req)
	case "pullrequests":
		// The organisation/project-level pull-request route.
		return pullRequestWrite(method, req, r.at(4), r.at(6))
	case "policy", "policyconfigurations":
		return Verdict{Capability: CapPolicyAdmin}, nil
	}
	return Verdict{Capability: CapUnclassifiedWrite}, nil
}

// gitRepositoryWrite splits _apis/git/repositories/{repositoryId}/{resource}.
// With no {resource} the request is about the repository OBJECT itself.
func gitRepositoryWrite(method string, r route, req Request) (Verdict, error) {
	switch res := r.at(4); res {
	case "", "importrequests":
		// An import request replaces the repository's content wholesale.
		return Verdict{Capability: CapRepoAdmin}, nil
	case "refs":
		// POST is Update Refs, naming its refs in the body; anything else is
		// Update Ref, naming its one ref in ?filter=.
		if method != http.MethodPost {
			return filterRefWrite(req)
		}
		return refWrite(req)
	case "pushes":
		return refWrite(req)
	case "annotatedtags":
		return annotatedTagWrite(req)
	case "forksyncrequests":
		// A fork sync may name its refs, or none (every ref): unclassified
		// until its body is parsed.
		return Verdict{Capability: CapUnclassifiedWrite}, nil
	case "pullrequests":
		return pullRequestWrite(method, req, r.at(6), r.at(8))
	case "policyconfigurations":
		return Verdict{Capability: CapPolicyAdmin}, nil
	case "permissions":
		return Verdict{Capability: CapSecurityAdmin}, nil
	default:
		if slices.Contains(gitGeneratedRefResources, res) {
			return generatedRefWrite(req)
		}
		if slices.Contains(gitCodeWriteResources, res) {
			return Verdict{Capability: CapCodeWrite}, nil
		}
	}
	return Verdict{Capability: CapUnclassifiedWrite}, nil
}

// buildWrite splits the build area: queueing a run is CapBuildExecute,
// everything that decides what a run EXECUTES is CapBuildAdmin (the wider
// power, so it is the fallback, not "execute").
func buildWrite(r route) Capability {
	if r.res == "builds" {
		return CapBuildExecute
	}
	return CapBuildAdmin
}

// pipelinesWrite is the YAML-pipelines area: POST _apis/pipelines/{id}/runs
// queues a run, anything else edits a pipeline.
func pipelinesWrite(r route) Capability {
	switch r.at(3) {
	case "runs", "preview":
		return CapBuildExecute
	}
	return CapBuildAdmin
}

// releaseWrite is the classic-release area, with the same split as build:
// releases and deployments are CapReleaseExecute, everything else
// (definitions, approvals, …) CapReleaseAdmin.
func releaseWrite(r route) Capability {
	if r.res == "releases" || r.res == "deployments" {
		return CapReleaseExecute
	}
	return CapReleaseAdmin
}
