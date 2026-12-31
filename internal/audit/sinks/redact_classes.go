// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks

import (
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The closed lists below decide which fields a class names. The census tests (redact_classes_census_test.go)
// read docs/AUDIT-ACTIONS.md, so a new documented identity or host field fails there until it is listed here
// or reviewed.

// fieldClass is one named field class: the data keys it matches at any depth, and the columns it reaches.
type fieldClass struct {
	exact    []string
	suffixes []string
	// scoped matches a data key only on some actions.
	scoped func(action, k string) bool
	column func(ev types.AuditEvent, col string) bool
}

var redactClasses = map[string]fieldClass{
	"path": {exact: []string{"path", "paths", "paths_digest", "deny_paths"}},
	"requester": {
		exact: []string{"run_owner", "sponsor", "owner", "principal", "email", "sub", "subject", "subjects",
			"idp_subject", "secret_owner", "workspace_owner", "row_owner", "requested_by", "by", "previous_holder",
			"helper", "person", "people", "member", "members", "approver", "delegate", "user", "users",
			"actor", "target_key"},
		suffixes: []string{"_by", "_owner", "_sponsor", "_holder", "_subject"},
		// A drive mount names the member's home: data.drive is the home, data.object the share path or managed
		// object that ends in it (a username under a sub or email_local template or a home_override).
		// A suspension's person.deprovision row lists the other principals its form named as also_named.
		// An export's row keeps the filter it was asked for, whose target may be a person or a host.
		scoped: func(action, k string) bool {
			return action == "run.drive.mount" && (k == "drive" || k == "object") || action == "person.deprovision" && k == "also_named" ||
				action == "audit.export" && k == "target"
		},
		column: func(ev types.AuditEvent, col string) bool {
			switch col {
			case colActor:
				// An agent actor is a SPIFFE id and a system actor a component or rule name: not a person.
				return ev.ActorType == types.ActorHuman || ev.ActorType == types.ActorService
			case colTarget:
				return slices.Contains(requesterTargetActions, ev.Action)
			}
			return false
		},
	},
	"tool_arguments": {exact: []string{"argv", "command", "arguments", "extra", "args", "tool_input", "command_sha256", "call_sha256"}},
	"hostname": {
		exact:    []string{"host", "hosts", "domain", "domains", "endpoint", "endpoint_override"},
		suffixes: []string{"_host", "_hosts", "_domain", "_domains", "_url", "_urls"},
		scoped: func(action, k string) bool {
			return action == "run.dns.query" && k == "name" || action == "audit.export" && k == "target"
		},
		column: func(ev types.AuditEvent, col string) bool {
			return col == colTarget && hostTargetAction(ev.Action)
		},
	},
	"client_address": {
		exact:    []string{"address", "client_addr"},
		suffixes: []string{"_address", "_addr"},
		column:   func(_ types.AuditEvent, col string) bool { return col == colSourceIP },
	},
}

// requesterTargetActions is audit.PersonTargetActions plus every action whose target may be a person or embeds
// one, each read off its When-cell in docs/AUDIT-ACTIONS.md. run.drive.mount's target is the drive's home or an
// object name ending in it (driveAuditTarget). It is a superset of the seal list on purpose:
// sealing exempts erasure records so an erasure stays readable, and export redaction has no such reason.
var requesterTargetActions = slices.Concat(audit.PersonTargetActions(), []string{
	"ssh_key.delete", "principal_key.destroyed",
	"person.create", "person.suspend", "person.reactivate", "person.purge", "person.erasure", "credential.erase",
	"key_domain.assignment.set", "key_domain.assignment.delete",
	"harness.credential.capture", "cli.signin.capture",
	"workload.apply", "workload.launch", "workload.launch_refused", "workload.replace", "workload.restart",
	"workload.delete", "workload.policy_pin.set",
	"run.drive.mount",
})

// hostTargetActions are the actions that pass a host as the target (decisionEvents, llmScanAuditEvent);
// hostTargetAction also takes every llm.scan.* action. egress.pending is the pre-0.8 name of egress.hold: a
// persisted row keeps its action forever and the acknowledged sink replays it, so redaction matches it too.
var hostTargetActions = []string{"egress.allow", "egress.deny", "egress.hold", "egress.pending", "run.dns.query"}

func hostTargetAction(action string) bool {
	return slices.Contains(hostTargetActions, action) || strings.HasPrefix(action, "llm.scan.")
}

// keyInClass reports whether data key k, on a row of action, belongs to the class.
func keyInClass(c fieldClass, action, k string) bool {
	if slices.Contains(c.exact, k) {
		return true
	}
	for _, s := range c.suffixes {
		if strings.HasSuffix(k, s) {
			return true
		}
	}
	return c.scoped != nil && c.scoped(action, k)
}
