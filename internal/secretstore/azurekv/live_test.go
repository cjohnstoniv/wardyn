// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package azurekv

// The live acceptance case (credential-storage design §2.3a.10): a real Key
// Vault. WARDYN_TEST_AZURE_KV is the vault's URL; the identity comes from the
// same WARDYN_AZURE_* settings wardynd reads (workload identity on AKS, or
// WARDYN_AZURE_AUTH=managed-identity on a VM), holding Key Vault Secrets
// Officer on a vault dedicated to the test. With WARDYN_TEST_PG set it also
// runs the conformance suite through the pg store in store mode.

import (
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/secretstoretest"
)

func TestLive_AzureKeyVault(t *testing.T) {
	kvURL := os.Getenv("WARDYN_TEST_AZURE_KV")
	if kvURL == "" {
		t.Skip("WARDYN_TEST_AZURE_KV not set; skipping the live Key Vault case")
	}
	auth := os.Getenv("WARDYN_AZURE_AUTH")
	if auth == "" {
		auth = AuthWorkloadIdentity
	}
	tokenFile := os.Getenv("WARDYN_AZURE_FEDERATED_TOKEN_FILE")
	if tokenFile == "" {
		tokenFile = os.Getenv("AZURE_FEDERATED_TOKEN_FILE")
	}
	s, err := New(t.Context(), Config{
		VaultURL: kvURL, Auth: auth, TenantID: os.Getenv("WARDYN_AZURE_TENANT_ID"), ClientID: os.Getenv("WARDYN_AZURE_CLIENT_ID"),
		FederatedTokenFile: tokenFile, AuthorityHost: os.Getenv("WARDYN_AZURE_AUTHORITY_HOST"),
		Prefix: "wardyn-live-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8], MaxVersions: 2, Purge: PurgeAuto,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	owner := "live-" + uuid.NewString()

	// poll re-checks ok every 2 s for up to 2 minutes: a soft delete and a
	// recover finish asynchronously.
	poll := func(what string, ok func() bool) {
		t.Helper()
		for i := 0; !ok(); i++ {
			if i == 60 {
				t.Fatalf("%s: still not done after 2 minutes", what)
			}
			time.Sleep(2 * time.Second)
		}
	}

	ref := ""
	for _, v := range []string{"one", "two", "three"} { // the third rolls the generation
		next, err := s.Put(ctx, owner, "pat", ref, []byte(v), false)
		if err != nil {
			t.Fatalf("Put %s: %v", v, err)
		}
		if _, pin := secretstore.SplitVersion(next); !versionRE.MatchString(pin) {
			t.Fatalf("Put %s: ref %q does not pin a Key Vault version id", v, next)
		}
		if ref != "" && secretstore.RefObject(next) != secretstore.RefObject(ref) {
			if err := s.Delete(ctx, owner, "pat", ref); err != nil { // what the pg store does after a rollover
				t.Fatalf("delete the old generation: %v", err)
			}
		}
		ref = next
	}
	if v, err := s.Get(ctx, owner, "pat", ref); err != nil || string(v) != "three" { // a read by version
		t.Fatalf("Get = (%q, %v)", v, err)
	}
	if err := s.Check(ctx, owner, "pat", ref); err != nil {
		t.Fatalf("Check = %v", err)
	}
	two, err := s.Put(ctx, owner, "pat", ref, []byte("four"), false)
	if err != nil {
		t.Fatal(err)
	}
	sn, _, _, _ := s.parse(owner, "pat", two)
	all, err := s.versions(ctx, sn)
	if err != nil {
		t.Fatal(err)
	}
	enabled := 0
	for _, v := range all {
		if v.enabled() {
			enabled++
		}
	}
	if len(all) != 2 || enabled != 1 {
		t.Fatalf("versions: %d, %d enabled; want 2, 1", len(all), enabled)
	}
	// A historical version the save disabled, and the newest once disabled,
	// each answer 403 SecretDisabled: ErrVersionGone.
	if _, err := s.Get(ctx, owner, "pat", ref); !errors.Is(err, secretstore.ErrVersionGone) || innerCode(err) != "SecretDisabled" {
		t.Fatalf("Get of a disabled historical version = %v; want ErrVersionGone from 403 SecretDisabled", err)
	}
	_, pin := secretstore.SplitVersion(two)
	if err := s.Disable(ctx, owner, "pat", two, []string{pin}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, owner, "pat", two); !errors.Is(err, secretstore.ErrVersionGone) || innerCode(err) != "SecretDisabled" {
		t.Fatalf("Get of the disabled newest version = %v; want ErrVersionGone from 403 SecretDisabled", err)
	}
	// An earlier release reads the newest version through the unpinned
	// object: refused the same way while that version is disabled.
	object, _ := secretstore.SplitVersion(two)
	if _, err := s.Get(ctx, owner, "pat", object); !errors.Is(err, secretstore.ErrVersionGone) || innerCode(err) != "SecretDisabled" {
		t.Fatalf("Get of the unpinned object while its newest version is disabled = %v; want ErrVersionGone from 403 SecretDisabled", err)
	}
	on := true
	if _, err := s.c.call(ctx, http.MethodPatch, "secrets/"+sn+"/"+pin, map[string]any{"attributes": attributes{Enabled: &on}}, nil); err != nil {
		t.Fatalf("enable the newest version again: %v", err)
	}
	if v, err := s.Get(ctx, owner, "pat", two); err != nil || string(v) != "four" {
		t.Fatalf("Get after enabling it again = (%q, %v)", v, err)
	}
	found := false
	entries, err := s.Walk(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		found = found || (e.Owner == owner && e.Name == "pat")
	}
	if !found {
		t.Fatal("Walk did not list the live secret")
	}

	// A delete under KeepRecoverable soft-deletes and never purges, even with
	// PurgeAuto. The kept name is recovered and read back through the old ref,
	// then deleted for good.
	kctx, krep := secretstore.WithDeleteReport(ctx)
	if err := s.Delete(secretstore.WithKeepRecoverable(kctx), owner, "pat", two); err != nil {
		t.Fatal(err)
	}
	if krep.Purged {
		t.Fatalf("delete report under KeepRecoverable = %+v; want not purged", *krep)
	}
	poll("the kept name listed as soft-deleted", func() bool {
		entries, err := s.Walk(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Owner == owner && e.Name == "pat" && e.SoftDeleted && e.Ref == s.vault+"/"+sn {
				return true
			}
		}
		return false
	})
	if _, err := s.c.call(ctx, http.MethodPost, "deletedsecrets/"+sn+"/recover", nil, nil); err != nil {
		t.Fatalf("recover the kept name: %v", err)
	}
	poll("the recovered value read through the old ref", func() bool {
		v, err := s.Get(ctx, owner, "pat", two)
		return err == nil && string(v) == "four"
	})
	dctx, rep := secretstore.WithDeleteReport(ctx)
	if err := s.Delete(dctx, owner, "pat", two); err != nil {
		t.Fatal(err)
	}
	t.Logf("delete report: %+v", *rep)
	// Added again within the retention: an unpinned prev takes a new
	// generation, whatever holds the old name.
	again, err := s.Put(ctx, owner, "pat", s.ref(sn, 1), []byte("back"), false)
	if err != nil {
		t.Fatalf("Put over a deleted name: %v", err)
	}
	if v, err := s.Get(ctx, owner, "pat", again); err != nil || string(v) != "back" {
		t.Fatalf("Get after re-adding = (%q, %v)", v, err)
	}
	if err := s.Delete(ctx, owner, "pat", again); err != nil {
		t.Fatal(err)
	}

	if os.Getenv("WARDYN_TEST_PG") != "" {
		pool := throwawayDB(t)
		secretstoretest.RunConformance(t, func(t *testing.T) secretstore.Store { return storeMode(t, pool, s, nil) })
	}
}
