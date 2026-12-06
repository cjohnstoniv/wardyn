// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package imageadmit

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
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
			if !errors.Is(err, ErrIncomplete) {
				t.Fatalf("err = %v, want ErrIncomplete: the listing did not end", err)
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
		if !errors.Is(err, ErrIncomplete) || len(got) != 0 || int(hits.Load()) != MaxReferrerPages {
			t.Fatalf("got %d referrers, %v after %d requests; want none, ErrIncomplete and %d requests", len(got), err, hits.Load(), MaxReferrerPages)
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
		if !errors.Is(err, ErrIncomplete) || len(got) != MaxReferrers || hits.Load() != 2 {
			t.Fatalf("got %d referrers, %v after %d requests; want %d, ErrIncomplete and 2", len(got), err, hits.Load(), MaxReferrers)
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
		got, err := c.Referrers(context.Background(), mustRef(t, host(srv)+"/team/app"), subject, bundleType)
		if !errors.Is(err, ErrIncomplete) || len(got) != 1 {
			t.Fatalf("got %d referrers, %v; want the first page's 1 and ErrIncomplete for the over-bound page", len(got), err)
		}
	})
	t.Run("a missing later page ends the listing, incomplete", func(t *testing.T) {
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
		if !errors.Is(err, ErrIncomplete) || len(got) != 2 {
			t.Fatalf("got %d, %v; want the first page's 2 and ErrIncomplete", len(got), err)
		}
	})
}

func TestNextPageParsesLinkHeaders(t *testing.T) {
	base, _ := url.Parse("https://reg.example:443/v2/a/b/referrers/sha256:x?artifactType=y")
	for _, tc := range []struct {
		name, link, want string
		named            bool
	}{
		{"none", "", "", false},
		{"relative", `</v2/a/b/referrers/sha256:x?last=1>; rel="next"`, "https://reg.example:443/v2/a/b/referrers/sha256:x?last=1", true},
		{"unquoted rel", `<?last=2>; rel=next`, "https://reg.example:443/v2/a/b/referrers/sha256:x?last=2", true},
		{"other relation", `</v2/a/b?last=1>; rel="prev"`, "", false},
		{"next among several", `</p>; rel="prev", </n?z=1>; rel="next"; type="x"`, "https://reg.example:443/n?z=1", true},
		{"rel list", `</n?z=2>; rel="last next"`, "https://reg.example:443/n?z=2", true},
		{"quoted comma before rel", `</n?z=3>; title="a, b"; rel="next"`, "https://reg.example:443/n?z=3", true},
		{"quoted comma and semicolon before the next link", `</skip>; title="x, </y>; rel=next"; rel="prev", </n?z=4>; rel="next"`, "https://reg.example:443/n?z=4", true},
		{"rel inside a quoted title is not a rel", `</skip>; title="see; rel=\"next\""; rel="prev"`, "", false},
		{"escaped quote", `</n?z=5>; title="a\"b, c"; rel="next"`, "https://reg.example:443/n?z=5", true},
		{"unterminated quote is unreadable, not absent", `</n?z=6>; title="a, rel="next"`, "", true},
		{"a recognized next with a broken parameter", `</n?z=7>; rel="next"; title="oops`, "", true},
		{"junk after a link", `</n?z=8>; rel="next" junk`, "", true},
		{"not a link at all", `garbage`, "", true},
		{"a doubled equals is not a value", `</n?z=10>; rel==next`, "", true},
		{"no value after the equals", `</n?z=11>; rel=; title="x"`, "", true},
		{"no value after the equals at the end", `</n?z=12>; rel=`, "", true},
		{"an empty parameter name", `</n?z=13>; =next`, "", true},
		{"a space in an unquoted value", `</n?z=14>; title=a b; rel="next"`, "", true},
		{"a second equals in a value", `</n?z=15>; rel=next=x`, "", true},
		{"a valueless extension is fine", `</n?z=16>; ext; rel="next"`, "https://reg.example:443/n?z=16", true},
		{"a token value is fine", `</n?z=17>; title*=UTF-8''%e2%82%ac; rel=next`, "https://reg.example:443/n?z=17", true},
		{"an empty quoted value is fine", `</n?z=18>; title=""; rel="next"`, "https://reg.example:443/n?z=18", true},
		{"spaces around the equals are fine", `</n?z=19>; rel = "next"`, "https://reg.example:443/n?z=19", true},
		{"a bare rel names no relation", `</n?z=20>; rel`, "", true},
		{"a bare rel before another parameter", `</n?z=21>; rel; title="x"`, "", true},
		{"an empty quoted rel names no relation", `</n?z=22>; rel=""`, "", true},
		{"a blank quoted rel names no relation", `</n?z=23>; rel=" "`, "", true},
		{"a bare rel ahead of a readable rel", `</n?z=24>; rel; rel="next"`, "", true},
		{"a link with no rel at all is unreadable", `</n?z=25>; title="x"`, "", true},
		{"a link with no parameters is unreadable", `</n?z=26>`, "", true},
		{"an earlier link without a rel hides a later next", `</n?z=27>; title="x", </n?z=28>; rel="next"`, "", true},
		{"unclosed target", `</n?z=9; rel="next"`, "", true},
		{"default port matches", `<https://reg.example/n>; rel="next"`, "https://reg.example/n", true},
		{"other host", `<https://evil.example/n>; rel="next"`, "", true},
		{"other port", `<https://reg.example:8443/n>; rel="next"`, "", true},
		{"downgrade", `<http://reg.example/n>; rel="next"`, "", true},
		{"scheme-relative other host", `<//evil.example/n>; rel="next"`, "", true},
		{"not a url", "<%zz>; rel=\"next\"", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			if tc.link != "" {
				h.Add("Link", tc.link)
			}
			got := ""
			n, named := nextPage(base, base, h)
			if n != nil {
				got = n.String()
			}
			if got != tc.want || named != tc.named {
				t.Errorf("nextPage = %q, %v; want %q, %v", got, named, tc.want, tc.named)
			}
		})
	}
}

// A relative Link is resolved against the URL that answered, after a redirect, and followed only while that
// answer stays on the registry's origin.
func TestReferrersLinkResolvesAgainstTheRedirectedURL(t *testing.T) {
	subject := sum(imageBody)
	t.Run("a same-origin canonical-path redirect, then a relative link, continues", func(t *testing.T) {
		var paths []string
		var mu sync.Mutex
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			paths = append(paths, r.URL.Path)
			mu.Unlock()
			switch r.URL.Path {
			case "/v2/team/app/referrers/" + subject:
				http.Redirect(w, r, "/v2/canon/team/app/referrers/"+subject, http.StatusTemporaryRedirect)
			case "/v2/canon/team/app/referrers/" + subject:
				w.Header().Add("Link", `<more?page=2>; rel="next"`) // relative to the canonical path
				serveManifest(w, pageIndex(0, 2, bundleType), ociIndexType, "")
			case "/v2/canon/team/app/referrers/more":
				serveManifest(w, pageIndex(2, 1, bundleType), ociIndexType, "")
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		c := newTestClient(t, nil, testGuard(), nil, srv)
		got, err := c.Referrers(context.Background(), mustRef(t, host(srv)+"/team/app"), subject, bundleType)
		if err != nil || len(got) != 3 {
			mu.Lock()
			defer mu.Unlock()
			t.Fatalf("got %d referrers, %v after requests %v; want 3 and nil", len(got), err, paths)
		}
	})
	t.Run("a final response on another origin stops, and the link is not requested", func(t *testing.T) {
		var otherPaths []string
		var mu sync.Mutex
		other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			otherPaths = append(otherPaths, r.URL.Path)
			mu.Unlock()
			if r.URL.Path == "/page1" {
				w.Header().Add("Link", `</more>; rel="next"`)
				serveManifest(w, pageIndex(0, 2, bundleType), ociIndexType, "")
				return
			}
			serveManifest(w, pageIndex(2, 1, bundleType), ociIndexType, "")
		}))
		defer other.Close()
		reg := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://127.0.0.1:"+port(other)+"/page1", http.StatusTemporaryRedirect)
		}))
		defer reg.Close()
		c := newTestClient(t, nil, testGuard(), nil, reg, other)
		got, err := c.Referrers(context.Background(), mustRef(t, host(reg)+"/team/app"), subject, bundleType)
		mu.Lock()
		defer mu.Unlock()
		if !errors.Is(err, ErrIncomplete) || len(got) != 2 || len(otherPaths) != 1 {
			t.Fatalf("got %d referrers, %v, other origin saw %v; want 2, ErrIncomplete and only /page1", len(got), err, otherPaths)
		}
	})
}

// A later page that does not parse keeps the descriptors of the pages before it.
func TestReferrersMalformedLaterPageKeepsEarlierDescriptors(t *testing.T) {
	subject := sum(imageBody)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("n") == "" {
			w.Header().Add("Link", `</v2/team/app/referrers/`+subject+`?n=1>; rel="next"`)
			serveManifest(w, pageIndex(0, 2, bundleType), ociIndexType, "")
			return
		}
		serveManifest(w, []byte(`not json`), ociIndexType, "")
	}))
	defer srv.Close()
	c := newTestClient(t, nil, testGuard(), nil, srv)
	got, err := c.Referrers(context.Background(), mustRef(t, host(srv)+"/team/app"), subject, bundleType)
	if !errors.Is(err, ErrIncomplete) || !errors.Is(err, ErrMalformed) || len(got) != 2 {
		t.Fatalf("got %d, %v; want the first page's 2 with ErrIncomplete and ErrMalformed", len(got), err)
	}
}

// A Link header that cannot be read may hide a next page: the listing is incomplete, with what was read kept.
func TestReferrersUnreadableLinkIsIncomplete(t *testing.T) {
	subject := sum(imageBody)
	for name, rel := range map[string]string{
		"an unterminated quote":     `rel="next"; title="oops`,
		"a doubled equals":          `rel==next`,
		"no value after the equals": `rel=`,
		"an empty parameter name":   `=next; rel="next"`,
		"a bare rel":                `rel`,
		"an empty quoted rel":       `rel=""`,
		"no rel at all":             `title="x"`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Add("Link", `</v2/team/app/referrers/`+subject+`?n=1>; `+rel)
				serveManifest(w, pageIndex(0, 2, bundleType), ociIndexType, "")
			}))
			defer srv.Close()
			c := newTestClient(t, nil, testGuard(), nil, srv)
			got, err := c.Referrers(context.Background(), mustRef(t, host(srv)+"/team/app"), subject, bundleType)
			if !errors.Is(err, ErrIncomplete) || len(got) != 2 {
				t.Fatalf("got %d, %v; want the page's 2 and ErrIncomplete", len(got), err)
			}
		})
	}
}
