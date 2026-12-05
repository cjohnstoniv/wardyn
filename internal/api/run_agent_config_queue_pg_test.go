// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// agentConfigSwitch sets the organisation's storage.user_drive.no_agent_config, keeping the rest of the site config.
func (e *queueEnv) agentConfigSwitch(off bool) {
	e.t.Helper()
	ctx := context.Background()
	sc, err := e.pg.GetSiteConfig(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	if sc.WorkspaceProviders == nil {
		sc.WorkspaceProviders = &types.WorkspaceProviders{}
	}
	if sc.WorkspaceProviders.Storage == nil {
		sc.WorkspaceProviders.Storage = &types.StorageProviders{}
	}
	if sc.WorkspaceProviders.Storage.UserDrive == nil {
		sc.WorkspaceProviders.Storage.UserDrive = &types.UserDriveProvider{}
	}
	sc.WorkspaceProviders.Storage.UserDrive.NoAgentConfig = off
	if _, err := e.pg.PutSiteConfig(ctx, sc); err != nil {
		e.t.Fatal(err)
	}
}

// agentConfigDrive is a drive the person owns.
func (e *queueEnv) agentConfigDrive() types.UserDrive {
	e.t.Helper()
	mine, err := e.pg.CreateMemberDrive(context.Background(), types.UserDrive{Name: "Mine", Backend: types.DriveBackendDockerVolume,
		OwnerSubject: types.CanonicalUserSubject(e.personP), CreatedBy: e.personP}, 3)
	if err != nil {
		e.t.Fatal(err)
	}
	return mine
}

// agentConfigLaunch posts the person's background run into pool with the drive attached, with agent_config as asked.
func (e *queueEnv) agentConfigLaunch(pool types.RunnerPool, drive uuid.UUID, agentConfig bool, extra string) (queuedLaunchAnswer, *httptest.ResponseRecorder) {
	e.t.Helper()
	entry := fmt.Sprintf(`{"drive_id":%q}`, drive)
	if agentConfig {
		entry = fmt.Sprintf(`{"drive_id":%q,"agent_config":true}`, drive)
	}
	body := strings.Replace(endBody("background", `"runner_pool_id":"`+pool.ID.String()+`"`+extra),
		`"no_repositories_or_drives":true`, `"drives":[`+entry+`]`, 1)
	w := e.call(e.person, http.MethodPost, "/api/v1/runs", body)
	return decodeJSON[queuedLaunchAnswer](e.t, w), w
}

// agentConfigRequested is run.create's agent_config_requested on a success row of the run, and whether any holds it.
func (e *queueEnv) agentConfigRequested(id uuid.UUID) ([]any, bool) {
	e.t.Helper()
	rows := e.waitAudit(id, "run.create")
	for _, ev := range rows {
		if ev.Outcome != "success" {
			continue
		}
		if asked, ok := queueAuditData(e.t, ev)["agent_config_requested"].([]any); ok {
			return asked, true
		}
	}
	return nil, false
}

// The drive's agent config reaches the sandbox's env and run.create, whether the launch starts at once or after
// waiting in the pool's queue, and a launch without the flag has neither.
func TestPG_AgentConfigReachesDispatchAtOnceAndAfterTheQueue(t *testing.T) {
	e := newQueueEnv(t)
	e.srv.cfg.RunnerTarget = "docker"
	mine := e.agentConfigDrive()
	pool := e.cappedPool("Shared", 1)
	// A capped pool queues every launch, so the pool is uncapped for the launches that start at once.
	e.exec(`UPDATE runner_pools SET limits = limits - 'max_concurrent_runs', revision = revision + 1 WHERE id = $1`, pool.ID)
	end := func(id uuid.UUID) {
		e.exec(`UPDATE agent_runs SET state = 'COMPLETED', ended_at = now() WHERE id = $1`, id)
	}

	at, w := e.agentConfigLaunch(e.reread(pool), mine.ID, true, "")
	if w.Code != http.StatusCreated || at.State == types.RunQueued {
		t.Fatalf("the first launch = %d %s, want it started at once", w.Code, w.Body)
	}
	now := e.specFor(at.ID)
	if len(now.Drives) != 1 || now.Env[agentConfigDirsEnv] == "" || now.Env[agentConfigDirsEnv] != now.Drives[0].Target {
		t.Fatalf("at once: env %q, drives %+v, want the env to be the drive's target", now.Env[agentConfigDirsEnv], now.Drives)
	}
	if asked, ok := e.agentConfigRequested(at.ID); !ok || !slices.Equal(asked, []any{now.Drives[0].Target}) {
		t.Errorf("at once: run.create agent_config_requested = %v, want [%s]", asked, now.Drives[0].Target)
	}
	end(at.ID)

	plain, w := e.agentConfigLaunch(e.reread(pool), mine.ID, false, "")
	if w.Code != http.StatusCreated || plain.State == types.RunQueued {
		t.Fatalf("the launch without the flag = %d %s, want it started at once", w.Code, w.Body)
	}
	if env := e.specFor(plain.ID).Env; env[agentConfigDirsEnv] != "" {
		t.Errorf("without the flag: env %q, want none", env[agentConfigDirsEnv])
	}
	if asked, ok := e.agentConfigRequested(plain.ID); ok {
		t.Errorf("without the flag: run.create agent_config_requested = %v, want none", asked)
	}
	end(plain.ID)

	e.exec(`UPDATE runner_pools SET limits = jsonb_set(limits, '{max_concurrent_runs}', '1'::jsonb), revision = revision + 1 WHERE id = $1`, pool.ID)
	occupant := e.occupy(pool)
	queued, w := e.agentConfigLaunch(e.reread(pool), mine.ID, true, "")
	if w.Code != http.StatusCreated || queued.State != types.RunQueued {
		t.Fatalf("the launch into a full pool = %d %s, want 201 QUEUED", w.Code, w.Body)
	}
	e.free(occupant)
	e.sweep()
	e.waitStarted(queued.ID)
	later := e.specFor(queued.ID)
	if later.Env[agentConfigDirsEnv] != now.Env[agentConfigDirsEnv] {
		t.Errorf("after the queue: env %q, at once %q, want the same", later.Env[agentConfigDirsEnv], now.Env[agentConfigDirsEnv])
	}
	if asked, ok := e.agentConfigRequested(queued.ID); !ok || !slices.Equal(asked, []any{now.Drives[0].Target}) {
		t.Errorf("after the queue: run.create agent_config_requested = %v, want [%s]", asked, now.Drives[0].Target)
	}
}

// The queue's start asks again: the switch and the drive are read as they are then, not as they were at launch.
func TestPG_AgentConfigQueueStartRecheck(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(e *queueEnv, drive types.UserDrive)
		reason string // "" starts the run
	}{
		"switch off":    {func(e *queueEnv, _ types.UserDrive) { e.agentConfigSwitch(true) }, "drive_agent_config_off"},
		"drive deleted": {func(e *queueEnv, d types.UserDrive) { e.exec(`DELETE FROM user_drives WHERE id = $1`, d.ID) }, "drive_not_found"},
		"kept":          {func(*queueEnv, types.UserDrive) {}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			e := newQueueEnv(t)
			e.srv.cfg.RunnerTarget = "docker"
			mine := e.agentConfigDrive()
			pool := e.cappedPool("Busy", 1)
			occupant := e.occupy(pool)
			queued, w := e.agentConfigLaunch(pool, mine.ID, true, "")
			if w.Code != http.StatusCreated || queued.State != types.RunQueued {
				t.Fatalf("launch with her drive into a full pool = %d %s; want 201 QUEUED", w.Code, w.Body)
			}
			tc.change(e, mine)
			e.free(occupant)
			if tc.reason == "" {
				e.waitStarted(queued.ID)
				if got := e.specFor(queued.ID).Env[agentConfigDirsEnv]; got == "" {
					t.Error("a start that kept the switch and the drive has no WARDYN_AGENT_CONFIG_DIRS")
				}
				return
			}
			got := e.waitFailed(queued.ID)
			if got.StatusDetail != "queue: "+tc.reason {
				t.Errorf("status_detail = %q, want queue: %s", got.StatusDetail, tc.reason)
			}
			if got.SPIFFEID != "" || len(e.audits(got.ID, "identity.mint")) != 0 {
				t.Error("a refused start minted an identity")
			}
		})
	}
}

// A scheduled start is the queue's start: the switch, turned on while the run waited, ends it at its time.
func TestPG_AgentConfigScheduledStartRecheck(t *testing.T) {
	e := newQueueEnv(t)
	e.srv.cfg.RunnerTarget = "docker"
	t.Setenv(envScheduledRuns, "1")
	mine := e.agentConfigDrive()
	pool := e.cappedPool("Night", 5)
	out, w := e.agentConfigLaunch(pool, mine.ID, true, scheduleAt(time.Hour))
	if w.Code != http.StatusCreated || out.State != types.RunQueued {
		t.Fatalf("the scheduled launch = %d %s, want 201 QUEUED", w.Code, w.Body)
	}
	e.agentConfigSwitch(true)
	e.due(out.ID)
	e.sweep()
	got := e.waitFailed(out.ID)
	if got.StatusDetail != "queue: drive_agent_config_off" {
		t.Errorf("status_detail = %q, want queue: drive_agent_config_off", got.StatusDetail)
	}
	if got.SPIFFEID != "" || len(e.audits(got.ID, "identity.mint")) != 0 {
		t.Error("a refused start minted an identity")
	}
}
