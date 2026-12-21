// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"github.com/zalando/go-keyring"
)

// assistantOrg is an organisation that answers the tool routes and counts the requests it saw, with the bearer
// and the body of each.
type assistantOrg struct {
	srv *httptest.Server
	mu  sync.Mutex
	got []assistantSeen
}

type assistantSeen struct {
	method, path, query, bearer string
	body                        map[string]json.RawMessage
}

func newAssistantOrg(t *testing.T) *assistantOrg {
	t.Helper()
	o := &assistantOrg{}
	o.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen := assistantSeen{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery,
			bearer: strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &seen.body)
		o.mu.Lock()
		o.got = append(o.got, seen)
		o.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(o.srv.Close)
	return o
}

func (o *assistantOrg) seen() []assistantSeen {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]assistantSeen(nil), o.got...)
}

// The bearer comes from --token or WARDYN_ASSISTANT_TOKEN and from nowhere else: the admin and personal token
// variables and a stored sign-in are never sent, and with none of the two set the command exits 2 before any
// request.
func TestAssistantBearerRule(t *testing.T) {
	for _, tc := range []struct {
		name       string
		env        map[string]string
		stored     bool
		flag       string
		wantBearer string // "" = exit 2 with no request
	}{
		{name: "only the admin token variable", env: map[string]string{"WARDYN_ADMIN_TOKEN": "admin-secret"}},
		{name: "only the personal token variable", env: map[string]string{"WARDYN_TOKEN": "personal-secret"}},
		{name: "a stored sign-in only", stored: true},
		{name: "--token", flag: "flag-token", wantBearer: "flag-token"},
		{name: "the assistant variable", env: map[string]string{"WARDYN_ASSISTANT_TOKEN": "env-token"}, wantBearer: "env-token"},
		{name: "both", env: map[string]string{"WARDYN_ASSISTANT_TOKEN": "env-token"}, flag: "flag-token", wantBearer: "flag-token"},
		{name: "the assistant variable beside the admin one", env: map[string]string{"WARDYN_ASSISTANT_TOKEN": "env-token", "WARDYN_ADMIN_TOKEN": "admin-secret"}, wantBearer: "env-token"},
		{name: "an empty --token falls back to the variable", env: map[string]string{"WARDYN_ASSISTANT_TOKEN": "env-token", "WARDYN_ADMIN_TOKEN": "admin-secret"}, flag: "-", wantBearer: "env-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cliEnv(t, nil)
			org := newAssistantOrg(t)
			t.Setenv("WARDYN_ASSISTANT_TOKEN", "")
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if tc.stored {
				raw, err := json.Marshal(cliItem{SessionID: uuid.New(), AccessToken: "stored-access", AccessExpiresAt: time.Now().Add(time.Hour)})
				if err != nil {
					t.Fatal(err)
				}
				if err := keyring.Set(cliKeyringService, org.srv.URL, string(raw)); err != nil {
					t.Fatal(err)
				}
			}
			for _, cmd := range [][]string{{"assistant", "tools"}, {"assistant", "call", "read", "--target", "run:new"}} {
				args := append(cmd, "--url", org.srv.URL)
				switch tc.flag {
				case "":
				case "-":
					args = append(args, "--token", "")
				default:
					args = append(args, "--token", tc.flag)
				}
				before := len(org.seen())
				_, _, err := runCLI(t, "", args...)
				got := org.seen()[before:]
				if tc.wantBearer == "" {
					if err == nil || exitCodeFor(err) != 2 || len(got) != 0 {
						t.Errorf("%v: err %v (exit %d), %d requests, want exit 2 and none", cmd, err, exitCodeFor(err), len(got))
					}
					continue
				}
				if err != nil || len(got) != 1 || got[0].bearer != tc.wantBearer {
					t.Errorf("%v: err %v, requests %+v, want one with bearer %q", cmd, err, got, tc.wantBearer)
				}
			}
		})
	}
}

// `tools` asks the person-token list for a purpose; `call` posts the purpose, the target and the arguments, with
// the purpose defaulting by the target's kind, and prints the server's JSON.
func TestAssistantCallsWire(t *testing.T) {
	cliEnv(t, nil)
	org := newAssistantOrg(t)
	t.Setenv("WARDYN_ASSISTANT_TOKEN", "tok")

	out, _, err := runCLI(t, "", "assistant", "tools", "--purpose", "review", "--url", org.srv.URL)
	if err != nil || strings.TrimSpace(out) != `{"ok":true}` {
		t.Fatalf("tools = %q, %v", out, err)
	}
	if _, _, err := runCLI(t, "", "assistant", "tools", "--url", org.srv.URL); err != nil {
		t.Fatal(err)
	}
	change := uuid.NewString()
	if _, _, err := runCLI(t, `{"target_kind":"change"}`, "assistant", "call", "narrowing_check", "--target", "change:"+change, "--input", "-", "--url", org.srv.URL); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI(t, "", "assistant", "call", "read", "--target", "template:new", "--url", org.srv.URL); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI(t, "", "assistant", "call", "read", "--target", "run:new", "--purpose", "review", "--url", org.srv.URL); err != nil {
		t.Fatal(err)
	}
	got := org.seen()
	if len(got) != 5 {
		t.Fatalf("%d requests, want 5: %+v", len(got), got)
	}
	if got[0].method != http.MethodGet || got[0].path != "/api/v1/assistant/tools" || got[0].query != "purpose=review" {
		t.Errorf("tools with a purpose = %+v", got[0])
	}
	if got[1].query != "" {
		t.Errorf("tools with no purpose sent query %q", got[1].query)
	}
	for i, want := range []struct{ name, purpose, kind, id, args string }{
		{"narrowing_check", "review", "change", change, `{"target_kind":"change"}`},
		{"read", "compose", "template", "new", ""},
		{"read", "review", "run", "new", ""},
	} {
		g := got[2+i]
		if g.method != http.MethodPost || g.path != "/api/v1/assistant/tools/"+want.name {
			t.Errorf("call %d = %s %s", i, g.method, g.path)
		}
		var purpose string
		var target struct{ Kind, ID string }
		_ = json.Unmarshal(g.body["purpose"], &purpose)
		_ = json.Unmarshal(g.body["target"], &target)
		if purpose != want.purpose || target.Kind != want.kind || target.ID != want.id || string(g.body["args"]) != want.args {
			t.Errorf("call %d body = %s %+v %s, want %+v", i, purpose, target, g.body["args"], want)
		}
	}
}

// A malformed command line exits 2 with the usage line and sends nothing.
func TestAssistantUsageErrors(t *testing.T) {
	cliEnv(t, nil)
	org := newAssistantOrg(t)
	t.Setenv("WARDYN_ASSISTANT_TOKEN", "tok")
	for _, args := range [][]string{
		{"call", "read"},
		{"call", "read", "--target", "run"},
		{"call", "read", "--target", "run:"},
		{"call", "read", "--target", "unit:new"},
		{"call", "read", "--target", "change:new"},
		{"call", "read", "--target", "device:abc"},
		{"call", "read", "--target", "run:new", "--purpose", "other"},
		{"call", "read", "--target", "run:new", "--input", "/no/such/file"},
		{"tools", "--purpose", "other"},
	} {
		_, _, err := runCLI(t, "", append(append([]string{"assistant"}, args...), "--url", org.srv.URL)...)
		if err == nil || exitCodeFor(err) != 2 || !strings.Contains(err.Error(), "usage: ") {
			t.Errorf("assistant %v: err %v (exit %d), want exit 2 with the usage line", args, err, exitCodeFor(err))
		}
	}
	if _, _, err := runCLI(t, "not json", "assistant", "call", "read", "--target", "run:new", "--input", "-", "--url", org.srv.URL); err == nil || exitCodeFor(err) != 2 {
		t.Errorf("--input that is not JSON: err %v, want exit 2", err)
	}
	if got := org.seen(); len(got) != 0 {
		t.Errorf("%d requests went out, want none: %+v", len(got), got)
	}
}

// The assistant bearer gets the same cleartext warning as the root's: over plain http:// to a host that is not
// loopback it is named on stderr.
func TestAssistantBearerPlaintextWarning(t *testing.T) {
	cliEnv(t, nil)
	t.Setenv("WARDYN_CLI_ALLOW_PLAINTEXT", "")
	old := authHintFor
	t.Cleanup(func() { authHintFor = old })
	for _, tc := range []struct {
		url      string
		wantWarn bool
	}{
		{"http://wardyn.corp.example:8080", true},
		{"http://127.0.0.1:8080", false},
		{"https://wardyn.corp.example", false},
	} {
		cmd := &cobra.Command{}
		cmd.Flags().String("url", tc.url, "")
		var errOut strings.Builder
		cmd.SetErr(&errOut)
		if _, err := assistantClient(cmd, "assistant-secret"); err != nil {
			t.Fatalf("%s: %v", tc.url, err)
		}
		if got := strings.Contains(errOut.String(), "cleartext"); got != tc.wantWarn {
			t.Errorf("%s: warned=%v, want %v (stderr %q)", tc.url, got, tc.wantWarn, errOut.String())
		}
	}
}
