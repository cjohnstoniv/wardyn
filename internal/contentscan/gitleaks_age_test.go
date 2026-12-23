// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package contentscan

import (
	"strings"
	"testing"

	"filippo.io/age"
)

// ageKeys mints one key of each age secret-key kind at run time, so no key-shaped literal sits in
// the tree for a repository scanner to find.
func ageKeys(t *testing.T) (x25519, hybrid string) {
	t.Helper()
	//lint:ignore SA1019 the scanner must still find an X25519 key, the only kind releases before 0.12 minted
	x, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	h, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return x.String(), h.String()
}

// TestGitleaksAgeSecretKeysBothKinds: an X25519 age key and a hybrid post-quantum one are each found
// under their own rule at critical severity, refused by format, masked in a field path and shown only
// as the placeholder.
func TestGitleaksAgeSecretKeysBothKinds(t *testing.T) {
	x, h := ageKeys(t)
	for _, tc := range []struct{ rule, key, other string }{
		{"age-secret-key", x, "age-secret-key-pq"},
		{"age-secret-key-pq", h, "age-secret-key"},
		{"age-secret-key-pq", strings.ToLower(h), "age-secret-key"},
	} {
		got := detectorSet(scanText("key " + tc.key))
		if sev, ok := got["regex:"+tc.rule]; !ok || sev != SevCritical {
			t.Errorf("%s: findings %v, want regex:%s at critical", tc.rule, got, tc.rule)
		}
		if _, ok := got["regex:"+tc.other]; ok {
			t.Errorf("%s key also found as %s: %v", tc.rule, tc.other, got)
		}
		for _, f := range scanText("key " + tc.key) {
			if f.Sample != maskedPlaceholder {
				t.Errorf("%s: finding sample %q, want the placeholder", tc.rule, f.Sample)
			}
		}
		if name, found := MatchSecretFormat("token " + tc.key); !found || name != tc.rule {
			t.Errorf("MatchSecretFormat(%s key) = %q,%v", tc.rule, name, found)
		}
		if got := maskFormats("keys." + tc.key); strings.Contains(got, tc.key) {
			t.Errorf("%s: field path not masked: %q", tc.rule, got)
		}
		if r := ruleByID(t, tc.rule); !r.refusal || r.severity != SevCritical {
			t.Errorf("%s: refusal=%v severity=%s, want a pinned critical rule", tc.rule, r.refusal, r.severity)
		}
	}
}

// TestGitleaksAgeHybridKeyNearMisses: text that is not a whole hybrid key is not flagged. A case change is
// not a near miss: TestGitleaksAgeSecretKeysBothKinds finds a lower-case key.
func TestGitleaksAgeHybridKeyNearMisses(t *testing.T) {
	_, h := ageKeys(t)
	for name, text := range map[string]string{
		"one character short":              h[:len(h)-1],
		"wrong type prefix":                strings.Replace(h, "-PQ-", "-PX-", 1),
		"no separator":                     strings.Replace(h, "-1", "-", 1),
		"a character outside the set":      h[:len(h)-1] + "B",
		"hybrid prefix, short x25519 tail": "AGE-SECRET-KEY-PQ-1" + strings.Repeat("Q", 52),
	} {
		if got := detectorSet(scanText("key " + text)); len(got) != 0 {
			t.Errorf("%s: %q flagged as %v", name, text, got)
		}
		if rule, found := MatchSecretFormat("token " + text); found {
			t.Errorf("%s: MatchSecretFormat refused it as %q", name, rule)
		}
	}
}

// A rule belongs in wardynGitleaksTOML only while the vendored release lacks it: a gitleaks
// upgrade that adds the same id would compile two rules under one id.
func TestGitleaksWardynRulesAreNotInTheVendoredFile(t *testing.T) {
	vendored, err := parseGitleaksTOML(gitleaksTOML)
	if err != nil {
		t.Fatal(err)
	}
	ours, err := parseGitleaksTOML(wardynGitleaksTOML)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, r := range vendored.rules {
		ids[r.id] = true
	}
	if len(ours.rules) == 0 {
		t.Fatal("wardynGitleaksTOML parsed to no rules")
	}
	for _, r := range ours.rules {
		if ids[r.id] {
			t.Errorf("rule %q is now in the vendored gitleaks file; drop it from wardynGitleaksTOML", r.id)
		}
	}
}
