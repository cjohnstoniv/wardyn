// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/cliprofile"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestLogoutReadsTheStoreUnderTheLock: a sign-in that moves the item to the other store after logout read
// where it was stored does not leave the session live. Logout signs out the item where it is stored now.
func TestLogoutReadsTheStoreUnderTheLock(t *testing.T) {
	f := newSignInOrg(t)
	cliEnv(t, nil)
	openBrowser = func(approve string) error { go approveInBrowser(t, f, nil)(approve); return nil }
	if _, _, err := runCLI(t, "", "login", f.srv.URL); err != nil {
		t.Fatalf("login: %v", err)
	}
	dir, err := cliprofile.Dir()
	if err != nil {
		t.Fatal(err)
	}
	prev := beforeLogoutLock
	t.Cleanup(func() { beforeLogoutLock = prev })
	beforeLogoutLock = func() {
		it := storedItem(t, f.srv.URL)
		if err := (fileStore{dir}).put(f.srv.URL, it); err != nil {
			t.Errorf("move to the file store: %v", err)
		}
		if err := (keychainStore{}).del(f.srv.URL); err != nil {
			t.Errorf("leave the keychain: %v", err)
		}
		if err := cliprofile.WriteSessionStore(dir, f.srv.URL, types.CLIStoreFile); err != nil {
			t.Errorf("record the file store: %v", err)
		}
	}
	out, _, err := runCLI(t, "", "logout", "--url", f.srv.URL)
	if err != nil || out != fmt.Sprintf(copyLoggedOut+"\n", f.srv.URL) {
		t.Fatalf("logout: %q, %v", out, err)
	}
	if f.liveSessions() != 0 {
		t.Errorf("%d live sessions after logout, want the session ended", f.liveSessions())
	}
	if _, found, _ := (fileStore{dir}).get(f.srv.URL); found {
		t.Error("the item is still in the file store after logout")
	}
}
