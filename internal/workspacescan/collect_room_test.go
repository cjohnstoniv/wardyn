// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package workspacescan

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// A service or a host the scan sees many times takes one place in what it collects: one seen after
// the repeats is still kept. A host past the collection room marks the scan Truncated.
func TestScan_RepeatsDoNotCrowdOutALaterServiceOrHost(t *testing.T) {
	root := t.TempDir()
	var compose, gradle strings.Builder
	compose.WriteString("services:\n")
	for i := 0; i < maxServices*collectSlack; i++ {
		fmt.Fprintf(&compose, "  db%d:\n    image: postgres:16\n", i)
	}
	compose.WriteString("  cache:\n    image: redis:7\n")
	writeFile(t, root, "docker-compose.yml", compose.String())
	gradle.WriteString("repositories {\n")
	for i := 0; i < maxSuggested*collectSlack; i++ {
		gradle.WriteString("  maven { url \"https://repo.one.example.com/m2\" }\n")
	}
	gradle.WriteString("  maven { url \"https://late.two.example.com/m2\" }\n}\n")
	writeFile(t, root, "build.gradle", gradle.String())

	got := Scan(root)
	if !slices.Contains(got.ServicesNeeded, "redis") || !slices.Contains(got.ServicesNeeded, "postgres") {
		t.Errorf("services = %v, want postgres and the later redis", got.ServicesNeeded)
	}
	if !slices.Contains(got.SuggestedEgress, "late.two.example.com") {
		t.Errorf("suggested hosts = %v, want the later late.two.example.com", got.SuggestedEgress)
	}
	if got.Incomplete {
		t.Error("repeats alone marked the scan incomplete")
	}

	var facts ScanFacts
	for i := 0; i <= maxSuggested*collectSlack; i++ {
		addSuggestedHost(&facts, fmt.Sprintf("h%d.example.com", i))
	}
	if len(facts.SuggestedEgress) != maxSuggested*collectSlack || !facts.Truncated {
		t.Errorf("%d hosts kept, truncated %v; want %d and true", len(facts.SuggestedEgress), facts.Truncated, maxSuggested*collectSlack)
	}
}

// A name many files read takes one place: one a later file declares is still kept, and the repeats alone do not
// mark the scan incomplete. A repeat that is required makes the name required.
func TestScan_RepeatedEnvReadsDoNotCrowdOutALaterSecret(t *testing.T) {
	root := t.TempDir()
	reads := strings.Repeat("const u = process.env.API_URL\n", maxKeysPerFile)
	for i := 0; i*maxKeysPerFile <= maxSecretNeeds*collectSlack; i++ {
		writeFile(t, root, fmt.Sprintf("app/f%d.js", i), reads)
	}
	writeFile(t, root, "web/.env.example", "STRIPE_API_KEY=\n")
	got := Scan(root)
	if !slices.ContainsFunc(got.RequiredSecrets, func(n SecretNeed) bool { return n.Name == "STRIPE_API_KEY" && !n.Optional }) {
		t.Errorf("secrets = %+v, want the later STRIPE_API_KEY, required", got.RequiredSecrets)
	}
	if got.Incomplete {
		t.Error("repeats alone marked the scan incomplete")
	}

	var facts ScanFacts
	addNeed(&facts, "TOKEN", "generic", true)
	addNeed(&facts, "TOKEN", "generic", false)
	addNeed(&facts, "TOKEN", "generic", true)
	if len(facts.SecretRequirements) != 1 || facts.SecretRequirements[0].Optional {
		t.Errorf("needs = %+v, want one required TOKEN", facts.SecretRequirements)
	}
	for i := 0; addNeed(&facts, fmt.Sprintf("K%d", i), "code", true); i++ {
	}
	if len(facts.SecretRequirements) != maxSecretNeeds*collectSlack {
		t.Errorf("%d needs kept, want %d", len(facts.SecretRequirements), maxSecretNeeds*collectSlack)
	}
}
