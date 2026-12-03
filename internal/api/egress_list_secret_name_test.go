// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// rc7ReservedNamePatterns is the name-pattern half of v0.11.0-rc.7's two reserved-name rules, copied from that tag:
// reservedSecret (internal/api/secrets.go), which that release's secrets API (list, put, delete), injection sink,
// dispatch sinks and policy and site configuration checks all build on, and reservedBrokerSecret
// (internal/broker/broker.go), which guards its git_pat and ssh_key mints. Kept as text, not as calls into the live
// rules, so a later change to those cannot move the release's rule. A name matches a row when it has the prefix and,
// when suffixes are listed, one of them.
var rc7ReservedNamePatterns = []struct {
	rule     string
	prefix   string
	suffixes []string
}{
	{"reservedSecret", "wardyn-harness-", []string{"-oauth"}},
	{"reservedSecret", "wardyn-provider-", []string{"-oauth", "-sso", "-entra", "-oidc"}},
	{"reservedSecret", "wardyn-cli-", nil},
	{"reservedBrokerSecret", "wardyn-harness-", []string{"-oauth"}},
	{"reservedBrokerSecret", "wardyn-provider-", nil},
	{"reservedBrokerSecret", "wardyn-cli-", nil},
}

func rc7Reserved(rule, name string) bool {
	for _, p := range rc7ReservedNamePatterns {
		if p.rule == rule && strings.HasPrefix(name, p.prefix) &&
			(len(p.suffixes) == 0 || slices.ContainsFunc(p.suffixes, func(s string) bool { return strings.HasSuffix(name, s) })) {
			return true
		}
	}
	return false
}

// Every name a list credential is staged under is reserved by v0.11.0-rc.7's rules as well as this release's, so a
// replica of that release beside this one, or after a rollback to it, refuses to list, read, replace, remove or hand
// out a list token as an ordinary secret.
func TestListCredSecretNameIsReservedByTheEarlierRelease(t *testing.T) {
	for _, id := range []uuid.UUID{uuid.Nil, uuid.Max, uuid.New()} {
		name := types.EgressListCredentialSecretName(id)
		for _, rule := range []string{"reservedSecret", "reservedBrokerSecret"} {
			if !rc7Reserved(rule, name) {
				t.Errorf("%s is not reserved by v0.11.0-rc.7's %s", name, rule)
			}
		}
		if !reservedSecret(name) || !sinkReservedSecret(name) || !nameSinkReservedSecret(name) || !secretsAPIReserved(name) {
			t.Errorf("%s is not reserved by this release's secrets API and sinks", name)
		}
	}
}
