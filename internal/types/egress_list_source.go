// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"time"

	"github.com/google/uuid"
)

// The kinds of list source (migration 0449).
const (
	EgressListKindHTTPS       = "https"
	EgressListKindGitHub      = "github"
	EgressListKindAzureDevOps = "azure_devops"
)

// The target kinds a list source binds to.
const (
	ListTargetUnit     = "unit"
	ListTargetBoundary = "boundary"
)

// The states of an Azure DevOps credential version. Retired is terminal.
const (
	ListCredentialWriting = "writing"
	ListCredentialStaged  = "staged"
	ListCredentialActive  = "active"
	ListCredentialRetired = "retired"
)

// EgressListEntry is one entry of a stored list, with its reason when it has one.
type EgressListEntry struct {
	Entry  string `json:"entry"`
	Reason string `json:"reason,omitempty"`
}

// ListTarget names a bound target: a unit by id, or the boundary (UnitID nil).
type ListTarget struct {
	Kind   string     `json:"target"`
	UnitID *uuid.UUID `json:"unit_id,omitempty"`
}

// EgressListBinding is one (target, knob) pair a source feeds.
type EgressListBinding struct {
	ListTarget
	Knob string `json:"knob"`
}

// EgressListSource is a stored list source: its definition, its last good list and its status. A source that
// never produced a good list is never stored, so Revision and Entries are always set.
type EgressListSource struct {
	ID               uuid.UUID         `json:"id"`
	Name             string            `json:"name"`
	Generation       int64             `json:"generation"`
	Kind             string            `json:"kind"`
	Knob             string            `json:"knob"`
	URL              string            `json:"url,omitempty"`
	Repo             string            `json:"repo,omitempty"`
	ProviderRow      string            `json:"provider_row,omitempty"`
	Ref              string            `json:"ref,omitempty"`
	Path             string            `json:"path,omitempty"`
	RefreshIntervalS int               `json:"refresh_interval_s"`
	Revision         string            `json:"revision"`
	Entries          []EgressListEntry `json:"entries"`
	FetchedAt        time.Time         `json:"fetched_at"`
	LastAttemptAt    time.Time         `json:"last_attempt_at"`
	FailingSince     *time.Time        `json:"failing_since,omitempty"`
	LastError        string            `json:"last_error,omitempty"`
	CreatedBy        string            `json:"created_by"`
	UpdatedBy        string            `json:"updated_by"`
	// CredentialID is the active Azure DevOps credential version; nil for the other kinds, and after the active
	// version is retired.
	CredentialID *uuid.UUID          `json:"credential_id,omitempty"`
	Bindings     []EgressListBinding `json:"bindings"`
}

// EgressListCredential is one immutable Azure DevOps credential version. Its destination is fixed when it is
// inserted; only State, RetiredAt and SecretDeletedAt change.
type EgressListCredential struct {
	ID              uuid.UUID  `json:"id"`
	SourceName      string     `json:"source_name"`
	ProviderRow     string     `json:"provider_row"`
	Base            string     `json:"base"`
	Project         string     `json:"project"`
	Repository      string     `json:"repository"`
	Ref             string     `json:"ref"`
	Path            string     `json:"path"`
	SecretName      string     `json:"secret_name"`
	ExpiresOn       time.Time  `json:"expires_on"`
	State           string     `json:"state"`
	CreatedBy       string     `json:"created_by"`
	CreatedAt       time.Time  `json:"created_at"`
	RetiredAt       *time.Time `json:"retired_at,omitempty"`
	SecretDeletedAt *time.Time `json:"secret_deleted_at,omitempty"`
	PutDeadline     time.Time  `json:"put_deadline"`
}

// EgressListCredentialSecretName is the operator-namespace store name of credential version id. It matches the
// wardyn-harness-*-oauth pattern, which the generic secrets API and secret sinks of this and earlier releases refuse,
// so a replica of an earlier release, beside this one or after a rollback, cannot list, read, replace, remove or hand
// it out either.
func EgressListCredentialSecretName(id uuid.UUID) string {
	return "wardyn-harness-egresslist-" + id.String() + "-oauth"
}

// ListStamp records which source and revision a target's bound knob holds.
type ListStamp struct {
	SourceID uuid.UUID `json:"source_id"`
	Source   string    `json:"source"`
	Revision string    `json:"revision"`
}

// ListStamps is a target's stamps, keyed by knob (allowed_domains or denied_domains). A knob with a stamp is
// bound: only its source's materialize may change it.
type ListStamps map[string]ListStamp
