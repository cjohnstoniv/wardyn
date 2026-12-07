// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

func TestParseAWSSigV4Required(t *testing.T) {
	remote, local := types.PlacementRemote, types.PlacementLocal
	for _, tc := range []struct {
		raw  string
		want []types.Placement
		bad  string
	}{
		{"", nil, ""},
		{"  ", nil, ""},
		{"remote", []types.Placement{remote}, ""},
		{" Local ", []types.Placement{local}, ""},
		{"remote,local", []types.Placement{remote, local}, ""},
		{"local, remote,", []types.Placement{local, remote}, ""},
		{"remote,remote", []types.Placement{remote}, ""},
		{"both", nil, `"both"`},
		{"remote,cloud", nil, `"cloud"`},
	} {
		got, err := ParseAWSSigV4Required(tc.raw)
		if tc.bad != "" {
			if err == nil || !strings.Contains(err.Error(), tc.bad) || !strings.Contains(err.Error(), "WARDYN_AWS_SIGV4_REQUIRED") {
				t.Errorf("ParseAWSSigV4Required(%q) error = %v, want one naming the setting and %s", tc.raw, err, tc.bad)
			}
			continue
		}
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("ParseAWSSigV4Required(%q) = %v, %v, want %v", tc.raw, got, err, tc.want)
		}
	}
}

// A listed placement whose lane is not re-signed is refused with the reason sentence; a re-signed lane, an
// unlisted placement and an empty list are not.
func TestAWSSigV4RequiredRefusal(t *testing.T) {
	signed, unsigned := awsSigV4Why{}, awsSigV4Why{Code: awsSigV4WhyUnsignedHost, Host: "bedrock.corp.example.com"}
	for _, tc := range []struct {
		name      string
		required  []types.Placement
		placement types.Placement
		why       awsSigV4Why
		refused   bool
	}{
		{"listed, not re-signed", []types.Placement{types.PlacementRemote}, types.PlacementRemote, unsigned, true},
		{"listed, re-signable", []types.Placement{types.PlacementRemote}, types.PlacementRemote, signed, false},
		{"unlisted placement", []types.Placement{types.PlacementLocal}, types.PlacementRemote, unsigned, false},
		{"empty list", nil, types.PlacementRemote, unsigned, false},
		{"local listed", []types.Placement{types.PlacementLocal}, types.PlacementLocal, unsigned, true},
		{"no placement reads as remote", []types.Placement{types.PlacementRemote}, "", unsigned, true},
		{"no placement, remote unlisted", []types.Placement{types.PlacementLocal}, "", unsigned, false},
	} {
		s := &Server{cfg: Config{AWSSigV4Required: tc.required}}
		msg := s.awsSigV4RequiredRefusal(types.AgentRun{Placement: tc.placement}, tc.why)
		if (msg != "") != tc.refused {
			t.Errorf("%s: refusal = %q, want refused %v", tc.name, msg, tc.refused)
		}
		if tc.refused && (!strings.Contains(msg, "the proxy cannot sign for bedrock.corp.example.com") || !strings.Contains(msg, "WARDYN_AWS_SIGV4_REQUIRED")) {
			t.Errorf("%s: refusal %q names neither the reason nor the setting", tc.name, msg)
		}
	}
	if got := awsSigV4RequiredAudit(unsigned); got["reason"] != "aws_sigv4_required" || got["aws_signing_reason"] != awsSigV4WhyUnsignedHost ||
		got["aws_signing_host"] != "bedrock.corp.example.com" {
		t.Errorf("awsSigV4RequiredAudit = %v", got)
	}
}

// bedrockSSOCreateFixture is dispatchBedrockSSORun's server, stopped before the create: a refused run never
// reaches a sandbox for the helper to wait on.
func bedrockSSOCreateFixture(t *testing.T, set func(*Config)) *Server {
	t.Helper()
	srv := providerRunFixture(t, types.SiteConfig{ModelProviders: providerBlock(awsSSOTestProvider())}, &capStore{}, nil)
	srv.cfg.Secrets = &memSecrets{m: map[string][]byte{}, owned: map[string]map[string][]byte{}}
	srv.cfg.AWSSSOProxyInject = true
	set(&srv.cfg)
	blob := createRenewalBlob()
	blob.ExpiresAt = time.Now().Add(2 * time.Hour)
	storeSSOBlobFor(t, srv, createRenewalOwner, blob)
	return srv
}

// requireRefusedRow waits for the run.create failure row of the run in a create answer and checks it names the
// reason and the lane's reason; CreateSandbox must never have run.
func requireRefusedRow(t *testing.T, rec *recRecorder, fr *fakeRunner, created []byte) {
	t.Helper()
	var run struct {
		ID uuid.UUID `json:"id"`
	}
	if err := json.Unmarshal(created, &run); err != nil || run.ID == uuid.Nil {
		t.Fatalf("create answer %s has no run id (%v)", created, err)
	}
	ev := waitForRecAudit(t, rec, run.ID, "run.create", "failure")
	var d map[string]any
	if err := json.Unmarshal(ev.Data, &d); err != nil {
		t.Fatal(err)
	}
	if d["reason"] != "aws_sigv4_required" || d["aws_signing_reason"] != awsSigV4WhyOff || !strings.Contains(d["error"].(string), "WARDYN_AWS_SIGV4_REQUIRED") {
		t.Fatalf("run.create failure row = %v, want reason aws_sigv4_required, aws_signing_reason %s and an error naming the setting", d, awsSigV4WhyOff)
	}
	time.Sleep(20 * time.Millisecond)
	fr.mu.Lock()
	defer fr.mu.Unlock()
	if fr.createCalls != 0 {
		t.Fatalf("CreateSandbox calls = %d, want 0: a refused run starts nothing", fr.createCalls)
	}
}

// Through dispatch, on each AWS lane: a listed placement whose lane keeps the old path (the switch is off here,
// which boot refuses beside a list but the lane judges as any other reason) is refused before a sandbox; a
// re-signed lane on a listed placement dispatches; an unlisted placement keeps the old path.
func TestAWSSigV4RequiredDispatch(t *testing.T) {
	remote := []types.Placement{types.PlacementRemote}
	t.Run("bedrock_sso/refused", func(t *testing.T) {
		rec := &recRecorder{}
		srv := bedrockSSOCreateFixture(t, func(c *Config) { c.AWSSigV4Required, c.Audit = remote, rec })
		res := postCreate(t, srv)
		if res.code != http.StatusCreated {
			t.Fatalf("create = %d %s, want 201", res.code, res.body)
		}
		requireRefusedRow(t, rec, srv.cfg.Runner.(*fakeRunner), []byte(res.body))
	})
	t.Run("bedrock_sso/re-signed", func(t *testing.T) {
		spec := dispatchBedrockSSORun(t, func(c *Config) { c.AWSSigV4AtProxy, c.AWSSigV4Required = true, remote })
		if spec.ProxyConfig.AWSSigV4 == nil {
			t.Fatal("a re-signed lane on a listed placement was not dispatched with its re-signer")
		}
	})
	t.Run("bedrock_sso/unlisted", func(t *testing.T) {
		spec := dispatchBedrockSSORun(t, func(c *Config) { c.AWSSigV4Required = []types.Placement{types.PlacementLocal} })
		if spec.ProxyConfig.AWSSigV4 != nil {
			t.Fatal("an unlisted placement lost its old path")
		}
	})
	t.Run("aws_cli/refused", func(t *testing.T) {
		f, ref := cliAWSFixture(t)
		rec := &recRecorder{}
		f.srv.cfg.AWSSigV4Required, f.srv.cfg.Audit = remote, rec
		putCLIBlob(t, f.srv.cfg.Secrets.(*memSecrets), capSub, cliAWSBlob())
		w := f.ask(t, componentDoors[0], componentBody(ref))
		if w.Code != http.StatusCreated {
			t.Fatalf("create = %d %s, want 201", w.Code, w.Body.String())
		}
		requireRefusedRow(t, rec, f.srv.cfg.Runner.(*fakeRunner), w.Body.Bytes())
	})
	t.Run("aws_cli/re-signed", func(t *testing.T) {
		spec := dispatchAWSCLIRun(t, func(c *Config) { c.AWSSigV4AtProxy, c.AWSSigV4Required = true, remote })
		if spec.ProxyConfig.AWSSigV4 == nil {
			t.Fatal("a re-signed lane on a listed placement was not dispatched with its re-signer")
		}
	})
	t.Run("aws_cli/unlisted", func(t *testing.T) {
		spec := dispatchAWSCLIRun(t, func(c *Config) { c.AWSSigV4Required = []types.Placement{types.PlacementLocal} })
		if spec.ProxyConfig.AWSSigV4 != nil {
			t.Fatal("an unlisted placement lost its old path")
		}
	})
}

// The setup advisory says a run is refused, not that it falls back, once a placement is required.
func TestAWSSigV4FallbackCheckSaysRefused(t *testing.T) {
	private := brSSOProvider()
	private.ID, private.Bedrock.BaseURL = "bedrock-glued", brBaseURL
	sc := types.SiteConfig{ModelProviders: &types.ModelProviders{Providers: []types.ModelProvider{private}}}
	mp := []SetupModelProvider{{ID: private.ID, Kind: string(private.Kind)}}
	s := &Server{cfg: Config{AWSSigV4AtProxy: true, AWSSSOProxyInject: true, AWSSigV4Required: []types.Placement{types.PlacementRemote}}}
	got := s.awsSigV4FallbackChecks(sc, mp)
	if len(got) != 1 || !strings.Contains(got[0].Detail, "REFUSED") || !strings.Contains(got[0].Detail, "WARDYN_AWS_SIGV4_REQUIRED") ||
		!strings.Contains(got[0].Detail, "REFUSED on the placements remote (") {
		t.Fatalf("checks = %+v, want one that says the runs are refused on the placement remote", got)
	}
}
