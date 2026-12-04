// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package hostrules

import (
	"strings"
	"testing"
)

func TestRedirectURLRefusal(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		// accepted: every shape a redirect endpoint may have
		{"https://artifactory.corp/api/npm/npm-remote/", ""},
		{"http://mirror.corp:8080/simple", ""},
		{"registry.corp", ""},
		{"registry.corp:8443", ""},
		{"registry.corp/ghcr-remote", ""},
		{"10.40.2.11:8443", ""},
		{"HTTPS://Mirror.Corp/x", ""},
		// refused: userinfo, in each spelling
		{"https://SENTINEL-USER:SENTINEL-PASS@mirror.corp/npm", RedirectRefusalCredentials},
		{"https://SENTINEL-USER@mirror.corp/npm", RedirectRefusalCredentials},
		{"SENTINEL-USER:SENTINEL-PASS@mirror.corp/npm", RedirectRefusalCredentials},
		{"https:SENTINEL-USER@mirror.corp", RedirectRefusalCredentials},
		// refused: query and fragment, with and without a path
		{"https://mirror.corp/npm?token=SENTINEL", RedirectRefusalQuery},
		{"https://mirror.corp?token=SENTINEL", RedirectRefusalQuery},
		{"mirror.corp/npm?token=SENTINEL", RedirectRefusalQuery},
		{"https://mirror.corp/npm#SENTINEL", RedirectRefusalFragment},
		{"mirror.corp#SENTINEL", RedirectRefusalFragment},
		// refused: a scheme other than http and https
		{"ftp://mirror.corp/npm", RedirectRefusalScheme},
		{"file:///etc/passwd", RedirectRefusalScheme},
		// the scheme boundary is the first "://", as HostOf reads it
		{"http:/x://SENTINEL@mirror.corp/npm", RedirectRefusalScheme},
		{"https:/://SENTINEL@mirror.corp/npm", RedirectRefusalScheme},
		// accepted: path text, "@" after the authority, a "://" inside the path
		{"mirror.corp/x@evil.com", ""},
		{"http://a.b/x://u:p@c.d/", ""},
		{"https://mirror.corp/api/npm/SENTINELTOKEN/", ""},
	}
	for _, c := range cases {
		if got := RedirectURLRefusal(c.raw); got != c.want {
			t.Errorf("RedirectURLRefusal(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
}

func TestRedactRedirectURL(t *testing.T) {
	for _, raw := range []string{
		"https://SENTINEL-USER:SENTINEL-PASS@mirror.corp/npm?token=SENTINEL#SENTINEL-FRAG",
		"SENTINEL-USER:SENTINEL-PASS@mirror.corp/npm",
		"https://mirror.corp/npm?token=SENTINEL",
		"mirror.corp#SENTINEL-FRAG",
		"http:/x://SENTINEL@mirror.corp/npm?t=1",
		"SENTINEL@a.b/x://c.d/y",
	} {
		got := RedactRedirectURL(raw)
		if strings.Contains(got, "SENTINEL") {
			t.Errorf("RedactRedirectURL(%q) = %q, still carries a sentinel", raw, got)
		}
		if RedirectURLRefusal(got) == "" {
			t.Errorf("RedactRedirectURL(%q) = %q, which passes the rule and could be saved as a different URL", raw, got)
		}
	}
	for _, raw := range []string{"https://artifactory.corp/api/npm/", "registry.corp:8443", "registry.corp/ghcr-remote"} {
		if got := RedactRedirectURL(raw); got != raw {
			t.Errorf("RedactRedirectURL(%q) = %q, want it unchanged", raw, got)
		}
	}
}

// A stored base the rule refuses is not emitted, while a good ecosystem beside it is emitted unchanged.
func TestEmitArtifactConfig_SkipsRefusedBase(t *testing.T) {
	files, env := EmitArtifactConfig(map[string]string{
		"npm":   "https://SENTINEL-USER:SENTINEL-PASS@mirror.corp/npm",
		"pip":   "https://mirror.corp/pypi?token=SENTINEL",
		"go":    "https://mirror.corp/go#SENTINEL",
		"cargo": "https://mirror.corp/api/cargo/",
	}, false, "")
	if got, want := len(files), 1; got != want {
		t.Fatalf("files = %v, want only the cargo config", files)
	}
	if !strings.Contains(files[".cargo/config.toml"], `index = "sparse+https://mirror.corp/api/cargo/"`) {
		t.Errorf("cargo config changed: %q", files[".cargo/config.toml"])
	}
	if env != nil {
		t.Errorf("env = %v, want none: the go base was refused", env)
	}
	for path, c := range files {
		if strings.Contains(c, "SENTINEL") {
			t.Errorf("%s carries a sentinel: %q", path, c)
		}
	}
}
