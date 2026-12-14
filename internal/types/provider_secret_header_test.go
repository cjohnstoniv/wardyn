// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A secret-backed header round-trips with its source and an empty value; a plain one marshals as before, with no
// secret key.
func TestProviderHeaderSecretWireShape(t *testing.T) {
	var h types.ProviderHeader
	if err := json.Unmarshal([]byte(`{"name":"X-Upstream-Key","value":"","secret":"shared"}`), &h); err != nil {
		t.Fatal(err)
	}
	if h.Name != "X-Upstream-Key" || h.Value != "" || h.Secret != types.ProviderHeaderSecretShared {
		t.Fatalf("decoded %+v", h)
	}
	out, _ := json.Marshal(types.ProviderHeader{Name: "X-Portkey-Provider", Value: "openai"})
	if string(out) != `{"name":"X-Portkey-Provider","value":"openai"}` {
		t.Errorf("a plain header marshals as %s", out)
	}
	out, _ = json.Marshal(h)
	if string(out) != `{"name":"X-Upstream-Key","value":"","secret":"shared"}` {
		t.Errorf("a secret header marshals as %s; value must stay on the wire, empty", out)
	}
}

// A server that predates the field reads a secret-backed header as a plain one with an empty value, which the
// plain-header value rule refuses at save and the proxy at load: it never sends the header without its value.
func TestProviderHeaderSecretOldShapeRefused(t *testing.T) {
	var old struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	if err := json.Unmarshal([]byte(`{"name":"X-Upstream-Key","value":"","secret":"shared"}`), &old); err != nil {
		t.Fatal(err)
	}
	if old.Value != "" {
		t.Fatalf("old shape decoded value %q, want empty", old.Value)
	}
	if err := proxy.ExtraHeaderValueRefusal(old.Value); err == nil {
		t.Error("an older server's plain-header rule accepts the empty value")
	}
}

// The boundary knob: absent and [] stay distinct on the wire, and it never reaches the overlay.
func TestBoundarySecretHeadersWireShape(t *testing.T) {
	var b types.BoundarySpec
	if err := json.Unmarshal([]byte(`{"provider_secret_headers":[]}`), &b); err != nil {
		t.Fatal(err)
	}
	if b.ProviderSecretHeaders == nil || len(*b.ProviderSecretHeaders) != 0 {
		t.Fatalf("[] decoded as %v, want an empty, present list", b.ProviderSecretHeaders)
	}
	out, _ := json.Marshal(b)
	if string(out) != `{"provider_secret_headers":[]}` {
		t.Errorf("[] marshals as %s", out)
	}
	if out, _ := json.Marshal(types.BoundarySpec{}); string(out) != "{}" {
		t.Errorf("absent marshals as %s, want {}", out)
	}
	list := []types.BoundarySecretHeader{{Host: "gw.corp.example", Header: "X-Upstream-Key", Sources: []string{types.ProviderHeaderSecretShared}}}
	with := types.BoundarySpec{ProviderSecretHeaders: &list}
	if got, want := with.Overlay(), (types.BoundarySpec{}).Overlay(); !reflect.DeepEqual(got, want) {
		t.Errorf("the knob reached the overlay: %+v, want %+v", got, want)
	}
}
