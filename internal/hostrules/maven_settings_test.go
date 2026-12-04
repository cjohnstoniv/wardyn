// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package hostrules

import (
	"encoding/xml"
	"os"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/javatrust"
)

type mvnSettings struct {
	Proxies []mvnProxy `xml:"proxies>proxy"`
	Mirrors []struct {
		MirrorOf string `xml:"mirrorOf"`
		URL      string `xml:"url"`
	} `xml:"mirrors>mirror"`
	Servers *struct{} `xml:"servers"`
}

type mvnProxy struct {
	ID            string `xml:"id"`
	Active        bool   `xml:"active"`
	Protocol      string `xml:"protocol"`
	Host          string `xml:"host"`
	Port          string `xml:"port"`
	Username      string `xml:"username"`
	Password      string `xml:"password"`
	NonProxyHosts string `xml:"nonProxyHosts"`
}

func parseMvn(t *testing.T, doc string) mvnSettings {
	t.Helper()
	var s mvnSettings
	if err := xml.Unmarshal([]byte(doc), &s); err != nil {
		t.Fatalf("settings.xml does not parse: %v\n%s", err, doc)
	}
	return s
}

// proxyFor is the proxy Maven uses for a repository URL: the first active one whose protocol is the URL's scheme.
func proxyFor(s mvnSettings, repoURL string) (mvnProxy, bool) {
	scheme, _, _ := strings.Cut(repoURL, "://")
	for _, p := range s.Proxies {
		if p.Active && strings.EqualFold(p.Protocol, scheme) {
			return p, true
		}
	}
	return mvnProxy{}, false
}

// jvmProps is the -Dkey=value pairs of a ProxyOptions string.
func jvmProps(opts string) map[string]string {
	out := map[string]string{}
	for _, f := range strings.Fields(opts) {
		k, v, _ := strings.Cut(strings.TrimPrefix(f, "-D"), "=")
		out[k] = v
	}
	return out
}

// The generated settings.xml names the run's proxy for http and https, with the host, port and nonProxyHosts
// the JVM gets from javatrust.ProxyOptions, beside a mirror whose URL carries a port.
func TestMavenSettings_ProxiesMatchProxyOptions(t *testing.T) {
	const mirror = "https://nexus.corp.example:8443/repository/maven-public/"
	for _, proxyURL := range []string{"http://wardyn-proxy:3128", "http://proxy.corp.example:8080/", "http://10.0.0.5", "http://[fd00::1]:3128"} {
		files, _ := EmitArtifactConfig(map[string]string{"maven": mirror}, false, proxyURL)
		s := parseMvn(t, files[".m2/settings.xml"])
		if len(s.Mirrors) != 1 || s.Mirrors[0].URL != mirror || s.Mirrors[0].MirrorOf != "*" {
			t.Errorf("%s: mirrors = %+v, want one mirror of * at %s", proxyURL, s.Mirrors, mirror)
		}
		props := jvmProps(javatrust.ProxyOptions(proxyURL))
		if len(s.Proxies) != 2 || s.Proxies[0].Protocol != "http" || s.Proxies[1].Protocol != "https" {
			t.Fatalf("%s: proxies = %+v, want one for http and one for https", proxyURL, s.Proxies)
		}
		for _, p := range s.Proxies {
			if !p.Active || p.Host != props[p.Protocol+".proxyHost"] || p.Port != props[p.Protocol+".proxyPort"] ||
				p.NonProxyHosts != props["http.nonProxyHosts"] || p.NonProxyHosts == "" {
				t.Errorf("%s: proxy %+v differs from ProxyOptions %v", proxyURL, p, props)
			}
		}
	}
}

// The owner's case: an https mirror behind a settings.xml whose only proxy is for http (the full image's
// file before this fix) gets no proxy from Maven, so the download fails name resolution. The generated
// file serves an https mirror and an http one.
func TestMavenSettings_HTTPSMirrorNeedsAnHTTPSProxy(t *testing.T) {
	httpOnly := parseMvn(t, `<settings xmlns="http://maven.apache.org/SETTINGS/1.0.0"><proxies><proxy>
<id>wardyn</id><active>true</active><protocol>http</protocol><host>wardyn-proxy</host><port>3128</port>
<nonProxyHosts>localhost|127.0.0.1|::1</nonProxyHosts></proxy></proxies></settings>`)
	if _, ok := proxyFor(httpOnly, "https://maven.corp.example/repo"); ok {
		t.Fatal("the http-only fixture must give an https mirror no proxy, as Maven did")
	}
	for _, mirror := range []string{"https://maven.corp.example/repo", "http://maven.corp.example/repo"} {
		files, _ := EmitArtifactConfig(map[string]string{"maven": mirror}, false, "http://wardyn-proxy:3128")
		if p, ok := proxyFor(parseMvn(t, files[".m2/settings.xml"]), mirror); !ok || p.Host != "wardyn-proxy" {
			t.Errorf("mirror %s gets proxy %+v, %v; want wardyn-proxy", mirror, p, ok)
		}
	}
}

// No proxy, or a proxy URL ProxyOptions refuses, gives no <proxies>, and no settings file of its own. A proxy URL
// with a login is refused, so the generated file never holds credential material.
func TestMavenSettings_NoProxyNoCredentials(t *testing.T) {
	for _, proxyURL := range []string{"", "not a proxy", "http://user:s3cr3t@proxy.corp.example:3128"} {
		files, _ := EmitArtifactConfig(map[string]string{"maven": "https://maven.corp.example/repo"}, false, proxyURL)
		doc := files[".m2/settings.xml"]
		if s := parseMvn(t, doc); len(s.Proxies) != 0 || len(s.Mirrors) != 1 || strings.Contains(doc, "<proxies>") {
			t.Errorf("%q: want the mirror alone, got:\n%s", proxyURL, doc)
		}
		if got := MavenProxySettings(proxyURL); got != "" {
			t.Errorf("%q: MavenProxySettings = %q, want none", proxyURL, got)
		}
	}
	for _, doc := range []string{
		MavenProxySettings("http://wardyn-proxy:3128"),
		EmitArtifactConfigMaven(t, "http://user:s3cr3t@proxy.corp.example:3128"),
		EmitArtifactConfigMaven(t, "http://wardyn-proxy:3128"),
	} {
		s := parseMvn(t, doc)
		for _, p := range s.Proxies {
			if p.Username != "" || p.Password != "" {
				t.Errorf("proxy %+v holds a login", p)
			}
		}
		if s.Servers != nil || strings.Contains(doc, "s3cr3t") || strings.Contains(doc, "<password>") || strings.Contains(doc, "<username>") {
			t.Errorf("settings.xml holds credential material:\n%s", doc)
		}
	}
}

func EmitArtifactConfigMaven(t *testing.T, proxyURL string) string {
	t.Helper()
	files, _ := EmitArtifactConfig(map[string]string{"maven": "https://maven.corp.example/repo"}, false, proxyURL)
	return files[".m2/settings.xml"]
}

// MavenProxySettings is the proxies alone, for Maven Central with no mirror configured.
func TestMavenProxySettings_ProxiesOnly(t *testing.T) {
	s := parseMvn(t, MavenProxySettings("http://wardyn-proxy:3128"))
	if len(s.Mirrors) != 0 || len(s.Proxies) != 2 {
		t.Fatalf("want two proxies and no mirror, got %+v", s)
	}
	if p, ok := proxyFor(s, "https://repo.maven.apache.org/maven2"); !ok || p.Host != "wardyn-proxy" || p.Port != "3128" {
		t.Errorf("Maven Central gets proxy %+v, %v; want wardyn-proxy:3128", p, ok)
	}
}

// The full image's baked ~/.m2/settings.xml has the same proxies as the file dispatch generates for the default proxy.
func TestMavenSettings_FullImageBakesTheSameProxies(t *testing.T) {
	b, err := os.ReadFile("../../deploy/images/full/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	// The file is printf'd one quoted line at a time: '<settings ...>' \ through '</settings>' > ~/.m2/settings.xml.
	var doc strings.Builder
	for _, line := range strings.Split(string(b), "\n") {
		l := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(line), `\`))
		if doc.Len() == 0 && !strings.HasPrefix(l, `'<settings`) {
			continue
		}
		if strings.HasPrefix(l, `'</settings>'`) {
			doc.WriteString("</settings>")
			break
		}
		doc.WriteString(strings.Trim(l, "'") + "\n")
	}
	baked := parseMvn(t, doc.String())
	gen := parseMvn(t, MavenProxySettings("http://wardyn-proxy:3128"))
	if len(baked.Proxies) != len(gen.Proxies) {
		t.Fatalf("baked proxies %+v, generated %+v", baked.Proxies, gen.Proxies)
	}
	for i := range gen.Proxies {
		if baked.Proxies[i] != gen.Proxies[i] {
			t.Errorf("baked proxy %+v, generated %+v", baked.Proxies[i], gen.Proxies[i])
		}
	}
}

// Only a proxies-only file carries the wardyn-default mark, so a run's default may replace it but never a mirror's
// file. The full image's baked file and agent-run-lib.sh's check use the same mark.
func TestMavenSettings_DefaultMark(t *testing.T) {
	if !strings.Contains(MavenProxySettings("http://wardyn-proxy:3128"), javatrust.MavenDefaultMark) {
		t.Error("the proxies-only file lacks the wardyn-default mark")
	}
	if doc := EmitArtifactConfigMaven(t, "http://wardyn-proxy:3128"); strings.Contains(doc, javatrust.MavenDefaultMark) {
		t.Errorf("a mirror's file carries the wardyn-default mark:\n%s", doc)
	}
	for _, rel := range []string{"../../deploy/images/full/Dockerfile", "../../deploy/images/common/agent-run-lib.sh"} {
		if b, err := os.ReadFile(rel); err != nil || !strings.Contains(string(b), javatrust.MavenDefaultMark) {
			t.Errorf("%s does not use the wardyn-default mark %q (%v)", rel, javatrust.MavenDefaultMark, err)
		}
	}
}
