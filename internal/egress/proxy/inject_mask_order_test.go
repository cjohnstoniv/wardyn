// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A credential a hold resolved is registered for masking before it is on the entry, where another request
// reads it: while the entry is locked, so nothing can be read, the value must already be masked.
func TestInjectInstallMasksBeforeTheHeaderIsReadable(t *testing.T) {
	for _, tc := range []struct {
		name    string
		install func(i *injector, e *injEntry, r types.ResolvedInjection)
	}{
		{"installHeader", func(i *injector, e *injEntry, r types.ResolvedInjection) { i.installHeader(e, nil, r, 0) }},
		{"publishResolved", func(i *injector, _ *injEntry, r types.ResolvedInjection) {
			i.publishResolved("dev.azure.test", 0, r, func() bool { return true })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := &injector{byHost: map[string]*injEntry{}, maskKey: uuid.New(), reauth: newReauthCoordinator()}
			t.Cleanup(func() { procRegistry.Evict(i.maskKey) })
			e := &injEntry{}
			i.byHost[hostKey("dev.azure.test")] = e
			value := "Bearer " + uuid.NewString()
			r := types.ResolvedInjection{Header: "Authorization", Value: value}
			masked := func() bool {
				return !bytes.Contains(procRegistry.Masker(i.maskKey).Mask([]byte("x "+value+" y")), []byte(value))
			}

			e.reMu.Lock()
			done := make(chan struct{})
			go func() {
				defer close(done)
				tc.install(i, e, r)
			}()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			for !masked() {
				select {
				case <-ctx.Done():
					e.reMu.Unlock()
					wait, stop := context.WithTimeout(t.Context(), 5*time.Second)
					defer stop()
					select {
					case <-done:
					case <-wait.Done():
					}
					t.Fatal("the credential was not masked before it could be read off the entry")
				default:
					runtime.Gosched()
				}
			}
			if got := e.header.value; got != "" {
				t.Errorf("the entry held %q before its lock was released, want nothing", got)
			}
			e.reMu.Unlock()
			finish, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			select {
			case <-done:
			case <-finish.Done():
				t.Fatal("the install did not finish")
			}
			if got := e.header.value; got != value {
				t.Errorf("the entry holds %q, want %q", got, value)
			}
		})
	}
}
