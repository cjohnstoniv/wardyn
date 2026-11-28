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

// A credential a hold resolved is registered for masking before it is put on the entry, where another
// request can read it. The test holds the entry's lock, so the install cannot reach the entry, and
// waits for the credential to be masked while the entry still has none.
func TestInjectInstallMasksBeforeTheHeaderIsReadable(t *testing.T) {
	for name, install := range map[string]func(i *injector, e *injEntry, r types.ResolvedInjection){
		"installHeader":   func(i *injector, e *injEntry, r types.ResolvedInjection) { i.installHeader(e, nil, r) },
		"installResolved": func(i *injector, _ *injEntry, r types.ResolvedInjection) { i.installResolved("dev.azure.test", r) },
	} {
		t.Run(name, func(t *testing.T) {
			i := &injector{byHost: map[string]*injEntry{}, maskKey: uuid.New()}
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
				install(i, e, r)
			}()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for !masked() {
				select {
				case <-ctx.Done():
					e.reMu.Unlock()
					wait, stop := context.WithTimeout(context.Background(), 5*time.Second)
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
				t.Errorf("the entry already holds %q while its lock is held", got)
			}
			e.reMu.Unlock()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("the install did not finish after the lock was released")
			}
			if got := e.header.value; got != value {
				t.Errorf("the entry holds %q, want the installed credential", got)
			}
		})
	}
}
