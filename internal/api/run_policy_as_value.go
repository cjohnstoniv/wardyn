// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"context"
	"encoding/json"
	"log/slog"
	"slices"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A host-scoped secret that went in as its value, read back from the run's run.secret_placeholder.resolve rows
// (#3741), so the policy view says which and why. The newest row per secret decides. A revive places nothing (it
// reuses the stored proxy config), so a failure stays for the run's life. The rows are the record: nothing is stored
// twice.

// secretsAsValueMax is how many entries the policy view lists; secrets_as_value_truncated says more matched.
const secretsAsValueMax = 50

// placeholderRowsPage is how many resolve rows one read of the run's trail takes.
const placeholderRowsPage = 200

type runPolicySecretAsValue struct {
	Kind       string `json:"kind"`                  // env_secret | file_secret
	SecretName string `json:"secret_name,omitempty"` // withheld below the security admin tier
	Host       string `json:"host"`
	Cause      string `json:"cause,omitempty"`    // a placeholderCause*; absent on a row written before causes
	Reason     string `json:"reason"`             // the row's sentence
	Delivery   string `json:"delivery,omitempty"` // runner_resident for a value the runner got
}

// placeholderRowData is the data of a run.secret_placeholder.resolve row.
type placeholderRowData struct {
	Kind       string `json:"kind"`
	SecretName string `json:"secret_name"`
	Host       string `json:"host"`
	Reason     string `json:"reason"`
	Cause      string `json:"cause"`
	Delivery   string `json:"delivery"`
}

// fillSecretsAsValue sets the policy view's list. The view is read-only and never fails for it: on an error it logs
// and leaves the field empty.
func (s *Server) fillSecretsAsValue(ctx context.Context, runID uuid.UUID, tier specReadTier, resp *runPolicyResponse) {
	var err error
	if resp.SecretsAsValue, resp.SecretsAsValueTruncated, err = s.runSecretsAsValue(ctx, runID, tier); err != nil {
		slog.WarnContext(ctx, "api: run policy view without the secrets that went in as their value", "run_id", runID, "err", err)
	}
}

// secretPlaceholderRows is every resolve row of the run, newest first in audit sequence order, read a page at a
// time. The newest row of a secret decides whether it is listed, so a window of the newest rows alone could hide
// a secret whose failure is older than it.
func (s *Server) secretPlaceholderRows(ctx context.Context, runID uuid.UUID) ([]types.AuditEvent, error) {
	f := store.AuditFilter{Action: "run.secret_placeholder.resolve"}
	p, ok := s.cfg.Store.(store.Pager)
	if !ok {
		all, err := s.cfg.Store.QueryAuditEvents(ctx, runID, 0) // oldest first
		evs := f.Keep(all)
		slices.Reverse(evs)
		return evs, err
	}
	var evs []types.AuditEvent
	for offset := 0; ; offset += placeholderRowsPage {
		page, err := p.QueryAuditEventsFilteredPage(ctx, &runID, f, store.Page{Limit: placeholderRowsPage, Offset: offset, Newest: true})
		if err != nil {
			return nil, err
		}
		evs = append(evs, page...)
		if len(page) < placeholderRowsPage {
			return evs, nil
		}
	}
}

// runSecretsAsValue is each (kind, secret, host) whose newest resolve row is a failure, at most secretsAsValueMax;
// truncated is true when more matched.
func (s *Server) runSecretsAsValue(ctx context.Context, runID uuid.UUID, tier specReadTier) (rows []runPolicySecretAsValue, truncated bool, err error) {
	evs, err := s.secretPlaceholderRows(ctx, runID)
	if err != nil {
		return nil, false, err
	}
	// Newest first, so the first row of a secret is the one that decides.
	type key struct{ kind, name, host string }
	seen := map[key]bool{}
	for _, ev := range evs {
		var d placeholderRowData
		if json.Unmarshal(ev.Data, &d) != nil {
			continue
		}
		k := key{d.Kind, d.SecretName, d.Host}
		if seen[k] {
			continue
		}
		seen[k] = true
		if ev.Outcome == "success" {
			continue
		}
		cause := d.Cause
		if cause == "" {
			for c, sentence := range placeholderCauseSentence {
				if sentence == d.Reason {
					cause = c
				}
			}
		}
		rows = append(rows, runPolicySecretAsValue{Kind: d.Kind, SecretName: d.SecretName, Host: d.Host, Cause: cause, Reason: d.Reason, Delivery: d.Delivery})
	}
	slices.SortFunc(rows, func(a, b runPolicySecretAsValue) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Host, b.Host), cmp.Compare(a.SecretName, b.SecretName))
	})
	if len(rows) > secretsAsValueMax {
		rows, truncated = rows[:secretsAsValueMax], true
	}
	// The name is withheld only after the sort and the cap, so a member and an admin get the same rows.
	if tier == specReadMember {
		for i := range rows {
			rows[i].SecretName = ""
		}
	}
	return rows, truncated, nil
}
