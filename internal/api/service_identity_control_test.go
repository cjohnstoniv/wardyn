// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// TestControlPatchFieldsPinned: the PATCH body's JSON names are exactly the five below, and the identity control
// door names four of them as refused and takes suspended. A new field of the body must fail here until the door's
// field rule (handleControlServiceIdentity) names it, so an identity controller never changes a field by accident.
func TestControlPatchFieldsPinned(t *testing.T) {
	var got []string
	typ := reflect.TypeOf(client.UpdateServiceIdentityRequest{})
	for i := 0; i < typ.NumField(); i++ {
		got = append(got, strings.Split(typ.Field(i).Tag.Get("json"), ",")[0])
	}
	slices.Sort(got)
	want := []string{"description", "prewrapped_prefix", "sponsor", "sponsor_cap", "suspended"}
	if !slices.Equal(got, want) {
		t.Fatalf("UpdateServiceIdentityRequest's JSON names = %v, want exactly %v: name the new field in handleControlServiceIdentity's refusals first", got, want)
	}
}

// TestControllerTokenPrefixIsNotTheOrdinaryOne: the controller prefix is its own, so a replica without it refuses
// the token before any lookup, and the inbound gateway's prefix is the ordinary one.
func TestControllerTokenPrefixIsNotTheOrdinaryOne(t *testing.T) {
	if controllerTokenPrefix != "wdk_" || strings.HasPrefix(controllerTokenPrefix, apiTokenPrefix) || strings.HasPrefix(apiTokenPrefix, controllerTokenPrefix) {
		t.Fatalf("controllerTokenPrefix = %q beside %q, want wdk_ and neither a prefix of the other", controllerTokenPrefix, apiTokenPrefix)
	}
	want := []string{"DELETE /api/v1/service-identities/{name}", "GET /api/v1/me", "PATCH /api/v1/service-identities/{name}"}
	var got []string
	for k := range controllerAllowed {
		got = append(got, k)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("controllerAllowed = %v, want exactly %v", got, want)
	}
}
