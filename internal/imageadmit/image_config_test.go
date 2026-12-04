// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package imageadmit

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
