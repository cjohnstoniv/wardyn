// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clienttesting "k8s.io/client-go/testing"
)

// With keep off, a refused delete of an MCP Service is tolerated only where the Service then reads as gone. A Service
// the Role will not let the server read may remain, so the refusal is reported, as for the run's own Service.
func TestDeleteMCPServices_ForbiddenToleratedOnlyWithNoServiceLeft(t *testing.T) {
	for _, tc := range []struct {
		name      string
		forbidGet bool
		wantErr   bool
	}{
		{"the Service reads as gone", false, false},
		{"the Service cannot be read", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs, _ := newMCPTestDriver(t, Config{})
			refused := apierrors.NewForbidden(schema.GroupResource{Resource: "services"}, "", errors.New("test: refused"))
			cs.PrependReactor("delete", "services", func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, refused
			})
			if tc.forbidGet {
				cs.PrependReactor("get", "services", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, refused
				})
			}
			err := d.deleteMCPServices(context.Background(), testNamespace, uuid.New())
			if !tc.wantErr && err != nil {
				t.Errorf("deleteMCPServices = %v, want nil: the Service reads as gone", err)
			}
			if tc.wantErr && !errors.Is(err, refused) {
				t.Errorf("deleteMCPServices = %v, want the refusal returned", err)
			}
		})
	}
}
