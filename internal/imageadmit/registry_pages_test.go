// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package imageadmit

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

const bundleType = "application/vnd.dev.sigstore.bundle.v0.3+json"

// pageIndex is an index of n referrers of artifactType whose digests start at from.
func pageIndex(from, n int, artifactType string) []byte {
	var ms []Descriptor
	for i := from; i < from+n; i++ {
		ms = append(ms, Descriptor{MediaType: ociManifestType, Digest: sum([]byte{byte(i), 7}), Size: 10, ArtifactType: artifactType})
	}
	b, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": ociIndexType, "manifests": ms})
	return b
}

func TestReferrersFollowsSameOriginLinkPages(t *testing.T) {
	subject := sum(imageBody)
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Query().Get("page") {
		case "":
			w.Header().Add("Link", `</v2/team/app/referrers/`+subject+`?page=2>; rel="next"`)
			serveManifest(w, pageIndex(0, 2, bundleType), ociIndexType, "")
		case "2":
			// An absolute link to the same origin, in a header with another link before it.
			w.Header().Add("Link", `<https://`+r.Host+`/v2/team/app/referrers/`+subject+`?page=3>; rel="prev", <https://`+r.Host+`/v2/team/app/referrers/`+subject+`?page=3>; rel="next"`)
			serveManifest(w, pageIndex(2, 2, bundleType), ociIndexType, "")
		case "3":
			serveManifest(w, pageIndex(4, 1, bundleType), ociIndexType, "") // the signature that sat on the last page
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := newTestClient(t, nil, testGuard(), nil, srv)
	got, err := c.Referrers(context.Background(), mustRef(t, host(srv)+"/team/app"), subject, bundleType)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 || hits.Load() != 3 {
		t.Fatalf("got %d referrers in %d requests, want 5 in 3", len(got), hits.Load())
	}
	if got[4].Digest != sum([]byte{4, 7}) {
		t.Errorf("the last referrer is %s, want the one on the third page", got[4].Digest)
	}
}

func TestReferrersRefusesCrossOriginLink(t *testing.T) {
	subject := sum(imageBody)
	var otherHits atomic.Int32
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHits.Add(1)
		serveManifest(w, pageIndex(10, 3, bundleType), ociIndexType, "")
	}))
	defer other.Close()
	for _, tc := range []struct {
		name string
		link func(reg *httptest.Server) string
	}{
		{"other port, same host", func(*httptest.Server) string {
			return "https://" + host(other) + "/v2/team/app/referrers/" + subject + "?page=2"
		}},
		{"other host name", func(*httptest.Server) string {
			return "https://127.0.0.1:" + port(other) + "/v2/team/app/referrers/" + subject
		}},
		{"other scheme", func(reg *httptest.Server) string { return "http://" + host(reg) + "/v2/team/app/referrers/" + subject }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			otherHits.Store(0)
			var reg *httptest.Server
			reg = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Add("Link", "<"+tc.link(reg)+`>; rel="next"`)
				serveManifest(w, pageIndex(0, 2, bundleType), ociIndexType, "")
			}))
			defer reg.Close()
			c := newTestClient(t, nil, testGuard(), nil, reg, other)
			got, err := c.Referrers(context.Background(), mustRef(t, host(reg)+"/team/app"), subject, bundleType)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 2 || otherHits.Load() != 0 {
				t.Fatalf("got %d referrers and %d requests to the other origin, want the first page only and none", len(got), otherHits.Load())
			}
		})
	}
}

func TestReferrersPageLimits(t *testing.T) {
	subject := sum(imageBody)
	t.Run("endless pages stop at the page limit", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Add("Link", `</v2/team/app/referrers/`+subject+`?n=1>; rel="next"`)
			serveManifest(w, pageIndex(0, 1, "other"), ociIndexType, "") // none of the wanted type
		}))
		defer srv.Close()
		c := newTestClient(t, nil, testGuard(), nil, srv)
		got, err := c.Referrers(context.Background(), mustRef(t, host(srv)+"/team/app"), subject, bundleType)
		if err != nil || len(got) != 0 || int(hits.Load()) != MaxReferrerPages {
			t.Fatalf("got %d referrers, %v after %d requests; want none, nil and %d requests", len(got), err, hits.Load(), MaxReferrerPages)
		}
	})
	t.Run("full pages stop at the descriptor limit", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Add("Link", `</v2/team/app/referrers/`+subject+`?n=1>; rel="next"`)
			serveManifest(w, pageIndex(0, 40, bundleType), ociIndexType, "")
		}))
		defer srv.Close()
		c := newTestClient(t, nil, testGuard(), nil, srv)
		got, err := c.Referrers(context.Background(), mustRef(t, host(srv)+"/team/app"), subject, bundleType)
		if err != nil || len(got) != MaxReferrers || hits.Load() != 2 {
			t.Fatalf("got %d referrers, %v after %d requests; want %d, nil and 2", len(got), err, hits.Load(), MaxReferrers)
		}
	})
	t.Run("a page over the byte bound is refused", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("n") == "" {
				w.Header().Add("Link", `</v2/team/app/referrers/`+subject+`?n=1>; rel="next"`)
				serveManifest(w, pageIndex(0, 1, bundleType), ociIndexType, "")
				return
			}
			serveManifest(w, []byte(`{"schemaVersion":2,"pad":"`+strings.Repeat("x", MaxManifestBytes)+`"}`), ociIndexType, "")
		}))
		defer srv.Close()
		c := newTestClient(t, nil, testGuard(), nil, srv)
		if _, err := c.Referrers(context.Background(), mustRef(t, host(srv)+"/team/app"), subject, bundleType); err == nil {
			t.Fatal("an over-bound page was accepted")
		}
	})
	t.Run("a missing later page ends the listing", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("n") != "" {
				http.NotFound(w, r)
				return
			}
			w.Header().Add("Link", `</v2/team/app/referrers/`+subject+`?n=1>; rel="next"`)
			serveManifest(w, pageIndex(0, 2, bundleType), ociIndexType, "")
		}))
		defer srv.Close()
		c := newTestClient(t, nil, testGuard(), nil, srv)
		got, err := c.Referrers(context.Background(), mustRef(t, host(srv)+"/team/app"), subject, bundleType)
		if err != nil || len(got) != 2 {
			t.Fatalf("got %d, %v; want the first page's 2 and nil", len(got), err)
		}
	})
}

func TestNextPageParsesLinkHeaders(t *testing.T) {
	base, _ := url.Parse("https://reg.example:443/v2/a/b/referrers/sha256:x?artifactType=y")
	for _, tc := range []struct{ name, link, want string }{
		{"none", "", ""},
		{"relative", `</v2/a/b/referrers/sha256:x?last=1>; rel="next"`, "https://reg.example:443/v2/a/b/referrers/sha256:x?last=1"},
		{"unquoted rel", `<?last=2>; rel=next`, "https://reg.example:443/v2/a/b/referrers/sha256:x?last=2"},
		{"other relation", `</v2/a/b?last=1>; rel="prev"`, ""},
		{"next among several", `</p>; rel="prev", </n?z=1>; rel="next"; type="x"`, "https://reg.example:443/n?z=1"},
		{"default port matches", `<https://reg.example/n>; rel="next"`, "https://reg.example/n"},
		{"other host", `<https://evil.example/n>; rel="next"`, ""},
		{"other port", `<https://reg.example:8443/n>; rel="next"`, ""},
		{"downgrade", `<http://reg.example/n>; rel="next"`, ""},
		{"scheme-relative other host", `<//evil.example/n>; rel="next"`, ""},
		{"not a url", "<%zz>; rel=\"next\"", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			if tc.link != "" {
				h.Add("Link", tc.link)
			}
			got := ""
			if n := nextPage(base, h); n != nil {
				got = n.String()
			}
			if got != tc.want {
				t.Errorf("nextPage = %q, want %q", got, tc.want)
			}
		})
	}
}
