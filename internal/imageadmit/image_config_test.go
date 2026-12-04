// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package imageadmit

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
)

// TestImageConfigs reads an image manifest's config digest and an index's image entries (an attestation entry left
// out) from a fake registry, and asks it for manifests only: any other path is a failure.
func TestImageConfigs(t *testing.T) {
	cfg := "sha256:" + strings.Repeat("a", 64)
	img := imageBody
	amd, arm := sum([]byte("amd64")), sum([]byte("arm64"))
	idx, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": ociIndexType, "manifests": []Descriptor{
		{MediaType: ociManifestType, Digest: amd, Size: 5, Platform: &Platform{OS: "linux", Architecture: "amd64"}},
		{MediaType: ociManifestType, Digest: arm, Size: 5, Platform: &Platform{OS: "linux", Architecture: "arm64", Variant: "v8"}},
		{MediaType: ociManifestType, Digest: sum([]byte("att")), Size: 5, Platform: &Platform{OS: "unknown", Architecture: "unknown"}, Annotations: map[string]string{"vnd.docker.reference.type": "attestation-manifest"}},
	}})
	var paths []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/v2/team/app/manifests/" + sum(img):
			serveManifest(w, img, ociManifestType, "")
		case "/v2/team/app/manifests/" + sum(idx):
			serveManifest(w, idx, ociIndexType, "")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := newTestClient(t, nil, testGuard(), nil, srv)
	ctx := context.Background()

	shape, err := c.ImageConfigs(ctx, mustRef(t, host(srv)+"/team/app@"+sum(img)))
	if err != nil || shape.Digest != sum(img) || shape.Config != cfg || shape.Entries != nil {
		t.Fatalf("image manifest: %+v err %v, want digest %s config %s no entries", shape, err, sum(img), cfg)
	}
	shape, err = c.ImageConfigs(ctx, mustRef(t, host(srv)+"/team/app@"+sum(idx)))
	want := []IndexEntry{
		{Digest: amd, OS: "linux", Arch: "amd64", Image: true},
		{Digest: arm, OS: "linux", Arch: "arm64", Variant: "v8", Image: true},
		{Digest: sum([]byte("att")), OS: "unknown", Arch: "unknown", Image: true, Attestation: true},
	}
	if err != nil || shape.Digest != sum(idx) || shape.Config != "" || !slices.Equal(shape.Entries, want) {
		t.Fatalf("index: %+v err %v, want digest %s no config, every entry %+v", shape, err, sum(idx), want)
	}
	for _, p := range paths {
		if !strings.Contains(p, "/manifests/") {
			t.Errorf("read %s: only manifests are read", p)
		}
	}
	if _, err := c.ImageConfigs(ctx, mustRef(t, host(srv)+"/team/app@"+sum([]byte("missing")))); err == nil {
		t.Error("a manifest the registry does not have read without error")
	}
}

// TestImageConfigsWithRegistryCredentials: a registry that answers a manifest only to its credential, with a challenge, is
// read through an auth file; the same read with no credential is refused. The credential goes only to the registry named
// in the file, and the token asked for is pull on this repository alone.
func TestImageConfigsWithRegistryCredentials(t *testing.T) {
	var scopes []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "robot" || pass != "s3cret" {
			w.Header().Set("Www-Authenticate", `Basic realm="registry"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		scopes = append(scopes, r.URL.Path)
		serveManifest(w, imageBody, ociManifestType, "")
	}))
	defer srv.Close()
	ref := mustRef(t, host(srv)+"/team/app@"+sum(imageBody))
	dir := t.TempDir()
	file := dir + "/config.json"
	cred := base64.StdEncoding.EncodeToString([]byte("robot:s3cret"))
	if err := os.WriteFile(file, []byte(`{"auths":{"`+host(srv)+`":{"auth":"`+cred+`"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if shape, err := newTestClient(t, NewAuthFile(file), testGuard(), nil, srv).ImageConfigs(context.Background(), ref); err != nil || shape.Config == "" {
		t.Fatalf("with the credential: config %q, error %v", shape.Config, err)
	}
	if len(scopes) != 1 || scopes[0] != "/v2/team/app/manifests/"+sum(imageBody) {
		t.Errorf("the credentialed reads were %v, want one manifest read", scopes)
	}
	if _, err := newTestClient(t, NewAuthFile(""), testGuard(), nil, srv).ImageConfigs(context.Background(), ref); err == nil {
		t.Error("a registry that needs a login was read with none")
	} else if strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), cred) {
		t.Errorf("the error carries the credential: %v", err)
	}
	if _, err := newTestClient(t, NewAuthFile(file), testGuard(), nil, srv).ImageConfigs(context.Background(), mustRef(t, "other.example:"+port(srv)+"/team/app@"+sum(imageBody))); err == nil {
		t.Error("the credential was used for a registry the file does not name")
	}
}

// TestConfigShape: a manifest or index is read as exactly one of the two by its media type and the fields it allows. An
// index that names a config is not an image, an image that lists entries is not an index, a type this check does not
// read is refused, and a body that disagrees with the registry's answer is refused. An entry is an attestation only
// by the reference type together with unknown/unknown; every other entry, annotated or not, is kept as one to check.
func TestConfigShape(t *testing.T) {
	cfg := "sha256:" + strings.Repeat("a", 64)
	d1, d2 := sum([]byte("one")), sum([]byte("two"))
	read := func(contentType string, body map[string]any) (ImageShape, error) {
		raw, _ := json.Marshal(body)
		m, err := ParseManifest(raw, contentType, "")
		if err != nil {
			t.Fatal(err)
		}
		return ConfigShape(m)
	}
	entry := func(digest, mt string, plat *Platform, ann map[string]string) map[string]any {
		e := map[string]any{"mediaType": mt, "digest": digest, "size": 5}
		if plat != nil {
			e["platform"] = plat
		}
		if ann != nil {
			e["annotations"] = ann
		}
		return e
	}
	att := map[string]string{attestationReferenceType: attestationManifest}
	for _, tc := range []struct {
		name, contentType string
		body              map[string]any
		wantErr           bool
		config            string
		entries           []IndexEntry
	}{
		{"an image manifest", ociManifestType, map[string]any{"mediaType": ociManifestType, "config": map[string]any{"digest": cfg}}, false, cfg, nil},
		{"a Docker image manifest named by the registry alone", dockerManifest, map[string]any{"config": map[string]any{"digest": cfg}}, false, cfg, nil},
		{"an index that carries a config", ociIndexType, map[string]any{"mediaType": ociIndexType, "config": map[string]any{"digest": cfg}, "manifests": []any{entry(d1, ociManifestType, &Platform{OS: "linux", Architecture: "amd64"}, nil)}}, true, "", nil},
		{"an image manifest that lists entries", ociManifestType, map[string]any{"mediaType": ociManifestType, "config": map[string]any{"digest": cfg}, "manifests": []any{entry(d1, ociManifestType, nil, nil)}}, true, "", nil},
		{"an image manifest with no config", ociManifestType, map[string]any{"mediaType": ociManifestType}, true, "", nil},
		{"an image manifest whose config is not a sha256 digest", ociManifestType, map[string]any{"mediaType": ociManifestType, "config": map[string]any{"digest": "sha512:ab"}}, true, "", nil},
		{"a type that is neither", "application/json", map[string]any{"config": map[string]any{"digest": cfg}}, true, "", nil},
		{"a body that says index where the registry said image", ociManifestType, map[string]any{"mediaType": ociIndexType, "manifests": []any{}}, true, "", nil},
		{"an index entry that is not a sha256 digest", ociIndexType, map[string]any{"mediaType": ociIndexType, "manifests": []any{entry("latest", ociManifestType, nil, nil)}}, true, "", nil},
		{"an index keeps every entry and marks only the attestation", ociIndexType, map[string]any{"mediaType": ociIndexType, "manifests": []any{
			entry(d1, ociManifestType, &Platform{OS: "linux", Architecture: "amd64"}, map[string]string{"org.example": "x", attestationReferenceType: "other"}),
			entry(d2, ociManifestType, &Platform{OS: "linux", Architecture: "amd64"}, att),
			entry(d1, ociIndexType, nil, nil),
			entry(sum([]byte("a")), ociManifestType, &Platform{OS: "unknown", Architecture: "unknown"}, att),
			entry(sum([]byte("b")), ociManifestType, &Platform{OS: "unknown", Architecture: "unknown"}, nil),
		}}, false, "", []IndexEntry{
			{Digest: d1, OS: "linux", Arch: "amd64", Image: true},
			{Digest: d2, OS: "linux", Arch: "amd64", Image: true},
			{Digest: d1},
			{Digest: sum([]byte("a")), OS: "unknown", Arch: "unknown", Image: true, Attestation: true},
			{Digest: sum([]byte("b")), OS: "unknown", Arch: "unknown", Image: true},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := read(tc.contentType, tc.body)
			if (err != nil) != tc.wantErr || (err != nil && !errors.Is(err, ErrManifestShape)) {
				t.Fatalf("error %v, want error %v of ErrManifestShape", err, tc.wantErr)
			}
			if !tc.wantErr && (got.Config != tc.config || !slices.Equal(got.Entries, tc.entries)) {
				t.Errorf("got config %q entries %+v, want %q %+v", got.Config, got.Entries, tc.config, tc.entries)
			}
		})
	}
}

// TestParseManifestNotJSON: a body that is not JSON is a shape this check refuses, the same on every read.
func TestParseManifestNotJSON(t *testing.T) {
	if _, err := ParseManifest([]byte("<html>"), ociManifestType, ""); !errors.Is(err, ErrManifestShape) {
		t.Errorf("a body that is not JSON gave %v, want ErrManifestShape", err)
	}
}
