// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/audit"
)

// The census reads docs/AUDIT-ACTIONS.md like internal/api's auditDocFields: every action the code emits has
// a row there (cmd/wardynd TestAuditActionsDoc_EveryEmitHasRow), so a new documented field or target that
// looks like a person or a host fails here until a class names it or it is reviewed below.

var (
	censusActionRow = regexp.MustCompile("^\\|\\s*`([a-z0-9_.*:-]+)`")
	censusBacktick  = regexp.MustCompile("`([a-z][a-z0-9_]*)`")
	censusIdentity  = regexp.MustCompile(`^(owner|principal|email|sub|subject|subjects|sponsor|person|people|member|members|helper|approver|delegate|user|users|.+_(by|owner|sponsor|holder|subject))$`)
	censusHostShape = regexp.MustCompile(`(^|_)(host|hosts|domain|domains|url|urls|endpoint|hostname)$`)
	censusPersonTgt = regexp.MustCompile(`(?i)target[^.;)]{0,90}(person|principal|\bsub\b|subject|user|email|owner|member|helper)`)
	censusHostTgt   = regexp.MustCompile(`(?i)target[^.;)]{0,90}(host|domain|destination)`)
)

// redactReviewed are documented identity-shaped data fields that no class names, with why.
var redactReviewed = map[string]string{
	"subject_type": "a kind (group, user, all), not a person",
	"owner_kind":   "a kind, not a person",
	"owner_known":  "a boolean",
	"user_type":    "a kind, not a person",
	"user_view":    "a boolean: whether the console view was the user view",
}

// redactTargetReviewed are actions whose When-cell names a person-like word near "target" and whose target is
// not a person, with why.
var redactTargetReviewed = map[string]string{
	"audit.export":                  "the target is the feed, a run or a partition; a target filter is data.filter.target (class requester)",
	"governance.elevation.approve":  "the target is a membership id",
	"governance.elevation.expire":   "the target is a membership id",
	"governance.membership.promote": "the target is a membership id",
	"session.revoke_hold.coalesce":  "the target is never a person",
	"credential.expired.delete":     "the target is a secret name, and the row's data.secret_owner names the owner (class requester)",
}

// redactHostReviewed are documented host-shaped data fields that no class names, with why.
var redactHostReviewed = map[string]string{}

// redactHostTargetReviewed are actions whose When-cell names a host-like word near "target" and which pass no
// host as the target, with why.
var redactHostTargetReviewed = map[string]string{
	"run.artifact.redirect":     "the target is the run id; the host is data.host",
	"credential.revoke":         "the prose names the data field target_revoke; the target is the workload's SPIFFE id",
	"audit.delivery.reset":      "the target is the destination name, webhook",
	"governance.change.approve": "the prose names the reason code credential_destination; the target is a change id",
}

type censusRow struct{ when, data string }

func censusRows(t *testing.T) map[string]censusRow {
	t.Helper()
	b, err := os.ReadFile("../../../docs/AUDIT-ACTIONS.md")
	if err != nil {
		t.Fatal(err)
	}
	body, _, ok := strings.Cut(string(b), "## Renamed in 0.8")
	if !ok {
		t.Fatal(`docs/AUDIT-ACTIONS.md has no "## Renamed in 0.8" heading; re-anchor this census`)
	}
	rows := map[string]censusRow{}
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		m := censusActionRow.FindStringSubmatch(line)
		if cells := strings.Split(line, "|"); m != nil && len(cells) > 3 {
			r := rows[m[1]]
			rows[m[1]] = censusRow{r.when + cells[2], r.data + cells[3]}
		}
	}
	if len(rows) < 100 {
		t.Fatalf("parsed %d action rows out of docs/AUDIT-ACTIONS.md; the table shape changed", len(rows))
	}
	return rows
}

func censusFields(r censusRow) []string {
	var out []string
	for _, m := range censusBacktick.FindAllStringSubmatch(r.data, -1) {
		if !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	return out
}

func TestRedactClassCensus_Requester(t *testing.T) {
	for action, row := range censusRows(t) {
		for _, k := range censusFields(row) {
			switch {
			case !censusIdentity.MatchString(k):
			case keyInClass(redactClasses["requester"], action, k):
			case redactReviewed[k] != "":
			default:
				t.Errorf("%s documents identity-shaped field %q that class requester does not name and redactReviewed does not explain", action, k)
			}
		}
	}
}

func TestRedactClassCensus_RequesterTargets(t *testing.T) {
	rows := censusRows(t)
	for action, row := range rows {
		if censusPersonTgt.MatchString(row.when) && !slices.Contains(requesterTargetActions, action) && redactTargetReviewed[action] == "" {
			t.Errorf("%s: its When-cell names a person-like target (%q) but it is neither in requesterTargetActions nor in redactTargetReviewed",
				action, censusPersonTgt.FindString(row.when))
		}
	}
	for _, a := range requesterTargetActions {
		if _, ok := rows[a]; !ok {
			t.Errorf("requesterTargetActions names %q, which docs/AUDIT-ACTIONS.md has no row for", a)
		}
	}
	for a := range redactTargetReviewed {
		if _, ok := rows[a]; !ok {
			t.Errorf("redactTargetReviewed names %q, which docs/AUDIT-ACTIONS.md has no row for", a)
		}
	}
	for _, a := range audit.PersonTargetActions() {
		if !slices.Contains(requesterTargetActions, a) {
			t.Errorf("audit.PersonTargetActions has %q, which requesterTargetActions lacks", a)
		}
	}
}

func TestRedactClassCensus_Hostname(t *testing.T) {
	for action, row := range censusRows(t) {
		for _, k := range censusFields(row) {
			if censusHostShape.MatchString(k) && !keyInClass(redactClasses["hostname"], action, k) && redactHostReviewed[k] == "" {
				t.Errorf("%s documents host-shaped field %q that class hostname does not name and redactHostReviewed does not explain", action, k)
			}
		}
	}
}

func TestRedactClassCensus_HostTargets(t *testing.T) {
	rows := censusRows(t)
	for action, row := range rows {
		if censusHostTgt.MatchString(row.when) && !hostTargetAction(action) && redactHostTargetReviewed[action] == "" {
			t.Errorf("%s: its When-cell names a host-like target (%q) but it is neither a hostTargetAction nor reviewed", action, censusHostTgt.FindString(row.when))
		}
	}
	for _, a := range hostTargetActions {
		// egress.allow, .deny and .hold are one wildcard row, egress.*.
		if _, wild := rows[a[:strings.Index(a, ".")]+".*"]; !wild && rows[a].when == "" {
			t.Errorf("hostTargetActions names %q, which docs/AUDIT-ACTIONS.md has no row for", a)
		}
	}
}
