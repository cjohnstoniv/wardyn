// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The dates kept beside a grant's secret record, against a real Postgres store: where the secret route keeps
// them, that an older server's settings save keeps them, and that a write with no date clears them. Guarded by
// WARDYN_TEST_PG (throwawayPGPool); skipped cleanly when unset.

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

func TestServiceGrantPG_SecretDatesBesideTheRecord(t *testing.T) {
	f := newSvcPG(t, true)
	f.seedOne()
	if got := f.stored(store.ServiceGrantSecretMetaKey); got != "" {
		t.Fatalf("a secret write with no date stored dates: %s", got)
	}
	ctx := context.Background()
	uid := f.uid("corp-a")
	dates := func() store.ServiceGrantSecretMeta {
		t.Helper()
		doc, err := store.ServiceGrantDocQ(ctx, f.pool)
		if err != nil {
			t.Fatal(err)
		}
		return doc.SecretMeta[uid]
	}

	until := time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)
	body := f.secretBody("corp-a", svcSecretTwo)
	body.ClientSecretValidUntil = &until
	if w := f.do(http.MethodPut, f.secretPath("corp-a"), f.admin, body); w.Code != http.StatusNoContent {
		t.Fatalf("a write with an end date: %d %s", w.Code, w.Body.String())
	}
	if m := dates(); m.ValidUntil == nil || !m.ValidUntil.Equal(until) {
		t.Fatalf("stored dates %+v, want the end date %s", m, until)
	}

	f.oldWriterSave(f.site()) // an older server's settings save
	if m := dates(); m.ValidUntil == nil || !m.ValidUntil.Equal(until) {
		t.Fatalf("an older server's save lost the dates: %+v", m)
	}

	if w := f.writeSecret("corp-a", svcSecretThree); w.Code != http.StatusNoContent {
		t.Fatalf("a write with no end date: %d %s", w.Code, w.Body.String())
	}
	if m := dates(); m != (store.ServiceGrantSecretMeta{}) {
		t.Fatalf("a write with no end date kept %+v", m)
	}
}
