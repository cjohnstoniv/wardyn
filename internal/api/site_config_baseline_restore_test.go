// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// TestSiteConfigCaptureRestoresThroughTheSDKWhateverTheStoredBaseline pins the documented
// `site-config get` / `site-config set` round trip against the real handler. PUT /site-config refuses a
// body that changes the egress baseline, so a capture restored after a reset (nothing stored), or after
// the security tier moved the baseline, used to be refused whole. The SDK now sends the document
// without the baseline: the restore lands, the stored baseline stays exactly as it was, and the
// result says the file's baseline was not applied. The server's refusal for any other caller stays.
func TestSiteConfigCaptureRestoresThroughTheSDKWhateverTheStoredBaseline(t *testing.T) {
	captured := types.SiteConfig{
		UpstreamProxyURL: "http://proxy.corp.example:3128",
		Egress:           &types.SiteEgress{BaselineHosts: []string{"llm.corp.example"}},
		InternalHosts:    []types.InternalHost{{HostSuffix: "corp.example", Baseline: true}, {HostSuffix: "other.example"}},
	}
	stored := func(t *testing.T, sc types.SiteConfig) (*client.Client, *fakeSiteConfigStore, *Server) {
		t.Helper()
		srv, fake, _ := egressBaselineServer(t, sc)
		ts := httptest.NewServer(panicFails(t, srv.Handler()))
		t.Cleanup(ts.Close)
		return &client.Client{BaseURL: ts.URL, Token: adminToken, HTTPClient: ts.Client()}, fake, srv
	}
	baseline := func(fake *fakeSiteConfigStore) ([]string, []string) {
		st := egressBaselineState(fake.cfg)
		return st.BaselineHosts, st.InternalHostSuffixes
	}

	t.Run("get then set of the unchanged document, baseline present", func(t *testing.T) {
		c, fake, _ := stored(t, captured)
		doc, err := c.GetSiteConfig(context.Background())
		if err != nil || doc.Egress == nil || !doc.InternalHosts[0].Baseline {
			t.Fatalf("GetSiteConfig = %+v, %v, want the baseline in the document", doc, err)
		}
		res, err := c.PutSiteConfigResult(context.Background(), doc)
		if err != nil {
			t.Fatalf("PutSiteConfigResult of the unchanged document: %v", err)
		}
		hosts, suffixes := baseline(fake)
		if res.EgressBaselineIgnored || !slices.Equal(hosts, []string{"llm.corp.example"}) || !slices.Equal(suffixes, []string{"corp.example"}) {
			t.Fatalf("ignored = %v, stored baseline = %v %v, want it kept and nothing reported", res.EgressBaselineIgnored, hosts, suffixes)
		}
	})

	t.Run("restore after a reset", func(t *testing.T) {
		c, fake, srv := stored(t, types.SiteConfig{})
		res, err := c.PutSiteConfigResult(context.Background(), captured)
		if err != nil {
			t.Fatalf("restore of a capture onto an empty install: %v", err)
		}
		hosts, suffixes := baseline(fake)
		if !res.EgressBaselineIgnored || len(hosts) != 0 || len(suffixes) != 0 || fake.cfg.UpstreamProxyURL != captured.UpstreamProxyURL {
			t.Fatalf("ignored = %v, stored baseline = %v %v, proxy = %q, want the rest restored and no baseline planted", res.EgressBaselineIgnored, hosts, suffixes, fake.cfg.UpstreamProxyURL)
		}
		// The guard itself is unchanged: the same document sent raw is still a governance write.
		raw, _ := json.Marshal(captured)
		if w := do(t, srv, http.MethodPut, "/api/v1/site-config", adminToken, string(raw)); w.Code != http.StatusBadRequest || errorReason(w) != reasonSiteConfigEgressViaOwnRoute {
			t.Fatalf("raw PUT of a changed baseline = %d %s, want 400 %s", w.Code, w.Body, reasonSiteConfigEgressViaOwnRoute)
		}
	})

	t.Run("restore after the security tier moved the baseline", func(t *testing.T) {
		moved := types.SiteConfig{
			Egress:        &types.SiteEgress{BaselineHosts: []string{"other.corp.example"}},
			InternalHosts: []types.InternalHost{{HostSuffix: "corp.example"}, {HostSuffix: "other.example", Baseline: true}},
		}
		c, fake, _ := stored(t, moved)
		res, err := c.PutSiteConfigResult(context.Background(), captured)
		if err != nil {
			t.Fatalf("restore of an older capture: %v", err)
		}
		hosts, suffixes := baseline(fake)
		if !res.EgressBaselineIgnored || !slices.Equal(hosts, []string{"other.corp.example"}) || !slices.Equal(suffixes, []string{"other.example"}) {
			t.Fatalf("ignored = %v, stored baseline = %v %v, want the stored baseline untouched", res.EgressBaselineIgnored, hosts, suffixes)
		}
	})

	t.Run("PutSiteConfig still gets the refusal for a changed baseline", func(t *testing.T) {
		c, fake, _ := stored(t, captured)
		changed := captured
		changed.Egress = &types.SiteEgress{BaselineHosts: []string{"evil.example"}}
		_, _, _, err := c.PutSiteConfig(context.Background(), changed)
		var apiErr *client.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest || apiErr.Reason != reasonSiteConfigEgressViaOwnRoute {
			t.Fatalf("PutSiteConfig of a changed baseline = %v, want 400 %s", err, reasonSiteConfigEgressViaOwnRoute)
		}
		if hosts, _ := baseline(fake); !slices.Equal(hosts, []string{"llm.corp.example"}) {
			t.Fatalf("stored baseline hosts = %v, want them untouched", hosts)
		}
	})

	// Only a baseline the file asserts and the install lacks is reported: a file silent about it (a
	// pre-0.9 MDM file) and one that agrees up to case and a trailing dot are not.
	for _, tc := range []struct {
		name string
		doc  types.SiteConfig
		want bool
	}{
		{"a file with no egress block and no marks is quiet", types.SiteConfig{InternalHosts: []types.InternalHost{{HostSuffix: "corp.example"}}}, false},
		{"an empty file is quiet", types.SiteConfig{}, false},
		{"the same baseline up to case and a trailing dot is quiet", types.SiteConfig{Egress: &types.SiteEgress{BaselineHosts: []string{"LLM.corp.example."}}}, false},
		{"a different egress block is reported", types.SiteConfig{Egress: &types.SiteEgress{BaselineHosts: []string{"other.corp.example"}}}, true},
		{"an empty egress block is reported", types.SiteConfig{Egress: &types.SiteEgress{}}, true},
		{"a mark the install lacks is reported", types.SiteConfig{InternalHosts: []types.InternalHost{{HostSuffix: "corp.example", Baseline: true}, {HostSuffix: "other.example", Baseline: true}}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _, _ := stored(t, captured)
			res, err := c.PutSiteConfigResult(context.Background(), tc.doc)
			if err != nil {
				t.Fatalf("PutSiteConfigResult: %v", err)
			}
			if res.EgressBaselineIgnored != tc.want {
				t.Fatalf("EgressBaselineIgnored = %v, want %v", res.EgressBaselineIgnored, tc.want)
			}
		})
	}
}

// TestSiteConfigCaptureRestoresThroughTheSDKWhateverTheStoredRecording: PUT /site-config refuses a body
// that changes the recording block, as it does the egress baseline, so the SDK sends the document
// without it: a restore lands, the stored level stays as it was, and the result says the file's level
// was not applied. The server's refusal for any other caller stays.
func TestSiteConfigCaptureRestoresThroughTheSDKWhateverTheStoredRecording(t *testing.T) {
	captured := types.SiteConfig{
		UpstreamProxyURL: "http://proxy.corp.example:3128",
		Recording:        &types.SiteRecording{Level: types.RecordingScreenActions},
	}
	stored := func(t *testing.T, sc types.SiteConfig) (*client.Client, *fakeSiteConfigStore, *Server) {
		t.Helper()
		srv, fake, _ := egressBaselineServer(t, sc)
		ts := httptest.NewServer(panicFails(t, srv.Handler()))
		t.Cleanup(ts.Close)
		return &client.Client{BaseURL: ts.URL, Token: adminToken, HTTPClient: ts.Client()}, fake, srv
	}

	t.Run("get then set of the unchanged document, recording present", func(t *testing.T) {
		c, fake, _ := stored(t, captured)
		doc, err := c.GetSiteConfig(context.Background())
		if err != nil || doc.Recording == nil {
			t.Fatalf("GetSiteConfig = %+v, %v, want the recording block in the document", doc, err)
		}
		res, err := c.PutSiteConfigResult(context.Background(), doc)
		if err != nil {
			t.Fatalf("PutSiteConfigResult of the unchanged document: %v", err)
		}
		if res.RecordingIgnored || fake.cfg.Recording == nil || *fake.cfg.Recording != *captured.Recording {
			t.Fatalf("ignored = %v, stored recording = %+v, want it kept and nothing reported", res.RecordingIgnored, fake.cfg.Recording)
		}
	})

	t.Run("restore after a reset", func(t *testing.T) {
		c, fake, srv := stored(t, types.SiteConfig{})
		res, err := c.PutSiteConfigResult(context.Background(), captured)
		if err != nil {
			t.Fatalf("restore of a capture onto an empty install: %v", err)
		}
		if !res.RecordingIgnored || fake.cfg.Recording != nil || fake.cfg.UpstreamProxyURL != captured.UpstreamProxyURL {
			t.Fatalf("ignored = %v, stored recording = %+v, proxy = %q, want the rest restored and no level planted", res.RecordingIgnored, fake.cfg.Recording, fake.cfg.UpstreamProxyURL)
		}
		// The guard itself is unchanged: the same document sent raw is still a governance write.
		raw, _ := json.Marshal(captured)
		if w := do(t, srv, http.MethodPut, "/api/v1/site-config", adminToken, string(raw)); w.Code != http.StatusBadRequest || errorReason(w) != reasonSiteConfigRecordingViaOwnRoute {
			t.Fatalf("raw PUT of a changed recording block = %d %s, want 400 %s", w.Code, w.Body, reasonSiteConfigRecordingViaOwnRoute)
		}
	})

	t.Run("restore after the security tier moved the level", func(t *testing.T) {
		moved := types.SiteConfig{Recording: &types.SiteRecording{Level: types.RecordingOff}}
		c, fake, _ := stored(t, moved)
		res, err := c.PutSiteConfigResult(context.Background(), captured)
		if err != nil {
			t.Fatalf("restore of an older capture: %v", err)
		}
		if !res.RecordingIgnored || fake.cfg.Recording == nil || *fake.cfg.Recording != *moved.Recording {
			t.Fatalf("ignored = %v, stored recording = %+v, want the stored level untouched", res.RecordingIgnored, fake.cfg.Recording)
		}
	})

	t.Run("PutSiteConfig still gets the refusal for a changed recording block", func(t *testing.T) {
		c, fake, _ := stored(t, captured)
		changed := captured
		changed.Recording = &types.SiteRecording{Level: types.RecordingOff}
		_, _, _, err := c.PutSiteConfig(context.Background(), changed)
		var apiErr *client.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest || apiErr.Reason != reasonSiteConfigRecordingViaOwnRoute {
			t.Fatalf("PutSiteConfig of a changed recording block = %v, want 400 %s", err, reasonSiteConfigRecordingViaOwnRoute)
		}
		if fake.cfg.Recording == nil || *fake.cfg.Recording != *captured.Recording {
			t.Fatalf("stored recording = %+v, want it untouched", fake.cfg.Recording)
		}
	})

	// Only a level the file asserts and the install lacks is reported: a file silent about it is not,
	// and an empty block reads as the unset default the server compares it with.
	for _, tc := range []struct {
		name   string
		stored types.SiteConfig
		doc    types.SiteConfig
		want   bool
	}{
		{"a file with no recording block is quiet", captured, types.SiteConfig{}, false},
		{"the same block is quiet", captured, types.SiteConfig{Recording: &types.SiteRecording{Level: types.RecordingScreenActions}}, false},
		{"an empty block over none stored is quiet", types.SiteConfig{}, types.SiteConfig{Recording: &types.SiteRecording{}}, false},
		{"a different level is reported", captured, types.SiteConfig{Recording: &types.SiteRecording{Level: types.RecordingTerminal}}, true},
		{"a lock the install lacks is reported", captured, types.SiteConfig{Recording: &types.SiteRecording{Level: types.RecordingScreenActions, Locked: true}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _, _ := stored(t, tc.stored)
			res, err := c.PutSiteConfigResult(context.Background(), tc.doc)
			if err != nil {
				t.Fatalf("PutSiteConfigResult: %v", err)
			}
			if res.RecordingIgnored != tc.want {
				t.Fatalf("RecordingIgnored = %v, want %v", res.RecordingIgnored, tc.want)
			}
		})
	}
}

// A captured document that names the assistant block applies twice through the SDK while its first apply removes a
// marked provider: the server drops the mark, so the block the file still names is no longer the stored one.
func TestSiteConfigCaptureAppliesAgainAfterItDropsAnAssistantMark(t *testing.T) {
	block := &types.AssistantSettings{Compose: true, Providers: []types.AssistantProviderMark{assistantTestMark("direct", true, false)}}
	srv, fake, _ := egressBaselineServer(t, assistantSiteConfig(block, assistantTestProvider("direct", "uid-1", types.ModelProviderAnthropicAPIKey, "m")))
	ts := httptest.NewServer(panicFails(t, srv.Handler()))
	t.Cleanup(ts.Close)
	c := &client.Client{BaseURL: ts.URL, Token: adminToken, HTTPClient: ts.Client()}
	doc, err := c.GetSiteConfig(context.Background())
	if err != nil || doc.Assistant == nil {
		t.Fatalf("GetSiteConfig = %+v, %v, want the assistant block in the document", doc, err)
	}
	doc.ModelProviders = &types.ModelProviders{Providers: []types.ModelProvider{}}
	for i := range 2 {
		res, err := c.PutSiteConfigResult(context.Background(), doc)
		if err != nil {
			t.Fatalf("apply %d: %v", i+1, err)
		}
		if a := fake.cfg.Assistant; !res.AssistantIgnored || a == nil || !a.Compose || len(a.Providers) != 0 {
			t.Fatalf("apply %d: ignored = %v, stored block = %+v, want the mark gone, the rest kept and the difference reported", i+1, res.AssistantIgnored, a)
		}
	}
}
