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
