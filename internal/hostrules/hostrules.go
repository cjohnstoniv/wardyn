// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package hostrules holds host-shape rules and artifact-registry tables that runtime
// governance paths depend on — approval write-back, egress substitution, site-config
// validation, and the artifact-redirect emitter. A leaf package (extracted from
// internal/workspacescan) so both can depend on it without a cycle: it imports only the
// standard library and internal/javatrust, the source of the run's JVM proxy settings.
package hostrules

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/javatrust"
)

// suggestedHostRE is the post-validation charset for an egress host (lowercased, port/path
// stripped); a dot is required so a bare word can't masquerade as a host.
var suggestedHostRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)

// ValidApprovedHost reports whether h is a plain lowercase dotted host of the exact shape
// the approved-egress API accepts (no scheme/port/path/wildcard; wildcards stay a
// policy-allowlist privilege).
func ValidApprovedHost(h string) bool {
	return strings.Contains(h, ".") && suggestedHostRE.MatchString(h)
}

// HostOf extracts the lowercase host of an http(s) URL, or "" if unparseable.
func HostOf(rawURL string) string {
	s := strings.TrimSpace(rawURL)
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	// Userinfo ("user.name:pw@host") sits before the first '/', '?' or '#'; drop it first, or the cut
	// below stops inside the user name.
	authority := s
	if i := strings.IndexAny(authority, "/?#"); i >= 0 {
		authority = authority[:i]
	}
	if i := strings.LastIndexByte(authority, '@'); i >= 0 {
		s = s[i+1:]
	}
	if i := strings.IndexAny(s, "/:"); i >= 0 {
		s = s[:i]
	}
	s = strings.ToLower(s)
	if ValidApprovedHost(s) {
		return s
	}
	return ""
}

// ecosystemPublicHosts maps an artifact ecosystem key (matching
// types.EgressRedirect.Ecosystem) to the public-registry hosts a corporate redirect
// replaces. maven maps to Central's mirror hosts; plugins.gradle.org is a separate concern
// a mirror override doesn't touch.
var ecosystemPublicHosts = map[string][]string{
	"npm":   {"registry.npmjs.org"},
	"pip":   {"pypi.org", "files.pythonhosted.org"},
	"go":    {"proxy.golang.org", "sum.golang.org"},
	"cargo": {"crates.io", "static.crates.io", "index.crates.io"},
	"maven": {"repo.maven.apache.org", "repo1.maven.org"}, // repo1 is Central's canonical host
	"nuget": {"api.nuget.org"},
}

// PublicRegistryHosts returns the public-registry hosts a corporate redirect replaces for
// an artifact ecosystem, or nil for an unknown key. The egress-substitution layer drops
// these and adds the corp host when the operator configures a redirect for that ecosystem.
func PublicRegistryHosts(ecosystem string) []string {
	return ecosystemPublicHosts[ecosystem]
}

// RegistryRole is what one public-registry host does for its ecosystem's tool. A stored redirect row carries no
// role: it is read from the row's From host here, so a row saved before roles existed has the role it always had.
type RegistryRole int

const (
	// RoleCompanion is a download, checksum or file host. Its redirect never names the mirror's index; it wins
	// only when its ecosystem has no row for a host with a better role, and then the last such row wins.
	RoleCompanion RegistryRole = iota
	// RoleFallbackIndex is a host that was taken as the index before roles were explicit and is not the tool's
	// real one. It wins over a companion and loses to an index.
	RoleFallbackIndex
	// RoleIndex is the host the tool's own package index lives on: the first of the ecosystem's public hosts,
	// except where registryRoles says otherwise.
	RoleIndex
)

// registryRoles lists the hosts whose role is not "the first public host is the index, every other is a
// companion". Cargo's first host, crates.io, is its web and API host; its sparse index is index.crates.io, and
// crates.io stays a fallback so a cargo redirect configured for it alone keeps naming the mirror, as it did.
var registryRoles = map[string]map[string]RegistryRole{
	"cargo": {"index.crates.io": RoleIndex, "crates.io": RoleFallbackIndex, "static.crates.io": RoleCompanion},
}

// RoleOfRegistryHost is the role host has for ecosystem's tool: RoleCompanion for a host the ecosystem does not
// list. A From URL is read to its host, so a stored row's From is passed as it is.
func RoleOfRegistryHost(ecosystem, host string) RegistryRole {
	h := strings.ToLower(HostOf(host))
	if h == "" {
		return RoleCompanion
	}
	if r, ok := registryRoles[ecosystem][h]; ok {
		return r
	}
	if hosts := ecosystemPublicHosts[ecosystem]; len(hosts) > 0 && h == hosts[0] {
		return RoleIndex
	}
	return RoleCompanion
}

// MirrorRowIndex picks, among one ecosystem's redirect rows (their From values, in stored order), the row whose
// To becomes that ecosystem's tool config: the best role wins, and among equal roles the last row, as it always
// did. -1 for no rows.
func MirrorRowIndex(ecosystem string, froms []string) int {
	best, win := RegistryRole(-1), -1
	for i, f := range froms {
		if r := RoleOfRegistryHost(ecosystem, f); r >= best {
			best, win = r, i
		}
	}
	return win
}

// artifactEcosystems is EmitArtifactConfig's deterministic emit order and closed set
// (mirrors api.validArtifactEcosystems).
var artifactEcosystems = []string{"npm", "pip", "cargo", "maven", "go", "nuget"}

// EmitArtifactConfig turns operator-configured artifact-registry redirects (ecosystem ->
// corporate base URL) into the per-tool config each toolchain reads to use the corporate
// mirror. proxyURL is the run's proxy, "" where there is none (the env-as-code export).
// Returns files (path -> content, relative to HOME) and env (Go's GOPROXY/GOSUMDB,
// which has no config file). Go's checksum database stays on, reached through the mirror's
// /sumdb/ path; goSumDBOff is the per-mirror opt-out for one that does not proxy it.
//
// Output is URL-ONLY, no secret: a registry token is injected proxy-side, never written to
// a committable/readable config file. Maven's settings.xml also carries the run's proxy
// (mavenSettings): with Maven 3.9's native transport, downloads did not use the JVM proxy
// properties MAVEN_OPTS sets. GOPRIVATE is deliberately NOT set (it would route modules to direct VCS and defeat the corp GOPROXY).
//
// Injection safety: base URLs come from site-config, which validateSiteConfig already
// rejects if they contain shell/XML metacharacters, so embedding base verbatim into
// TOML/XML/ini here is safe.
func EmitArtifactConfig(bases map[string]string, goSumDBOff bool, proxyURL string) (files map[string]string, env map[string]string) {
	files = map[string]string{}
	env = map[string]string{}
	for _, eco := range artifactEcosystems {
		base := strings.TrimSpace(bases[eco])
		if base == "" || RedirectURLRefusal(base) != "" {
			continue
		}
		switch eco {
		case "npm":
			files[".npmrc"] = "registry=" + base + "\n"
		case "pip":
			files[".config/pip/pip.conf"] = "[global]\nindex-url = " + base + "\n"
		case "cargo":
			files[".cargo/config.toml"] = "[source.crates-io]\nreplace-with = \"corp\"\n\n" +
				"[registries.corp]\nindex = \"sparse+" + strings.TrimRight(base, "/") + "/\"\n"
		case "maven":
			files[".m2/settings.xml"] = mavenSettings(base, proxyURL)
		case "go":
			env["GOPROXY"] = base
			env["GOSUMDB"] = "sum.golang.org " + strings.TrimRight(base, "/") + "/sumdb/sum.golang.org"
			if goSumDBOff {
				env["GOSUMDB"] = "off"
			}
		case "nuget":
			files[".nuget/NuGet/NuGet.Config"] = nugetConfig(base)
		}
	}
	if len(files) == 0 {
		files = nil
	}
	if len(env) == 0 {
		env = nil
	}
	return files, env
}

// MavenProxySettings is a ~/.m2/settings.xml that holds only the run's proxy at proxyURL,
// for Maven Central when no mirror is configured, or "" when proxyURL names no proxy.
func MavenProxySettings(proxyURL string) string {
	if _, _, ok := javatrust.ProxyHostPort(proxyURL); !ok {
		return ""
	}
	return mavenSettings("", proxyURL)
}

// mavenSettings is a self-contained ~/.m2/settings.xml: a mirror-of-* pointing at the corp
// base URL when base is set, and the run's proxy when proxyURL names one, with no
// credentials (a registry token is injected proxy-side). With Maven 3.9's native transport
// an https mirror needed an https entry, so there is one entry for http and one for https;
// host, port and nonProxyHosts are the ones javatrust.ProxyOptions gives the JVM. The ids
// are the full image's global settings' ones, so Maven merges this file over those by id.
func mavenSettings(base, proxyURL string) string {
	var b strings.Builder
	b.WriteString(`<settings xmlns="http://maven.apache.org/SETTINGS/1.0.0">` + "\n")
	if host, port, ok := javatrust.ProxyHostPort(proxyURL); ok {
		b.WriteString("  <proxies>\n")
		for _, protocol := range []string{"http", "https"} {
			fmt.Fprintf(&b, `    <proxy>
      <id>wardyn-%s</id>
      <active>true</active>
      <protocol>%s</protocol>
      <host>%s</host>
      <port>%s</port>
      <nonProxyHosts>%s</nonProxyHosts>
    </proxy>
`, protocol, protocol, host, port, javatrust.NonProxyHostsFor(host))
		}
		b.WriteString("  </proxies>\n")
	}
	if base != "" {
		b.WriteString(`  <mirrors>
    <mirror>
      <id>corp</id>
      <name>Corporate Artifact Mirror</name>
      <mirrorOf>*</mirrorOf>
      <url>` + base + `</url>
    </mirror>
  </mirrors>
`)
	}
	b.WriteString("</settings>\n")
	return b.String()
}

// nugetConfig is a ~/.nuget/NuGet/NuGet.Config that clears the default public source and
// adds the corp feed (no <packageSourceCredentials> — token injection is proxy-side).
func nugetConfig(base string) string {
	return `<?xml version="1.0" encoding="utf-8"?>
<configuration>
  <packageSources>
    <clear />
    <add key="corp" value="` + base + `" />
  </packageSources>
</configuration>
`
}
