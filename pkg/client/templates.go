// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Run templates (0.9): a reusable run setup, whole or partial, that a person
// keeps for themselves (person scope), an organisation administrator
// publishes (org scope) or a group's administrator publishes to that group
// (group scope). A server whose store keeps no templates answers 501
// templates_unavailable.
//
// A template is content. It is never an admission: using one re-checks the
// launcher's current policy, credentials, components, pools and drives, and a
// published template grants none of them. It carries no secret value, session
// or claim state, run identity, or historical admission, and a document that
// does is refused, not trimmed. It carries no title or description either: a
// run is named when it is launched.

// TemplateDocumentVersion and TemplateDocumentKind identify the document
// schema an import or a saved template carries.
const (
	TemplateDocumentVersion = "wardyn/v1"
	TemplateDocumentKind    = "RunTemplate"
	// RunDocumentKind is a draft of one run, not a catalogue entry: it carries
	// no name, coverage or needs_setup.
	RunDocumentKind = "Run"
)

// TemplateScope says who a template is for.
type TemplateScope = types.TemplateScope

// The template scopes.
const (
	TemplateScopePerson = types.TemplateScopePerson
	TemplateScopeOrg    = types.TemplateScopeOrg
	TemplateScopeGroup  = types.TemplateScopeGroup
)

// TemplateKind says what a template holds: a run setup, or a policy (only
// run-wide network, credential and access-rule keys under inline_policy).
type TemplateKind = types.TemplateKind

// The template kinds.
const (
	TemplateKindTemplate = types.TemplateKindTemplate
	TemplateKindPolicy   = types.TemplateKindPolicy
)

// TemplateGroupAdmin is a bounded grant letting one person manage one group's
// templates; an organisation administrator writes it.
type TemplateGroupAdmin = types.TemplateGroupAdmin

// TemplateCoverage says what a template intends to hold. Full is a whole run
// setup: nothing in it is waiting on a later choice. Partial is a mix of
// parts, and may list what it needs set up when it is used.
type TemplateCoverage string

// The template coverages.
const (
	TemplateCoverageFull    TemplateCoverage = "full"
	TemplateCoveragePartial TemplateCoverage = "partial"
)

// TemplateFormat is the text an import is written in.
type TemplateFormat string

// The import formats.
const (
	TemplateFormatJSON TemplateFormat = "json"
	TemplateFormatYAML TemplateFormat = "yaml"
)

// TemplatePart is one group the refinement flow lets a person keep or leave
// out, and one entry of a template's Includes.
type TemplatePart string

// The template parts.
const (
	TemplatePartRunner       TemplatePart = "runner"
	TemplatePartResources    TemplatePart = "resources"
	TemplatePartRepositories TemplatePart = "repositories"
	TemplatePartDrives       TemplatePart = "drives"
	TemplatePartToolsImage   TemplatePart = "tools_image"
	TemplatePartEgress       TemplatePart = "egress"
	TemplatePartCredentials  TemplatePart = "credentials"
	TemplatePartComponents   TemplatePart = "components"
	TemplatePartAccessRules  TemplatePart = "access_rules"
	TemplatePartPolicyRef    TemplatePart = "policy_ref"
)

// TemplateIntent is the reusable part of a run request: the fields the
// template says something about, and no others. It keeps PRESENCE. A field
// that is absent means "this template does not specify it"; a field that is
// present and false, zero, empty or an empty list is a choice. The Go zero
// values of CreateRunRequest cannot tell those apart, so the intent holds each
// field's JSON as written and Request materialises the present ones. Null is
// never a value.
//
// Its fields are the canonical request fields (CreateRunRequest) that a
// template may carry, with inline_policy as a partial policy spec: the server
// lays only the keys present onto a readable source policy, and a key left out
// keeps the source's value. Request is a shape check, not that overlay.
type TemplateIntent struct {
	fields map[string]json.RawMessage
}

// Names are the fields the intent specifies, sorted.
func (i TemplateIntent) Names() []string {
	names := make([]string, 0, len(i.fields))
	for name := range i.fields {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// Has reports whether the intent specifies the field, whatever its value.
func (i TemplateIntent) Has(name string) bool { _, ok := i.fields[name]; return ok }

// Raw is the field's JSON as stored, nil when absent.
func (i TemplateIntent) Raw(name string) json.RawMessage { return slices.Clone(i.fields[name]) }

// Set specifies one field, replacing any earlier value.
func (i *TemplateIntent) Set(name string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if i.fields == nil {
		i.fields = map[string]json.RawMessage{}
	}
	i.fields[name] = raw
	return nil
}

// Unset removes a field: the template stops specifying it.
func (i *TemplateIntent) Unset(name string) { delete(i.fields, name) }

// Request materialises the present fields into a request, for shape checks. A
// request cannot tell an absent field from an empty one, and a request's
// inline_policy replaces its source policy, so this is not how a template is
// applied: the server overlays the present policy keys onto the source policy.
// A field the request does not know is an error, never dropped.
func (i TemplateIntent) Request() (CreateRunRequest, error) {
	var req CreateRunRequest
	body, err := json.Marshal(i.fields)
	if err != nil {
		return req, err
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	return req, dec.Decode(&req)
}

// RunDocumentRequest is the request a `kind: Run` document's intent makes: the intent's fields as a
// CreateRunRequest, with its inline_policy laid on as the policy overlay rather than as the request's
// own policy (which would replace the source policy), and the run-mode contract set when the intent
// names an experience. The intent is left as it was. The caller sets title, description and the rest
// of what a document does not carry.
func RunDocumentRequest(intent TemplateIntent) (CreateRunRequest, error) {
	intent.fields = maps.Clone(intent.fields)
	overlay := intent.Raw("inline_policy")
	intent.Unset("inline_policy")
	req, err := intent.Request()
	if err != nil {
		return req, fmt.Errorf("read the run document: %w", err)
	}
	req.PolicyOverlay = overlay
	if req.Experience != "" {
		req.ModeContract = RunModeContractV09
	}
	return req, nil
}

// MarshalJSON writes the fields in sorted order, each as stored.
func (i TemplateIntent) MarshalJSON() ([]byte, error) {
	if i.fields == nil {
		return []byte("{}"), nil
	}
	return json.Marshal(i.fields)
}

// UnmarshalJSON reads the intent's fields in canonical form: compact, with
// every object's keys sorted, so the same document written as YAML or as JSON,
// in any key order, holds the same bytes (revisions and diffs stay stable).
// Whether each is a field a template may carry is the server's decoder's to say.
// A key written twice in one object is refused, at any depth.
func (i *TemplateIntent) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	// After the Unmarshal, which checks the syntax and the depth: the map kept only the last of a
	// repeated key, a document the server's import refuses.
	if err := types.RefuseRepeatedJSONKeys(data, "intent"); err != nil {
		return err
	}
	i.fields = make(map[string]json.RawMessage, len(fields))
	for name, raw := range fields {
		canonical, err := canonicalJSON(raw)
		if err != nil {
			return err
		}
		i.fields[name] = canonical
	}
	return nil
}

// canonicalJSON rewrites one JSON value compactly with sorted object keys,
// numbers as written and no HTML escaping.
func canonicalJSON(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// TemplateSetupNeed names a field the template leaves out but the fields it
// does carry depend on, so the person who uses it knows to set it up.
type TemplateSetupNeed struct {
	// Field is an intent field, or inline_policy.<field>, that the intent does not specify.
	Field  string `json:"field"`
	Reason string `json:"reason,omitempty"`
}

// TemplateDocument is the import and export document of one template (YAML or
// JSON). It carries content only. Owner, scope, group, revision and authorship
// belong to the catalogue and come from the authenticated request; a document
// that names them is refused.
type TemplateDocument struct {
	APIVersion  string           `json:"api_version"`
	Kind        string           `json:"kind"`
	Name        string           `json:"name,omitempty"`
	Description string           `json:"description,omitempty"`
	Coverage    TemplateCoverage `json:"coverage,omitempty"`
	Intent      TemplateIntent   `json:"intent"`
	// NeedsSetup lists what a partial template leaves for use time. A full
	// template lists none.
	NeedsSetup []TemplateSetupNeed `json:"needs_setup,omitempty"`
}

// TemplateRef pins a template revision in a new-run draft. A later edit of
// the template does not change a draft that holds an earlier revision;
// refreshing it is an explicit draft action.
type TemplateRef struct {
	ID       uuid.UUID `json:"id"`
	Revision int       `json:"revision"`
}

// Template is one catalogue entry, as the server returns it.
type Template struct {
	ID    uuid.UUID     `json:"id"`
	Scope TemplateScope `json:"scope"`
	// OwnerID is the owning person's subject, for person scope.
	OwnerID string `json:"owner_id,omitempty"`
	// GroupID is the group's canonical subject, for group scope.
	GroupID string `json:"group_id,omitempty"`
	// GroupLabel is the group's display label, when an administrator set one.
	GroupLabel  string           `json:"group_label,omitempty"`
	Kind        TemplateKind     `json:"kind"`
	Name        string           `json:"name"`
	Description string           `json:"description,omitempty"`
	Revision    int              `json:"revision"`
	Coverage    TemplateCoverage `json:"coverage"`
	Document    TemplateDocument `json:"document"`
	// Writable says whether the caller may update or delete it.
	Writable  bool      `json:"writable"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// CreatedBy and UpdatedBy are set only for a caller who may write it:
	// the people a template is offered to are not told who published it.
	CreatedBy string `json:"created_by,omitempty"`
	UpdatedBy string `json:"updated_by,omitempty"`
}

// TemplateSummary is one row of the picker: what the template is and what it
// includes, without the document.
type TemplateSummary struct {
	ID          uuid.UUID        `json:"id"`
	Scope       TemplateScope    `json:"scope"`
	GroupID     string           `json:"group_id,omitempty"`
	GroupLabel  string           `json:"group_label,omitempty"`
	Kind        TemplateKind     `json:"kind"`
	Name        string           `json:"name"`
	Description string           `json:"description,omitempty"`
	Revision    int              `json:"revision"`
	Coverage    TemplateCoverage `json:"coverage"`
	Includes    []TemplatePart   `json:"includes"`
	// Fields are the intent fields it specifies, inline_policy expanded to
	// inline_policy.<key>, sorted.
	Fields     []string  `json:"fields"`
	NeedsSetup []string  `json:"needs_setup"`
	Writable   bool      `json:"writable"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// TemplatePublish says where the caller may save a template: always their own
// scope, the organisation only as an organisation administrator in the Admin
// view, and each group only as a verified member who holds that group's grant.
type TemplatePublish struct {
	Org    bool     `json:"org"`
	Groups []string `json:"groups"`
	// GroupLabels holds the display label of each of Groups that has one.
	GroupLabels map[string]string `json:"group_labels,omitempty"`
	// GroupsUnverified: the sign-in's group list is missing or incomplete, so
	// no group is offered until the person signs in again.
	GroupsUnverified bool `json:"groups_unverified"`
}

// TemplateList is GET /api/v1/templates: the templates the caller may use, and
// where they may save one.
type TemplateList struct {
	Templates []TemplateSummary `json:"templates"`
	Publish   TemplatePublish   `json:"publish"`
}

// TemplateSaveRequest creates a template, or updates one when ExpectedRevision
// names the revision the caller read. An update against any other revision is
// a conflict. Scope and GroupID say where it is published; the server checks
// the caller's authority for exactly that scope.
type TemplateSaveRequest struct {
	Scope       TemplateScope `json:"scope"`
	GroupID     string        `json:"group_id,omitempty"`
	Name        string        `json:"name"`
	Description string        `json:"description,omitempty"`
	// Kind is template when empty. An update keeps the template's kind.
	Kind             TemplateKind     `json:"kind,omitempty"`
	Document         TemplateDocument `json:"document"`
	ExpectedRevision *int             `json:"expected_revision,omitempty"`
}

// TemplateSaveRefusal is the body of a save, update or copy the document door
// refused: the first diagnostic's reason and sentence, and every diagnostic.
type TemplateSaveRefusal struct {
	Error       string               `json:"error"`
	Reason      string               `json:"reason"`
	Diagnostics []TemplateDiagnostic `json:"diagnostics"`
}

// TemplateImportRequest asks the server to read an import document and say
// whether it can become a draft. It stores nothing.
type TemplateImportRequest struct {
	Format TemplateFormat `json:"format"`
	Source string         `json:"source"`
	// Kind is the document kind the caller expects: Run, RunTemplate, or empty
	// for either. A document of the other kind is refused.
	Kind string `json:"kind,omitempty"`
}

// TemplateDiagnostic is one problem with a document: where, why (a closed
// reason) and a sentence. Path is a JSON path such as intent.workspaces[1].target.
type TemplateDiagnostic struct {
	Path    string `json:"path"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// TemplateImportResult is POST /api/v1/templates/import's answer. Document is
// the normalised document and is set only when Diagnostics is empty; with
// diagnostics the caller keeps its own text and shows them.
type TemplateImportResult struct {
	Document    *TemplateDocument    `json:"document,omitempty"`
	Diagnostics []TemplateDiagnostic `json:"diagnostics"`
}

// TemplateCopyRequest copies (publishes) a template into another scope. The
// caller needs to read the source and to write the target scope; the server
// re-checks every reference the copy would disclose. ExpectedRevision, when
// set, is the revision the caller reviewed: a template that has moved on since
// answers 409 template_revision_conflict and nothing is copied. Unset copies
// the current revision.
type TemplateCopyRequest struct {
	Scope            TemplateScope `json:"scope"`
	GroupID          string        `json:"group_id,omitempty"`
	Name             string        `json:"name,omitempty"`
	ExpectedRevision *int          `json:"expected_revision,omitempty"`
}

// TemplateGroupAdmins is GET /api/v1/admin/template-group-admins.
type TemplateGroupAdmins struct {
	Grants []TemplateGroupAdmin `json:"grants"`
}

// ListTemplates returns the templates the caller may use, reading every page the server serves.
func (c *Client) ListTemplates(ctx context.Context) (TemplateList, error) {
	out := TemplateList{Templates: []TemplateSummary{}}
	seen := map[uuid.UUID]bool{}
	err := readAllPages(func(o ListOpts) (int, bool, error) {
		var page TemplateList
		var hdr http.Header
		if err := c.do(ctx, http.MethodGet, appendListOpts("/api/v1/templates", []ListOpts{o}), nil, &page, &hdr); err != nil {
			return 0, false, err
		}
		if o.Offset == 0 {
			out.Publish = page.Publish
		}
		// The pages are not a snapshot: a template a new one shifted onto the next page is kept once, at its first place.
		for _, t := range page.Templates {
			if !seen[t.ID] {
				seen[t.ID] = true
				out.Templates = append(out.Templates, t)
			}
		}
		return len(page.Templates), hdr.Get("X-Wardyn-Truncated") == "true", nil
	})
	return out, err
}

// GetTemplate returns one template by id: revision 0 is the current one.
func (c *Client) GetTemplate(ctx context.Context, id uuid.UUID, revision int) (Template, error) {
	path := "/api/v1/templates/" + id.String()
	if revision > 0 {
		path += "/revisions/" + strconv.Itoa(revision)
	}
	var out Template
	err := c.do(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

// SaveTemplate creates a template when id is uuid.Nil, and updates that
// template otherwise (req.ExpectedRevision is then required by the server).
func (c *Client) SaveTemplate(ctx context.Context, id uuid.UUID, req TemplateSaveRequest) (Template, error) {
	method, path := http.MethodPost, "/api/v1/templates"
	if id != uuid.Nil {
		method, path = http.MethodPut, path+"/"+id.String()
	}
	var out Template
	err := c.do(ctx, method, path, req, &out)
	return out, err
}

// DeleteTemplate removes a template the caller may write.
func (c *Client) DeleteTemplate(ctx context.Context, id uuid.UUID) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/templates/"+id.String(), nil, nil)
}

// CopyTemplate copies a template into another scope and returns the copy.
func (c *Client) CopyTemplate(ctx context.Context, id uuid.UUID, req TemplateCopyRequest) (Template, error) {
	var out Template
	err := c.do(ctx, http.MethodPost, "/api/v1/templates/"+id.String()+"/copy", req, &out)
	return out, err
}

// ImportTemplate asks the server to read an import document. It stores nothing.
func (c *Client) ImportTemplate(ctx context.Context, req TemplateImportRequest) (TemplateImportResult, error) {
	var out TemplateImportResult
	err := c.do(ctx, http.MethodPost, "/api/v1/templates/import", req, &out)
	return out, err
}

// ListTemplateGroupAdmins returns every template-management grant. Admin only.
func (c *Client) ListTemplateGroupAdmins(ctx context.Context) (TemplateGroupAdmins, error) {
	var out TemplateGroupAdmins
	err := c.do(ctx, http.MethodGet, "/api/v1/admin/template-group-admins", nil, &out)
	return out, err
}

// GrantTemplateGroupAdmin lets one person manage one group's templates. Admin
// only; the grant reaches nothing else.
func (c *Client) GrantTemplateGroupAdmin(ctx context.Context, grant TemplateGroupAdmin) (TemplateGroupAdmin, error) {
	var out TemplateGroupAdmin
	err := c.do(ctx, http.MethodPut, "/api/v1/admin/template-group-admins", grant, &out)
	return out, err
}

// RevokeTemplateGroupAdmin removes the grant of the group and person named.
func (c *Client) RevokeTemplateGroupAdmin(ctx context.Context, grant TemplateGroupAdmin) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/admin/template-group-admins", grant, nil)
}

// The custom-component configuration schema (internal/types owns it): the
// declarative fields a component author exposes so the wizard can render the
// component's settings. Types only; a component row carries a schema once the
// components lane adds it.
type (
	ComponentConfigSchema = types.ComponentConfigSchema
	ConfigGroup           = types.ConfigGroup
	ConfigField           = types.ConfigField
	ConfigOption          = types.ConfigOption
	ConfigCondition       = types.ConfigCondition
	ConfigBinding         = types.ConfigBinding
	ComponentConfigValues = types.ComponentConfigValues
	ConfigIssue           = types.ConfigIssue
	ConfigFieldKind       = types.ConfigFieldKind
	ConfigBindTarget      = types.ConfigBindTarget
)

// The schema's closed field kinds and binding targets.
const (
	ConfigKindString    = types.ConfigKindString
	ConfigKindBoolean   = types.ConfigKindBoolean
	ConfigKindInteger   = types.ConfigKindInteger
	ConfigKindNumber    = types.ConfigKindNumber
	ConfigKindEnum      = types.ConfigKindEnum
	ConfigKindSecretRef = types.ConfigKindSecretRef
	ConfigBindConfig    = types.ConfigBindConfig
	ConfigBindSecret    = types.ConfigBindSecret
)
