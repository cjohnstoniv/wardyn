// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

func TestParseWorkspaceSourceArg(t *testing.T) {
	cases := []struct {
		in      string
		want    sdk.WorkspaceSource
		wantErr bool
	}{
		{
			in:   "dir:/src/api@/work/api",
			want: sdk.WorkspaceSource{Type: sdk.WorkspaceSourceTypeLocalDir, Path: "/src/api", Target: "/work/api"},
		},
		{
			in:   "dir:/src/api",
			want: sdk.WorkspaceSource{Type: sdk.WorkspaceSourceTypeLocalDir, Path: "/src/api"},
		},
		{
			in:   "repo:org/lib",
			want: sdk.WorkspaceSource{Type: sdk.WorkspaceSourceTypeRepo, Source: "org/lib"},
		},
		{
			in:   "repo:org/lib@/work/lib",
			want: sdk.WorkspaceSource{Type: sdk.WorkspaceSourceTypeRepo, Source: "org/lib", Target: "/work/lib"},
		},
		{
			// An "@" in the clone URL is the URL's; the target follows the last "@" and starts with "/".
			in:   "repo:ssh://git@github.com/acme/web",
			want: sdk.WorkspaceSource{Type: sdk.WorkspaceSourceTypeRepo, Source: "ssh://git@github.com/acme/web"},
		},
		{
			in:   "repo:git@github.com:acme/web.git@/work/web",
			want: sdk.WorkspaceSource{Type: sdk.WorkspaceSourceTypeRepo, Source: "git@github.com:acme/web.git", Target: "/work/web"},
		},
		{
			in:   "ephemeral:@/home/scratch",
			want: sdk.WorkspaceSource{Type: sdk.WorkspaceSourceTypeEphemeral, Target: "/home/scratch"},
		},
		{
			in:   "ephemeral:",
			want: sdk.WorkspaceSource{Type: sdk.WorkspaceSourceTypeEphemeral},
		},
		{in: "dir:", wantErr: true},    // no path
		{in: "repo:", wantErr: true},   // no slug
		{in: "bogus:x", wantErr: true}, // unknown type
		{in: "no-colon-here", wantErr: true},
	}
	for _, c := range cases {
		got, err := parseWorkspaceSourceArg(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("parseWorkspaceSourceArg(%q): want error, got %+v", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseWorkspaceSourceArg(%q): unexpected error: %v", c.in, err)
			continue
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("parseWorkspaceSourceArg(%q) = %+v, want %+v", c.in, got, c.want)
		}
	}
}

func TestWorkspaceComposition(t *testing.T) {
	cases := []struct {
		name string
		ws   sdk.Workspace
		want string
	}{
		{
			name: "single local_dir",
			ws:   sdk.Workspace{Sources: []sdk.WorkspaceSource{{Type: sdk.WorkspaceSourceTypeLocalDir, Path: "/src/api"}}},
			want: "local_dir /src/api",
		},
		{
			name: "single repo",
			ws:   sdk.Workspace{Sources: []sdk.WorkspaceSource{{Type: sdk.WorkspaceSourceTypeRepo, Source: "org/lib"}}},
			want: "repo org/lib",
		},
		{
			name: "two dirs one repo",
			ws: sdk.Workspace{Sources: []sdk.WorkspaceSource{
				{Type: sdk.WorkspaceSourceTypeLocalDir, Path: "/a"},
				{Type: sdk.WorkspaceSourceTypeLocalDir, Path: "/b"},
				{Type: sdk.WorkspaceSourceTypeRepo, Source: "org/lib"},
			}},
			want: "2 dirs · 1 repo",
		},
		{
			name: "no sources",
			ws:   sdk.Workspace{},
			want: "no sources",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := workspaceComposition(c.ws); got != c.want {
				t.Errorf("workspaceComposition() = %q, want %q", got, c.want)
			}
		})
	}
}

// The first source is the primary one, so --add and --attach keep the order given.
func TestWorkspaceCreate_KeepsSourceOrderAcrossAddAndAttach(t *testing.T) {
	var sent sdk.WorkspaceRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			_ = json.NewDecoder(r.Body).Decode(&sent)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(types.Workspace{ID: uuid.New()})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"kind": string(sdk.SourceRepo), "locator": "org/app"})
	}))
	t.Cleanup(srv.Close)

	if out, err := execCmdCapture(t, "workspace", "create", "--attach", uuid.NewString(), "--add", "ephemeral:", "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatalf("create: %v\n%s", err, out)
	}
	if len(sent.Sources) != 2 || sent.Sources[0].Source != "org/app" || sent.Sources[1].Type != sdk.WorkspaceSourceTypeEphemeral {
		t.Errorf("sources = %+v, want the attached repository first", sent.Sources)
	}
}
