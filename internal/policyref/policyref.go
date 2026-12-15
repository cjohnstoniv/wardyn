// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package policyref holds the contact a governance profile (or the site's
// policy_help) publishes to the people it refuses, and the one validator for it.
//
// The fields are later written into HTTP headers a sandbox reads, so a value is
// checked twice: Validate on every write, and Project on every read, which drops
// field by field whatever no longer passes (a row written by an older binary or
// straight into the database, or a rule that tightened since). A stored value is
// never trusted. Leaf package: the standard library and internal/hostrules only.
package policyref

import (
	"errors"
	"net/mail"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/cjohnstoniv/wardyn/internal/hostrules"
)

const (
	ownerMax       = 200  // characters
	emailMax       = 254  // bytes
	requestURLMax  = 2048 // bytes
	requestTextMax = 1000 // characters, the sign-in help cap

	// UnitNameMax is the longest governance profile name, in bytes, the unit writer accepts.
	UnitNameMax = 128

	// SourceUnit and SourceDeployment say what bound the person.
	SourceUnit       = "unit"
	SourceDeployment = "deployment"

	// The layer kinds: which layer set a limit (Ref.Layer) or a value of a run's
	// effective policy (Provenance.Layer). A ceiling is a deployment or a unit
	// layer; member is the run's own policy and operator a run no ceiling binds;
	// boundary is the Wardyn boundary, the outermost layer (types.Boundary).
	LayerDeployment = SourceDeployment
	LayerUnit       = SourceUnit
	LayerMember     = "member"
	LayerOperator   = "operator"
	LayerBoundary   = "boundary"
	// LayerRestriction is a restriction (types.Restriction): a deny-only list that follows people.
	LayerRestriction = "restriction"
	// LayerSponsorCap is a service identity's sponsor, when the identity has sponsor_cap: what the sponsor's
	// own request would get narrows the identity's.
	LayerSponsorCap = "sponsor_cap"
	// LayerPersonal is a person's own walls (types.PersonalWalls): a private, narrow-only document that follows them.
	LayerPersonal = "personal"
	// LayerWallPreset is the wall preset a run was launched with (types.WallPreset): a named, narrow-only
	// document its owner chose at launch, frozen on the run.
	LayerWallPreset = "wall_preset"
	// LayerAgentRules is an organisation's rules for an agent harness (types.AgentRules): a narrow-only
	// document that binds every run including that harness; Provenance.Name is the harness id.
	LayerAgentRules = "agent_rules"
	// LayerRunnerWalls is the walls of the registered runner a run is placed on (store.RunnerWalls): a
	// narrow-only document its owner sets for every run on it; Provenance.Name is the runner id.
	LayerRunnerWalls = "runner_walls"

	mailtoScheme = "mailto:"
)

// Contact is what an admin writes: who owns a policy and how to ask for a change.
// Every field is optional.
type Contact struct {
	Owner       string `json:"owner,omitempty"`
	Email       string `json:"email,omitempty"`
	RequestURL  string `json:"request_url,omitempty"`
	RequestText string `json:"request_text,omitempty"`
}

// IsZero reports whether every field is empty.
func (c Contact) IsZero() bool { return c == Contact{} }

// Fields lists, in a fixed order, the names of the fields that are set. The audit
// log records this instead of the values.
func (c Contact) Fields() []string {
	var out []string
	for _, f := range []struct{ name, v string }{
		{"owner", c.Owner}, {"email", c.Email}, {"request_url", c.RequestURL}, {"request_text", c.RequestText},
	} {
		if f.v != "" {
			out = append(out, f.name)
		}
	}
	return out
}

// Ref is the one shape every surface serves: the policy that bound the person
// plus its contact, and nothing else about the profile.
type Ref struct {
	Source      string `json:"source"`
	Name        string `json:"name,omitempty"`
	Owner       string `json:"owner,omitempty"`
	Email       string `json:"email,omitempty"`
	RequestURL  string `json:"request_url,omitempty"`
	RequestText string `json:"request_text,omitempty"`
	// Overridden says the person changed the policy for this run (the New Run
	// cards), inside what their ceiling allows. A refusal then names the policy
	// as changed, so the person is not sent to the owner of a policy they edited.
	Overridden bool `json:"overridden,omitempty"`
	// Layer is the kind of layer that set the limit (LayerDeployment,
	// LayerUnit, LayerPersonal or LayerWallPreset). Layered stamps it on a refusal's policy; the
	// proxy's attribution never carries it, because its wire predates the key.
	Layer string `json:"layer,omitempty"`
	// Locked says the knob a refusal is attributed to is locked by the layer that set it, so no
	// lower layer could have allowed it (AttributedTo). False until per-knob locks are derived.
	Locked bool `json:"locked,omitempty"`
}

// AttributedTo is a copy of ref for a refusal attributed to the one knob whose provenance record is
// p: Locked is p's. Nil for nil.
func AttributedTo(ref *Ref, p Provenance) *Ref {
	if ref == nil {
		return nil
	}
	cp := *ref
	cp.Locked = p.Locked
	return &cp
}

// Provenance is which layer set one value of a run's effective policy. Name is
// the leaf profile's name, or "deployment", and never a profile it is built
// from; a member, operator or boundary record has none. Contact is the leaf's (or
// the deployment's policy_help), filled on read and never written to the audit.
// Locked says a layer above the run's unit forbids the units below it to change the
// value, a narrowing included (locked_knobs); Name and Contact are then that
// nearest locker's: a unit above the leaf, or "the Wardyn boundary".
type Provenance struct {
	Layer   string   `json:"layer"`
	Name    string   `json:"name,omitempty"`
	Contact *Contact `json:"contact,omitempty"`
	Locked  bool     `json:"locked,omitempty"`
	// RestrictionID is the id of the restriction a restriction record names, stored with its Name so a later read
	// finds that restriction's contact by id, not by a name that may since have been changed or reused. It is
	// stored with a run's policy record and not served: the policy view and the audit reads below the security tier drop it, and a record from before it has none.
	RestrictionID string `json:"restriction_id,omitempty"`
}

// Layered is a copy of ref stamped with the layer kind its source names
// (deployment, unit, personal or wall_preset; none for any other source), nil for nil. The one
// place a refusal's policy gains its layer.
func Layered(ref *Ref) *Ref {
	if ref == nil {
		return nil
	}
	cp := *ref
	cp.Layer = ""
	if cp.Source == SourceUnit || cp.Source == SourceDeployment || cp.Source == LayerPersonal || cp.Source == LayerWallPreset {
		cp.Layer = cp.Source
	}
	return &cp
}

// UnsafeRune is what no free-text or header-bound field may carry: C0/C1
// controls (line breaks included), and the invisible Unicode that can make text
// read differently from what it is, namely format characters (bidi overrides,
// zero-width spaces) and the line/paragraph separators.
func UnsafeRune(r rune) bool {
	return r < 0x20 || (r >= 0x7f && r <= 0x9f) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)
}

// Validate refuses the first field that does not pass. A zero Contact is valid.
func Validate(c Contact) error {
	if !validText(c.Owner, ownerMax) {
		return errors.New("contact.owner: at most 200 characters, with no line break, control character or invisible formatting character")
	}
	if !validEmail(c.Email) {
		return errors.New("contact.email: must be one plain address such as name@example.com, at most 254 characters, with no display name or query")
	}
	if !validRequestURL(c.RequestURL) {
		return errors.New("contact.request_url: must be an https:// address with a real host name and no sign-in details, or one mailto: address with no query, in printable ASCII with no spaces, at most 2048 characters")
	}
	if !validText(c.RequestText, requestTextMax) {
		return errors.New("contact.request_text: at most 1,000 characters, with no line break, control character or invisible formatting character")
	}
	return nil
}

// Project is the read-side re-validation: it keeps each field of c that still
// passes and drops the rest, so one bad field never costs the good ones. It
// returns nil for a source that is neither profile nor deployment. name is kept
// for a profile only, and only while ValidUnitName accepts it; an invalid name
// leaves the profile unnamed. A nil contact yields a Ref that names the policy alone.
func Project(source, name string, c *Contact) *Ref {
	if source != SourceUnit && source != SourceDeployment {
		return nil
	}
	ref := &Ref{Source: source}
	if source == SourceUnit && ValidUnitName(name) {
		ref.Name = name
	}
	if c == nil {
		return ref
	}
	if validText(c.Owner, ownerMax) {
		ref.Owner = c.Owner
	}
	if validEmail(c.Email) {
		ref.Email = c.Email
	}
	if validRequestURL(c.RequestURL) {
		ref.RequestURL = c.RequestURL
	}
	if validText(c.RequestText, requestTextMax) {
		ref.RequestText = c.RequestText
	}
	return ref
}

// ValidUnitName reports whether name is one a governance profile may carry: at
// most UnitNameMax bytes with no control character. The unit writer applies the
// same rule, so a stored name that fails it was not written by the current rules.
func ValidUnitName(name string) bool {
	return len(name) <= UnitNameMax && !strings.ContainsFunc(name, unicode.IsControl)
}

// Personal is the policy a refusal by a person's own walls names: source personal, which Layered stamps as
// the personal layer, and the walls' owner, kept when it passes as Project keeps a contact's owner.
func Personal(owner string) *Ref {
	ref := &Ref{Source: LayerPersonal}
	if validText(owner, ownerMax) {
		ref.Owner = owner
	}
	return ref
}

// WallPreset is the policy a refusal by a run's wall preset names: source wall_preset, which Layered
// stamps as that layer, the preset's name (empty for a personal preset someone else may read), and the
// run's owner, who chose it at launch, kept when each passes as Project keeps a contact's text.
func WallPreset(name, owner string) *Ref {
	ref := &Ref{Source: LayerWallPreset}
	if validText(name, ownerMax) {
		ref.Name = name
	}
	if validText(owner, ownerMax) {
		ref.Owner = owner
	}
	return ref
}

// RequestRoute is the one place the request route is chosen: request_url, else
// "mailto:" + email, else "". Both candidates are checked again here, so a Ref
// assembled by hand never yields a route the write rules would have refused.
func (r Ref) RequestRoute() string {
	if r.RequestURL != "" && validRequestURL(r.RequestURL) {
		return r.RequestURL
	}
	if r.Email != "" && validRequestURL(mailtoScheme+r.Email) {
		return mailtoScheme + r.Email
	}
	return ""
}

// HeaderValues returns the ASCII values of X-Wardyn-Policy and
// X-Wardyn-Policy-Request; request is "" when there is no route and the header
// should be left off. A profile name may be any printable Unicode, so it travels
// percent-encoded.
func (r Ref) HeaderValues() (policy, request string) {
	policy = SourceDeployment
	if r.Source == SourceUnit {
		policy = SourceUnit
		if r.Name != "" {
			// PathEscape already encodes '"' as %22; the explicit replace says
			// so to code scanning and changes nothing.
			policy += `; name="` + strings.ReplaceAll(url.PathEscape(r.Name), `"`, "%22") + `"`
		}
	}
	if r.Overridden {
		policy += "; overridden"
	}
	return policy, r.RequestRoute()
}

func validText(s string, maxRunes int) bool {
	return utf8.RuneCountInString(s) <= maxRunes && !strings.ContainsFunc(s, UnsafeRune)
}

func validEmail(s string) bool {
	if s == "" {
		return true
	}
	if len(s) > emailMax {
		return false
	}
	// ParseAddress alone accepts "x?cc=evil@example.com" unchanged; the charset
	// below is what keeps "mailto:" + s free of a query, fragment or second address.
	if a, err := mail.ParseAddress(s); err != nil || a.Address != s {
		return false
	}
	local, domain, ok := strings.Cut(s, "@")
	if !ok || local == "" || strings.ContainsFunc(local, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._%+-", r))
	}) {
		return false
	}
	return hostrules.ValidApprovedHost(strings.ToLower(domain))
}

func validRequestURL(s string) bool {
	if s == "" {
		return true
	}
	if len(s) > requestURLMax || strings.ContainsFunc(s, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return false
	}
	if len(s) > len(mailtoScheme) && strings.EqualFold(s[:len(mailtoScheme)], mailtoScheme) {
		return validEmail(s[len(mailtoScheme):])
	}
	u, err := url.Parse(s)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.User != nil {
		return false
	}
	return hostrules.ValidApprovedHost(strings.ToLower(u.Hostname()))
}
