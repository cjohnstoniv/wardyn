// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// mdmRenewStore is a store with one running run on one runner and the site config of an mdmEnv. The runner has no
// action pending for the run, so a request relayed through it passes the relay binding.
type mdmRenewStore struct {
	anyRunLive
	store.RunnerStore
	site      *mdmStore
	run       types.AgentRun
	rn        types.Runner
	runnerErr error
}

func (m *mdmRenewStore) GetSiteConfig(ctx context.Context) (types.SiteConfig, error) {
	return m.site.GetSiteConfig(ctx)
}

func (m *mdmRenewStore) GetRun(_ context.Context, id uuid.UUID) (types.AgentRun, error) {
	run := m.run
	run.ID, run.State, run.UpdatedAt = id, types.RunRunning, time.Now().UTC()
	return run, nil
}

func (m *mdmRenewStore) GetRunner(context.Context, uuid.UUID) (types.Runner, error) {
	return m.rn, m.runnerErr
}

func (*mdmRenewStore) RunHasPendingRunnerAction(context.Context, uuid.UUID) (bool, error) {
	return false, nil
}

// macRun is a running macOS VM run on rn.
func macRun(rn types.Runner) types.AgentRun {
	id := rn.ID
	return types.AgentRun{Placement: types.PlacementLocal, RunnerID: &id, MachineKind: types.MachineMacOSVM}
}

// The renewal re-check answers the placement verdict for the runner as stored: a pass, no CA or a run that is
// not a macOS VM goes on; a certificate that fails is final; a check that cannot be made now is retried.
func TestMDMRenewalRefusal(t *testing.T) {
	e := newMDMEnv(t)
	e.serveCRL(e.crl(1, 48*time.Hour, 5))
	good := e.runner(e.leaf(7, -time.Hour, 24*time.Hour))
	revoked := e.runner(e.leaf(5, -time.Hour, 24*time.Hour))
	expired := e.runner(e.leaf(8, -48*time.Hour, -time.Hour))
	stale := e.runner(e.leaf(7, -time.Hour, 24*time.Hour))
	old := e.clock.now().Add(-mdmMaxPossessionAge)
	stale.DeviceCertReportedAt = &old
	noCA := &mdmStore{cfg: types.SiteConfig{Runners: &types.RunnerSettings{Enabled: true}}}
	readErr := errors.New("read failed")
	for _, c := range []struct {
		name      string
		run       types.AgentRun
		rn        types.Runner
		runnerErr error
		site      *mdmStore
		crlDown   bool
		want      string
		says      string
	}{
		{name: "current certificate", run: macRun(good), rn: good},
		{name: "a container run is not checked", run: types.AgentRun{RunnerID: &revoked.ID}, rn: revoked},
		{name: "no CA set", run: macRun(revoked), rn: revoked, site: noCA},
		{name: "no CA set and the runner read fails", run: macRun(good), runnerErr: readErr, site: noCA},
		{name: "revoked", run: macRun(revoked), rn: revoked, want: reasonDeviceCertRefused, says: "was revoked on "},
		{name: "expired", run: macRun(expired), rn: expired, want: reasonDeviceCertRefused, says: "expired on "},
		{name: "runner gone", run: macRun(good), runnerErr: store.ErrNotFound, want: reasonDeviceCertRefused, says: "has not presented"},
		{name: "report not current", run: macRun(stale), rn: stale, want: reasonDeviceCertUnchecked, says: "no current device certificate report"},
		{name: "runner read fails", run: macRun(good), runnerErr: readErr, want: reasonDeviceCertUnchecked, says: "could not be read"},
		{name: "CRL cannot be fetched", run: macRun(good), rn: good, crlDown: true, want: reasonDeviceCertUnchecked, says: "could not be checked: status"},
		{name: "site config read fails", run: macRun(good), rn: good, site: &mdmStore{err: readErr}, want: reasonDeviceCertUnchecked, says: "could not be checked"},
	} {
		t.Run(c.name, func(t *testing.T) {
			site := e.store
			if c.site != nil {
				site = c.site
			}
			st := &mdmRenewStore{site: site, rn: c.rn, runnerErr: c.runnerErr}
			srv := &Server{cfg: Config{Store: st, Now: e.clock.now}}
			if c.crlDown {
				e.handle(nil)
				defer e.serveCRL(e.crl(1, 48*time.Hour, 5))
			}
			reason, sentence := srv.mdmRenewalRefusal(context.Background(), c.run)
			if reason != c.want || !strings.Contains(sentence, c.says) {
				t.Fatalf("got (%q, %q), want (%q, containing %q)", reason, sentence, c.want, c.says)
			}
		})
	}
}

// The renew door gives a macOS sandbox no token once its Mac's certificate is revoked (403, final, audited) or while
// the certificate cannot be checked (503, retried), and renews it while the certificate passes.
func TestTokenRenew_RechecksTheMacsDeviceCertificate(t *testing.T) {
	e := newMDMEnv(t)
	e.serveCRL(e.crl(1, 48*time.Hour, 5))
	for _, c := range []struct {
		name   string
		rn     types.Runner
		down   bool
		code   int
		reason string
	}{
		{"passes", e.runner(e.leaf(7, -time.Hour, 24*time.Hour)), false, http.StatusOK, ""},
		{"revoked", e.runner(e.leaf(5, -time.Hour, 24*time.Hour)), false, http.StatusForbidden, "run_device_cert_refused"},
		{"CRL cannot be fetched", e.runner(e.leaf(7, -time.Hour, 24*time.Hour)), true, http.StatusServiceUnavailable, "run_device_cert_unchecked"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.down {
				e.handle(nil)
				defer e.serveCRL(e.crl(1, 48*time.Hour, 5))
			}
			h := newHarness(t)
			cfg := baseTestConfig(h, &mdmRenewStore{site: e.store, run: macRun(c.rn), rn: c.rn})
			cfg.Now = e.clock.now
			// A run on a runner asks through its runner's relay; anything else is refused relay_required first.
			relayed := func(tb testing.TB, next http.Handler) http.Handler {
				inner := panicFails(tb, next)
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					inner.ServeHTTP(w, r.WithContext(relayConnContext(r.Context(), relayedConn{runner: c.rn.ID})))
				})
			}
			w := doVia(t, relayed, New(cfg), http.MethodPost, "/api/v1/internal/token/renew", h.mintRunToken(t, uuid.New()), "")
			if w.Code != c.code || (c.reason != "" && errorReason(w) != c.reason) {
				t.Fatalf("code = %d reason = %q, want %d %q; body=%s", w.Code, errorReason(w), c.code, c.reason, w.Body.String())
			}
			if c.reason == "" {
				return
			}
			ev := lastAuditEvent(t, h.audit.snapshot(), "identity.renew")
			if ev.Outcome != "denied" || !strings.Contains(string(ev.Data), c.reason) {
				t.Fatalf("audit row %+v, want identity.renew denied with reason %q", ev, c.reason)
			}
		})
	}
}
