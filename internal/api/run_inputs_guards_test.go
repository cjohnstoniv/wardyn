// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"testing"
)

// The route-enumerating guards (TestEveryInternalRouteIsClassifiedForRelay, TestCSRFGuard_EveryMutatingRouteIsFenced and
// the authz matrix) walk relayedInternalRoutes and routeMatrix, so a route missing from them is a missing guard row.
// This pins the run-input routes into each, with the class the design gives them.
func TestRunInputRoutes_AreInEveryGuardTable(t *testing.T) {
	for _, route := range []string{"GET /api/v1/internal/run-inputs/{runID}", "GET /api/v1/internal/run-inputs/{runID}/{inputID}"} {
		if relayed, ok := relayedInternalRoutes[route]; !ok || !relayed {
			t.Errorf("%s: relayed = %v, listed = %v, want relayed true", route, relayed, ok)
		}
		if rc, ok := routeMatrix[route]; !ok || rc.class != classInternal {
			t.Errorf("%s: authz class = %v, listed = %v, want internal", route, rc.class, ok)
		}
	}
	for _, route := range []string{"POST /api/v1/run-inputs", "DELETE /api/v1/run-inputs/{id}"} {
		rc, ok := routeMatrix[route]
		if !ok || rc.class != classMember {
			t.Errorf("%s: authz class = %v, listed = %v, want member (so the CSRF guard fences it)", route, rc.class, ok)
		}
		if !serviceAllowed[route] {
			t.Errorf("%s is not on the service allow-list", route)
		}
		if delegationAllowed[route] {
			t.Errorf("%s is on the delegation allow-list", route)
		}
		if method, _, _ := cutRoute(route); !isMutatingMethod(method) {
			t.Errorf("%s is not a mutating method", route)
		}
	}
}

func cutRoute(route string) (method, pattern string, ok bool) {
	for i := 0; i < len(route); i++ {
		if route[i] == ' ' {
			return route[:i], route[i+1:], true
		}
	}
	return route, "", false
}
