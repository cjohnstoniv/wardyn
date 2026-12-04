// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestProofPlatform: a proxy image is proven for the platform its sidecars are pulled on, which is the sandbox node's
// (--arch) or the Docker engine's, never this process's own architecture.
func TestProofPlatform(t *testing.T) {
	old := engineArch
	t.Cleanup(func() { engineArch = old })
	other := "arm64"
	if runtime.GOARCH == "arm64" {
		other = "amd64"
	}
	engineArch = func(context.Context) string { return other }
	if got := proofPlatform(context.Background(), ""); got != "linux/"+other {
		t.Errorf("engine on %s, runner on %s: platform %q", other, runtime.GOARCH, got)
	}
	if got := proofPlatform(context.Background(), "s390x"); got != "linux/s390x" {
		t.Errorf("a pinned node arch: platform %q, want linux/s390x", got)
	}
	engineArch = func(context.Context) string { return "" }
	if got := proofPlatform(context.Background(), ""); got != "" {
		t.Errorf("an engine that cannot say its architecture: platform %q, want none", got)
	}
}

// TestProofAuth: the proof reads a registry with the credentials of the file WARDYN_REGISTRY_AUTH_FILE names and with
// none when it is unset, and a file it cannot use is reported without its content.
func TestProofAuth(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) string {
		p := filepath.Join(dir, "config.json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == registryAuthFileEnv {
				return v
			}
			return ""
		}
	}
	if _, ok, err := proofAuth(env("")).Lookup("mirror.example"); ok || err != nil {
		t.Errorf("unset: credential %v, error %v, want none", ok, err)
	}
	// "dXNlcjpzZWNyZXQ=" is user:secret.
	auth := proofAuth(env(write(`{"auths":{"mirror.example":{"auth":"dXNlcjpzZWNyZXQ="}}}`)))
	if a, ok, err := auth.Lookup("mirror.example"); !ok || err != nil || a.Username != "user" || a.Password != "secret" {
		t.Errorf("configured: credential %v for user %q, error %v", ok, a.Username, err)
	}
	if _, ok, _ := auth.Lookup("other.example"); ok {
		t.Error("a credential answered for a registry the file does not name")
	}
	var logged strings.Builder
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	helper := proofAuth(env(write(`{"credsStore":"desktop","auths":{"mirror.example":{"auth":"dXNlcjpzZWNyZXQ="}}}`)))
	if _, _, err := helper.Lookup("mirror.example"); err == nil {
		t.Error("a file naming a credential helper was used")
	}
	if !strings.Contains(logged.String(), registryAuthFileEnv) || strings.Contains(logged.String(), "secret") || strings.Contains(logged.String(), "dXNlcjpzZWNyZXQ=") {
		t.Errorf("the unusable file was not reported by its setting, or the report carries its content:\n%s", logged.String())
	}
}
