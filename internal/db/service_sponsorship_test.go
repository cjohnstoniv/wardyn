// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package db

import (
	"strings"
	"testing"
)

func foldSpace(s string) string { return strings.Join(strings.Fields(s), " ") }

func TestServiceTokenAcceptedSQLIsTheComposedRule(t *testing.T) {
	want := `si.suspended_at IS NULL AND si.retired_at IS NULL AND t.created_at > si.sponsor_since` +
		` AND t.created_at > ` + TokenSponsorSinceSQL +
		` AND ` + ServiceSponsorshipSQL(TokenSponsorSQL, TokenSponsorSinceSQL) +
		` AND NOT EXISTS (SELECT 1 FROM principal_identities pi WHERE pi.principal = ` + TokenSponsorSQL +
		` AND (pi.deactivated_at IS NOT NULL OR pi.purged_at IS NOT NULL))` +
		` AND NOT EXISTS (SELECT 1 FROM oidc_session_revocations r WHERE (r.sub = ` + TokenSponsorSQL + ` OR r.sub = '')` +
		` AND CASE WHEN t.rev_seq > 0 THEN r.seq > t.rev_seq ELSE r.revoked_at >= t.created_at END)`
	if got := foldSpace(ServiceTokenAcceptedSQL); got != foldSpace(want) {
		t.Fatalf("ServiceTokenAcceptedSQL drifted from the composed rule\n got: %s\nwant: %s", got, foldSpace(want))
	}
}

func TestServiceSponsorshipFragmentsNameTheTableOnce(t *testing.T) {
	for name, frag := range map[string]string{
		"ServiceCoSponsorSQL":   ServiceCoSponsorSQL("$2"),
		"ServiceSponsorshipSQL": ServiceSponsorshipSQL("$2", "$3"),
	} {
		if n := strings.Count(frag, "service_identity_sponsors"); n != 1 {
			t.Errorf("%s names service_identity_sponsors %d times; want 1", name, n)
		}
		if strings.Contains(frag, "FOR ") {
			t.Errorf("%s carries a FOR clause: %s", name, frag)
		}
	}
}
