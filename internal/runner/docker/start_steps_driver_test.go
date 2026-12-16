// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/moby/moby/client"
)

// failingStartDocker is fakeDocker with the daemon refusing the engine info call (infoErr) or the
// agent's create (createErr), and every removal taking cleanupDelay: a rollback that is slow after a
// failure that was fast.
type failingStartDocker struct {
	*fakeDocker
	agent        string
	infoErr      error
	createErr    error
	cleanupDelay time.Duration
}

func (f *failingStartDocker) Info(ctx context.Context, opts client.InfoOptions) (client.SystemInfoResult, error) {
	if f.infoErr != nil {
		return client.SystemInfoResult{}, f.infoErr
	}
	return f.fakeDocker.Info(ctx, opts)
}

func (f *failingStartDocker) ContainerCreate(ctx context.Context, opts client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	if opts.Name == f.agent && f.createErr != nil {
		return client.ContainerCreateResult{}, f.createErr
	}
	return f.fakeDocker.ContainerCreate(ctx, opts)
}

func (f *failingStartDocker) ContainerRemove(ctx context.Context, id string, opts client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	time.Sleep(f.cleanupDelay)
	return f.fakeDocker.ContainerRemove(ctx, id, opts)
}

func (f *failingStartDocker) NetworkRemove(ctx context.Context, id string, opts client.NetworkRemoveOptions) (client.NetworkRemoveResult, error) {
	time.Sleep(f.cleanupDelay)
	return f.fakeDocker.NetworkRemove(ctx, id, opts)
}

// startStepsRecord runs create against the driver on c and returns the one "sandbox start steps"
// record it logged, as a decoded JSON object, with create's error.
func startStepsRecord(t *testing.T, c dockerAPI) (map[string]any, error) {
	t.Helper()
	var logged bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logged, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	d := newWithClient(c, Config{ProxyImage: "wardyn-proxy:dev"})
	_, err := d.CreateSandbox(context.Background(), testSpec())
	var rec map[string]any
	for _, line := range bytes.Split(logged.Bytes(), []byte("\n")) {
		var m map[string]any
		if json.Unmarshal(line, &m) == nil && m["msg"] == "sandbox start steps" {
			if rec != nil {
				t.Fatalf("more than one sandbox start steps record: %s", logged.String())
			}
			rec = m
		}
	}
	if rec == nil {
		t.Fatalf("no sandbox start steps record logged: %s", logged.String())
	}
	return rec, err
}

// TestCreateSandbox_FailureBeforeTheFirstStepNamesSetup: the engine info call fails before any step
// opens, and the record still names where.
func TestCreateSandbox_FailureBeforeTheFirstStepNamesSetup(t *testing.T) {
	f := newFakeDocker()
	rec, err := startStepsRecord(t, &failingStartDocker{fakeDocker: f, infoErr: errors.New("daemon down")})
	if err == nil {
		t.Fatal("CreateSandbox succeeded with the engine info call refused")
	}
	if got := rec["failed_step"]; got != "setup" {
		t.Fatalf("failed_step = %v, want setup (record %v)", got, rec)
	}
}

// TestCreateSandbox_FailedStepTimeExcludesTheRollback: the agent create is refused at once, then the
// rollback takes 200ms a removal. The record names agent_create and its time stays far under the
// cleanup's, which total_ms still holds.
func TestCreateSandbox_FailedStepTimeExcludesTheRollback(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	spec := testSpec()
	const cleanupDelay = 200 * time.Millisecond
	rec, err := startStepsRecord(t, &failingStartDocker{fakeDocker: f, agent: agentContainerName(spec.RunID),
		createErr: errors.New("create refused"), cleanupDelay: cleanupDelay})
	if err == nil {
		t.Fatal("CreateSandbox succeeded with the agent create refused")
	}
	if got := rec["failed_step"]; got != "agent_create" {
		t.Fatalf("failed_step = %v, want agent_create (record %v)", got, rec)
	}
	if ms, ok := rec["agent_create_ms"].(float64); !ok {
		t.Errorf("agent_create_ms is absent or not a number (record %v)", rec)
	} else if time.Duration(ms)*time.Millisecond >= cleanupDelay {
		t.Errorf("agent_create_ms = %v, which includes the %v rollback", ms, cleanupDelay)
	}
	if ms, ok := rec["total_ms"].(float64); !ok || time.Duration(ms)*time.Millisecond < cleanupDelay {
		t.Errorf("total_ms = %v, want the rollback's %v in the total", ms, cleanupDelay)
	}
}
