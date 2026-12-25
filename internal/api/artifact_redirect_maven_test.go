// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A Maven mirror's settings.xml, as the run receives it, names the run's proxy for http and https: with
// Maven 3.9's native transport, downloads used only the settings.xml proxy, and an https mirror an https entry.
func TestPlanArtifactRedirect_MavenSettingsCarryTheRunProxy(t *testing.T) {
	s := &Server{cfg: Config{Now: time.Now}}
	sc := types.SiteConfig{EgressRedirects: []types.EgressRedirect{{
		From: "https://repo.maven.apache.org/maven2", To: "https://nexus.corp.example:8443/repository/maven-public/", Ecosystem: "maven",
	}}}
	plan := s.planArtifactRedirect(context.Background(), types.AgentRun{ID: uuid.New()}, sc, []string{"repo.maven.apache.org"}, nil, "http://wardyn-proxy:3128")
	settings := decodeSSOFiles(t, plan.configB64)[".m2/settings.xml"]
	for _, want := range []string{
		"<url>https://nexus.corp.example:8443/repository/maven-public/</url>",
		"<protocol>http</protocol>", "<protocol>https</protocol>",
		"<host>wardyn-proxy</host>", "<port>3128</port>",
	} {
		if !strings.Contains(settings, want) {
			t.Errorf("the run's ~/.m2/settings.xml lacks %q:\n%s", want, settings)
		}
	}
}

// A run gets the config of the mirrors its egress names, by the public registry or the mirror's own host. The others
// come only to a run that can still reach an unlisted host, as defaults agent-run writes where there is no file, ahead
// of the proxies-only settings.xml.
func TestPlanArtifactRedirection_ToolConfigFollowsTheRunsEgress(t *testing.T) {
	s := &Server{cfg: Config{Now: time.Now}}
	sc := types.SiteConfig{EgressRedirects: []types.EgressRedirect{
		{From: "https://registry.npmjs.org", To: "https://npm.corp.example/npm/", Ecosystem: "npm"},
		{From: "https://pypi.org", To: "https://pip.corp.example/simple", Ecosystem: "pip"},
		{From: "https://repo.maven.apache.org/maven2", To: "https://mvn.corp.example/maven/", Ecosystem: "maven"},
		{From: "https://proxy.golang.org", To: "https://go.corp.example/go", Ecosystem: "go"},
	}}
	for name, tc := range map[string]struct {
		policy             types.RunPolicySpec
		config, defaults   []string
		goproxy, mavenFrom string
	}{
		"unlisted hosts refused": {types.RunPolicySpec{AllowedDomains: []string{"registry.npmjs.org", "pip.corp.example:443"}},
			[]string{".npmrc", ".config/pip/pip.conf"}, []string{".m2/settings.xml"}, "", "proxies"},
		"unlisted hosts asked about": {types.RunPolicySpec{AllowedDomains: []string{"registry.npmjs.org"}, FirstUseApproval: types.FirstUseDenyWithReview},
			[]string{".npmrc"}, []string{".config/pip/pip.conf", ".m2/settings.xml"}, "https://go.corp.example/go", "mirror"},
		"all egress": {types.RunPolicySpec{AllowAllEgress: true},
			nil, []string{".npmrc", ".config/pip/pip.conf", ".m2/settings.xml"}, "https://go.corp.example/go", "mirror"},
	} {
		t.Run(name, func(t *testing.T) {
			env := map[string]string{"WARDYN_ARTIFACT_DEFAULTS_B64": encodeArtifactConfig(map[string]string{".m2/settings.xml": "proxies"})}
			s.planArtifactRedirection(context.Background(), types.AgentRun{ID: uuid.New()}, sc, nil, nil, adoEntraRun{}, false, &tc.policy, env, "http://wardyn-proxy:3128")
			for key, want := range map[string][]string{"WARDYN_ARTIFACT_CONFIG_B64": tc.config, "WARDYN_ARTIFACT_DEFAULTS_B64": tc.defaults} {
				files := decodeArtifactConfigForTest(t, env[key])
				if len(files) != len(want) {
					t.Errorf("%s holds %d files, want %v: %v", key, len(files), want, files)
				}
				for _, f := range want {
					if files[f] == "" {
						t.Errorf("%s lacks %s", key, f)
					}
				}
			}
			if env["GOPROXY"] != tc.goproxy {
				t.Errorf("GOPROXY = %q, want %q", env["GOPROXY"], tc.goproxy)
			}
			// The first record of a path is the one that lands.
			first, _, _ := strings.Cut(env["WARDYN_ARTIFACT_DEFAULTS_B64"][strings.Index(env["WARDYN_ARTIFACT_DEFAULTS_B64"], ".m2/"):], "\n")
			if got := decodeArtifactConfigForTest(t, first)[".m2/settings.xml"]; strings.Contains(got, "<mirrors>") != (tc.mavenFrom == "mirror") {
				t.Errorf("the first settings.xml default is %q, want the %s one", got, tc.mavenFrom)
			}
		})
	}
}

// With no mirror, a JVM run still gets a proxies-only ~/.m2/settings.xml for Maven Central, delivered for
// agent-run to write only where the image has none; a run with no JVM tools gets none, as with MAVEN_OPTS.
func TestBuildBaseSandboxEnv_MavenProxyDefaults(t *testing.T) {
	run := types.AgentRun{CreatedBy: "op", Agent: "claude-code"}
	env := buildBaseSandboxEnv(run, "http://proxy.corp.example:8080", &toolchainNeeds{jvmTools: true})
	settings := decodeSSOFiles(t, env["WARDYN_ARTIFACT_DEFAULTS_B64"])[".m2/settings.xml"]
	for _, want := range []string{"<protocol>https</protocol>", "<host>proxy.corp.example</host>", "<port>8080</port>"} {
		if !strings.Contains(settings, want) {
			t.Errorf("the defaults' ~/.m2/settings.xml lacks %q:\n%s", want, settings)
		}
	}
	if strings.Contains(settings, "<mirrors>") {
		t.Errorf("the defaults' ~/.m2/settings.xml names a mirror:\n%s", settings)
	}
	if got := buildBaseSandboxEnv(run, "http://proxy.corp.example:8080", &toolchainNeeds{goTools: true})["WARDYN_ARTIFACT_DEFAULTS_B64"]; got != "" {
		t.Errorf("a run with no JVM tools got Maven defaults %q", got)
	}
}
