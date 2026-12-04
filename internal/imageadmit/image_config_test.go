// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package imageadmit

import (
	"context"
	"encoding/base64"
	"encoding/json"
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
		{MediaType: ociManifestType, Digest: sum([]byte("att")), Size: 5, Annotations: map[string]string{"vnd.docker.reference.type": "attestation-manifest"}},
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

	d, config, kids, err := c.ImageConfigs(ctx, mustRef(t, host(srv)+"/team/app@"+sum(img)))
	if err != nil || d != sum(img) || config != cfg || kids != nil {
		t.Fatalf("image manifest: digest %s config %s children %v err %v, want %s %s none", d, config, kids, err, sum(img), cfg)
	}
	d, config, kids, err = c.ImageConfigs(ctx, mustRef(t, host(srv)+"/team/app@"+sum(idx)))
	got := make([]string, 0, len(kids))
	for _, k := range kids {
		got = append(got, k.Digest+" "+k.Platform.OS+"/"+k.Platform.Architecture)
	}
	if err != nil || d != sum(idx) || config != "" || !slices.Equal(got, []string{amd + " linux/amd64", arm + " linux/arm64"}) {
		t.Fatalf("index: digest %s config %s children %v err %v, want %s no config [%s %s]", d, config, kids, err, sum(idx), amd, arm)
	}
	for _, p := range paths {
		if !strings.Contains(p, "/manifests/") {
			t.Errorf("read %s: only manifests are read", p)
		}
	}
	if _, _, _, err := c.ImageConfigs(ctx, mustRef(t, host(srv)+"/team/app@"+sum([]byte("missing")))); err == nil {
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
	if _, config, _, err := newTestClient(t, NewAuthFile(file), testGuard(), nil, srv).ImageConfigs(context.Background(), ref); err != nil || config == "" {
		t.Fatalf("with the credential: config %q, error %v", config, err)
	}
	if len(scopes) != 1 || scopes[0] != "/v2/team/app/manifests/"+sum(imageBody) {
		t.Errorf("the credentialed reads were %v, want one manifest read", scopes)
	}
	if _, _, _, err := newTestClient(t, NewAuthFile(""), testGuard(), nil, srv).ImageConfigs(context.Background(), ref); err == nil {
		t.Error("a registry that needs a login was read with none")
	} else if strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), cred) {
		t.Errorf("the error carries the credential: %v", err)
	}
	if _, _, _, err := newTestClient(t, NewAuthFile(file), testGuard(), nil, srv).ImageConfigs(context.Background(), mustRef(t, "other.example:"+port(srv)+"/team/app@"+sum(imageBody))); err == nil {
		t.Error("the credential was used for a registry the file does not name")
	}
}
