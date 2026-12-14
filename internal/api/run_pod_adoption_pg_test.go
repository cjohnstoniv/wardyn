// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/testutil"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Postgres-backed: an adopted run's create door. Until the server publishes pod adoption every create is
// refused; a seam stands in for the published capability so each check behind it can answer.

const adoptedRunBody = `{"experience":"background","no_repositories_or_drives":true,"workload":{"kind":"adopted","namespace":"team-a",` +
	`"containers":[{"name":"app","image":"` + adoptedImage + `","cpu_millis":100,"memory_mib":128}]}}`

// adoptionReadyServer is a Postgres-backed server whose pod-adoption capability reads ready, with the start held
// until the proxy's readback as an adopted run requires.
func adoptionReadyServer(t *testing.T) (*Server, store.PG) {
	t.Helper()
	srv, pool := pgHarnessWithRunner(t, &fakeRunner{})
	srv.cfg.StartAfterReadback = true
	srv.adoptionReady = func(context.Context, runPlacement, string) (bool, string) { return true, "" }
	return srv, store.NewPG(pool)
}

func runCount(t *testing.T, pg store.PG) int {
	t.Helper()
	runs, err := pg.ListRuns(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return len(runs)
}

func wantFieldUnavailable(t *testing.T, code int, body []byte, field, sentence string) {
	t.Helper()
	var b errorBody
	if code != http.StatusUnprocessableEntity || json.Unmarshal(body, &b) != nil || b.Reason != reasonRequestFieldUnavailable ||
		b.Field != field || !strings.Contains(b.Error, sentence) {
		t.Fatalf("answer %d %s, want 422 %s naming %s and %q", code, body, reasonRequestFieldUnavailable, field, sentence)
	}
}

// TestAdoptedCreateDarkUntilCapability_PG: an otherwise valid adopted create is refused on workload.namespace
// while no capability is published, and no run row exists.
func TestAdoptedCreateDarkUntilCapability_PG(t *testing.T) {
	srv, pool := pgHarnessWithRunner(t, &fakeRunner{})
	srv.cfg.StartAfterReadback = true
	pg := store.NewPG(pool)
	before := runCount(t, pg)
	w := do(t, srv, http.MethodPost, "/api/v1/runs", adminToken, adoptedRunBody)
	wantFieldUnavailable(t, w.Code, w.Body.Bytes(), "workload.namespace", "no governed namespace for adopted pods")
	if after := runCount(t, pg); after != before {
		t.Errorf("runs went from %d to %d: a refused create left a row", before, after)
	}
}

// TestAdoptedCreateRefusesIdempotencyKey_PG: an Idempotency-Key on an adopted create is refused naming the header,
// and no key is kept.
func TestAdoptedCreateRefusesIdempotencyKey_PG(t *testing.T) {
	srv, pg := adoptionReadyServer(t)
	pool := pg.Pool
	key := uuid.NewString()
	before := runCount(t, pg)
	w := postRunWithKey(t, srv, key, adoptedRunBody)
	wantFieldUnavailable(t, w.Code, w.Body.Bytes(), "Idempotency-Key", "cannot be kept for a replay")
	if n := keyRows(t, pool, key); n != 0 {
		t.Errorf("%d key rows kept for a refused adopted create, want 0", n)
	}
	if after := runCount(t, pg); after != before {
		t.Errorf("runs went from %d to %d", before, after)
	}
}

// TestAdoptedCreateRefusedUnderRecordingRequired_PG: where the organisation requires recording, an adopted create
// is refused with the recording sentence and leaves no run.
func TestAdoptedCreateRefusedUnderRecordingRequired_PG(t *testing.T) {
	srv, pg := adoptionReadyServer(t)
	srv.cfg.RecordingStore = fsRecordingStore(t)
	org, err := pg.GetRunnerPoolOrgDefaults(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	prior := org.Recording
	org.Recording = types.RecordingRequired
	if _, _, err := pg.PutRunnerPoolOrgDefaults(context.Background(), org, "admin"); err != nil {
		t.Fatal(err)
	}
	// The database is shared: put the setting back as it was, past the revision the write above bumped and the
	// store's rule that an empty recording keeps the stored one, or every later create in the package is refused.
	t.Cleanup(func() {
		if _, err := pg.Pool.Exec(context.Background(), `UPDATE runner_pool_org_defaults SET recording = $1`, string(prior)); err != nil {
			t.Error(err)
		}
	})
	before := runCount(t, pg)
	w := do(t, srv, http.MethodPost, "/api/v1/runs", adminToken, adoptedRunBody)
	wantFieldUnavailable(t, w.Code, w.Body.Bytes(), "workload.namespace",
		"your organisation requires session recording, which Wardyn cannot do inside a pod it did not create")
	if after := runCount(t, pg); after != before {
		t.Errorf("runs went from %d to %d", before, after)
	}
}

// TestAdoptedCreateNeedsStartAfterReadback_PG: with the switch off an adopted create is refused, and on it is not.
func TestAdoptedCreateNeedsStartAfterReadback_PG(t *testing.T) {
	srv, pg := adoptionReadyServer(t)
	srv.cfg.StartAfterReadback = false
	before := runCount(t, pg)
	w := do(t, srv, http.MethodPost, "/api/v1/runs", adminToken, adoptedRunBody)
	wantFieldUnavailable(t, w.Code, w.Body.Bytes(), "workload.namespace",
		"adopted pods need WARDYN_START_AFTER_READBACK on, so the run's proxy is proven before the pod starts")
	if after := runCount(t, pg); after != before {
		t.Errorf("runs went from %d to %d", before, after)
	}
	srv.cfg.StartAfterReadback = true
	if w := do(t, srv, http.MethodPost, "/api/v1/runs", adminToken, adoptedRunBody); w.Code != http.StatusCreated {
		t.Fatalf("with the switch on: %d %s, want 201", w.Code, w.Body.String())
	}
}

// TestAdoptedCreateAnswersTicketOnce_PG: the 201 carries a 43-character ticket and the waiting view, the store
// keeps its SHA-256, and no later read and no audit row holds the ticket or its hash.
func TestAdoptedCreateAnswersTicketOnce_PG(t *testing.T) {
	srv, pg := adoptionReadyServer(t)
	w := do(t, srv, http.MethodPost, "/api/v1/runs", adminToken, adoptedRunBody)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var created struct {
		types.AgentRun
		AdoptionTicket string `json:"adoption_ticket"`
		Adoption       struct {
			Namespace       string `json:"namespace"`
			State           string `json:"state"`
			PodRequirements struct {
				SchedulingGate string            `json:"scheduling_gate"`
				Labels         map[string]string `json:"labels"`
			} `json:"pod_requirements"`
		} `json:"adoption"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	ticket := created.AdoptionTicket
	if len(ticket) != 43 || created.Adoption.State != "waiting" || created.Adoption.Namespace != "team-a" ||
		created.Adoption.PodRequirements.SchedulingGate != "wardyn.dev/adopt" || created.Adoption.PodRequirements.Labels["wardyn.run-id"] != created.ID.String() {
		t.Fatalf("201 = %s, want a 43-character ticket and the waiting view", w.Body.String())
	}
	if !created.BackgroundOnly() {
		t.Errorf("experience %q: an adopted run is stored as a background run", created.Experience)
	}

	stored, err := pg.RunPodAdoption(context.Background(), created.ID)
	if err != nil || stored == nil {
		t.Fatalf("stored adoption %+v, %v", stored, err)
	}
	sum := sha256.Sum256([]byte(ticket))
	if string(stored.TicketSHA256) != string(sum[:]) || stored.Namespace != "team-a" || len(stored.Containers) != 1 {
		t.Errorf("stored %+v, want the hash of the ticket string", stored)
	}

	get := do(t, srv, http.MethodGet, "/api/v1/runs/"+created.ID.String(), adminToken, "")
	if get.Code != http.StatusOK {
		t.Fatalf("get: %d %s", get.Code, get.Body.String())
	}
	assertNoTicket(t, "GET /runs/{id}", get.Body.Bytes(), ticket, sum[:])
	var view struct {
		Adoption struct {
			State string `json:"state"`
		} `json:"adoption"`
	}
	if err := json.Unmarshal(get.Body.Bytes(), &view); err != nil || view.Adoption.State != "waiting" {
		t.Errorf("GET adoption = %s (%v), want state waiting", get.Body.String(), err)
	}

	var row *types.AuditEvent
	waitFor(t, "the run.create row", func() bool {
		for _, ev := range srv.cfg.Audit.(*recRecorder).snapshot() {
			if ev.Action == "run.create" && ev.Outcome == "success" && ev.RunID != nil && *ev.RunID == created.ID {
				row = &ev
				return true
			}
		}
		return false
	})
	assertNoTicket(t, "the run.create row", row.Data, ticket, sum[:])
	var data struct {
		PodAdoption struct {
			Namespace  string           `json:"namespace"`
			Containers []map[string]any `json:"containers"`
		} `json:"pod_adoption"`
	}
	if err := json.Unmarshal(row.Data, &data); err != nil || data.PodAdoption.Namespace != "team-a" || len(data.PodAdoption.Containers) != 1 {
		t.Fatalf("run.create data %s (%v), want pod_adoption with the namespace and one container", row.Data, err)
	}
	for _, k := range []string{"name", "image", "cpu_millis", "memory_mib", "image_admission"} {
		if _, ok := data.PodAdoption.Containers[0][k]; !ok {
			t.Errorf("the row's container has no %q: %v", k, data.PodAdoption.Containers[0])
		}
	}
}

// assertNoTicket fails when body holds the ticket, its hash in any common spelling, or the field names.
func assertNoTicket(t *testing.T, where string, body []byte, ticket string, hash []byte) {
	t.Helper()
	s := string(body)
	for _, bad := range []string{ticket, hex.EncodeToString(hash), base64.StdEncoding.EncodeToString(hash), base64.RawURLEncoding.EncodeToString(hash),
		"adoption_ticket", "ticket_sha256"} {
		if strings.Contains(s, bad) {
			t.Errorf("%s holds %q: %s", where, bad, s)
		}
	}
}

// TestAdoptedCreateRefusedBelowL3Autonomy_PG: a member whose profile bounds the run's posture at L1 or L2 is refused
// an adopted workload, as a command run is, and the refusal leaves no run; at L3 the same request is created.
func TestAdoptedCreateRefusedBelowL3Autonomy_PG(t *testing.T) {
	for _, tc := range []struct {
		level types.AutonomyLevel
		want  int
	}{
		{types.AutonomyL1, http.StatusForbidden},
		{types.AutonomyL2, http.StatusForbidden},
		{types.AutonomyL3, http.StatusCreated},
	} {
		t.Run(string(tc.level), func(t *testing.T) {
			pool := throwawayPGPool(t)
			testutil.SetBoundaryNoLimits(t, pool)
			pg := store.NewPG(pool)
			ctx := context.Background()
			profile, err := pg.UpsertGovernanceUnit(ctx, types.GovernanceUnit{
				Name:      "adopted-autonomy",
				Ceiling:   types.RunPolicySpec{MinConfinementClass: types.CC2},
				Limits:    types.GovernanceLimits{AutonomyRubric: autonomyRubric(tc.level)},
				CreatedBy: "seed",
			})
			if err != nil {
				t.Fatalf("seed profile: %v", err)
			}
			if _, err := pg.UpsertGovernanceMembership(ctx, types.GovernanceMembership{
				SubjectType: types.CapabilitySubjectUserType, Subject: types.UserTypeStandard, UnitID: profile.ID,
			}); err != nil {
				t.Fatalf("seed assignment: %v", err)
			}
			// The workload's image is granted, so the image door passes and the posture is what answers. image is a
			// widening kind: an allow counts only while the kind is enforced (capRead.steps step 4).
			if _, err := pg.PutCapabilityEnforcement(ctx, map[string]bool{capImage: true}); err != nil {
				t.Fatalf("enforce images: %v", err)
			}
			if _, err := pg.UpsertCapabilityGrant(ctx, types.CapabilityGrant{SubjectType: types.CapabilitySubjectAll,
				Capability: capImage, Value: adoptedImage, Effect: types.CapabilityAllow, CreatedBy: "seed"}); err != nil {
				t.Fatalf("seed image grant: %v", err)
			}
			h := newHarness(t)
			cfg := baseTestConfig(h, pg)
			audit := &recRecorder{}
			cfg.Audit = audit
			cfg.Broker = h.broker
			cfg.Runner = &fakeRunner{}
			cfg.OIDC = &oidc.Authenticator{}
			cfg.StartAfterReadback = true
			cfg.DefaultPolicy = types.RunPolicySpec{MinConfinementClass: types.CC2}
			srv := New(cfg)
			srv.adoptionReady = func(context.Context, runPlacement, string) (bool, string) { return true, "" }
			member := ssoSession(t, "sub-adopted-member", "member@corp.example", oidc.RoleUser)

			before := runCount(t, pg)
			w := doSSO(t, srv, http.MethodPost, "/api/v1/runs", member, adoptedRunBody)
			if w.Code != tc.want {
				t.Fatalf("create at %s = %d %s, want %d", tc.level, w.Code, w.Body.String(), tc.want)
			}
			after := runCount(t, pg)
			if tc.want == http.StatusForbidden {
				var b errorBody
				if json.Unmarshal(w.Body.Bytes(), &b) != nil || !strings.Contains(b.Error, "an adopted workload is not allowed") {
					t.Errorf("refusal %s, want it to name the adopted workload", w.Body.String())
				}
				if got := lastAuthzDenied(audit.snapshot()); got != "runs.workload" {
					t.Errorf("refusal target = %q, want runs.workload", got)
				}
				if after != before {
					t.Errorf("runs went from %d to %d: a refused create left a row", before, after)
				}
			} else if after != before+1 {
				t.Errorf("runs went from %d to %d, want one new run", before, after)
			}
		})
	}
}
