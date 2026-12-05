// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package hostrules

import (
	"encoding/xml"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/javatrust"
)

type mvnSettings struct {
	Proxies []mvnProxy `xml:"proxies>proxy"`
	Mirrors []struct {
		ID       string `xml:"id"`
		MirrorOf string `xml:"mirrorOf"`
		URL      string `xml:"url"`
		Blocked  bool   `xml:"blocked"`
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

// stockSettings is shaped like a packaged global settings.xml: proxies only in comments, an empty <proxies> element
// and Maven's http blocker mirror.
const stockSettings = `<?xml version="1.0" encoding="UTF-8"?>
<!-- licence header -->
<settings xmlns="http://maven.apache.org/SETTINGS/1.0.0">
  <!-- proxies
   | a list of proxies
   |-->
  <proxies>
    <!-- proxy
    <proxy><id>optional</id></proxy>
    -->
  </proxies>
  <servers>
  </servers>
  <mirrors>
    <mirror>
      <id>maven-default-http-blocker</id>
      <mirrorOf>external:http:*</mirrorOf>
      <url>http://0.0.0.0/</url>
      <blocked>true</blocked>
    </mirror>
  </mirrors>
</settings>
`

// fullImageMavenStep is the full image's RUN step that adds the proxy default to Maven's global settings, as a bash
// script editing settings and writing its temp file in dir.
func fullImageMavenStep(t *testing.T, settings, dir string) string {
	t.Helper()
	b, err := os.ReadFile("../../deploy/images/full/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	// The step is the RUN after the one that makes ~/.m2.
	var step []string
	_, rest, _ := strings.Cut(string(b), "RUN install -d -o agent -g agent /home/agent/.m2\n")
	for _, line := range strings.Split(rest, "\n") {
		step = append(step, line)
		if !strings.HasSuffix(line, `\`) {
			break
		}
	}
	script := strings.Join(step, "\n")
	if !strings.Contains(script, "/usr/share/maven/conf/settings.xml") || strings.Contains(string(b), "> /home/agent/.m2/settings.xml") {
		t.Fatal("the full image must add its Maven proxy to /usr/share/maven/conf/settings.xml, not write ~/.m2/settings.xml")
	}
	script = strings.TrimPrefix(script, "RUN ")
	script = strings.ReplaceAll(script, "/usr/share/maven/conf/settings.xml", settings)
	return strings.ReplaceAll(script, "/tmp/wardyn-proxies.xml", filepath.Join(dir, "proxies.xml"))
}

// The full image adds its proxy default inside the packaged global settings' one <proxies> element, with the
// proxies and ids of the file dispatch generates for the default proxy, so a run's user-level default overrides it by
// id. Every packaged line stays, Maven's http blocker mirror among them, and a file not shaped as expected fails the
// build.
func TestMavenSettings_FullImageKeepsPackagedGlobalSettings(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not found")
	}
	dir := t.TempDir()
	settings := filepath.Join(dir, "settings.xml")
	run := func(content string) (string, error) {
		if err := os.WriteFile(settings, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("bash", "-c", fullImageMavenStep(t, settings, dir)).CombinedOutput()
		b, _ := os.ReadFile(settings)
		if err != nil {
			t.Logf("step output: %s", out)
		}
		return string(b), err
	}
	got, err := run(stockSettings)
	if err != nil {
		t.Fatalf("the step failed on a stock file: %v", err)
	}
	s := parseMvn(t, got)
	gen := parseMvn(t, MavenProxySettings("http://wardyn-proxy:3128"))
	if len(s.Proxies) != len(gen.Proxies) {
		t.Fatalf("baked proxies %+v, generated %+v", s.Proxies, gen.Proxies)
	}
	for i := range gen.Proxies {
		if s.Proxies[i] != gen.Proxies[i] {
			t.Errorf("baked proxy %+v, generated %+v", s.Proxies[i], gen.Proxies[i])
		}
	}
	if len(s.Mirrors) != 1 || s.Mirrors[0].ID != "maven-default-http-blocker" || !s.Mirrors[0].Blocked {
		t.Errorf("the http blocker mirror did not survive: %+v", s.Mirrors)
	}
	lines := strings.Split(got, "\n")
	at := slices.Index(lines, "  <proxies>")
	if at < 0 || len(lines) != len(strings.Split(stockSettings, "\n"))+10 ||
		strings.Join(slices.Delete(slices.Clone(lines), at+1, at+11), "\n") != stockSettings {
		t.Errorf("the packaged file was not kept line for line around the two entries:\n%s", got)
	}

	for name, bad := range map[string]string{
		"two <proxies> lines": strings.Replace(stockSettings, "  <servers>", "  <proxies>\n  </proxies>\n  <servers>", 1),
		"no <proxies> line":   strings.Replace(stockSettings, "  <proxies>\n", "", 1),
		"no blocker mirror":   strings.Replace(stockSettings, "maven-default-http-blocker", "other", 1),
	} {
		if got, err := run(bad); err == nil {
			t.Errorf("%s: the step succeeded and left:\n%s", name, got)
		}
	}
}
