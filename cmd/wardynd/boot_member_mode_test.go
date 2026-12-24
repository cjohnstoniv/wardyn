// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
)

type fixedRoleMappings struct {
	rows []oidc.RoleMapping
	err  error
}

func (m fixedRoleMappings) ListRoleMappings(context.Context) ([]oidc.RoleMapping, error) {
	return m.rows, m.err
}

// Member mode refuses only when nothing at all splits admins from users: an operator list, a chart role map or a
// stored role mapping each keeps boot going, the last one with a warning.
func TestMemberModeEveryoneAdmin(t *testing.T) {
	p := newPendingIdP(t)
	row := []oidc.RoleMapping{{Value: "ops", Role: oidc.RoleAdmin}}
	for _, tt := range []struct {
		name       string
		memberMode bool
		emails     []string
		roleMap    map[string]string
		stored     fixedRoleMappings
		want, warn bool
		wantErr    bool
	}{
		{name: "nothing splits the roles", memberMode: true, want: true},
		{name: "member mode off"},
		{name: "operator list", memberMode: true, emails: []string{"ops@example.com"}},
		{name: "role map", memberMode: true, roleMap: map[string]string{"ops": oidc.RoleAdmin}},
		{name: "stored mapping", memberMode: true, stored: fixedRoleMappings{rows: row}, warn: true},
		{name: "stored mappings unreadable", memberMode: true, stored: fixedRoleMappings{err: errors.New("down")}, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := p.config()
			cfg.LegacyAdminEmails, cfg.RoleMap = tt.emails, tt.roleMap
			authn, err := oidc.NewPending(cfg, pendingKey)
			if err != nil {
				t.Fatal(err)
			}
			logs := captureSlog(t)
			got, err := memberModeEveryoneAdmin(t.Context(), tt.memberMode, authn, tt.stored)
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Fatalf("memberModeEveryoneAdmin = %v, %v; want %v, error %v", got, err, tt.want, tt.wantErr)
			}
			if warned := strings.Contains(logs.String(), "only the role mappings stored in the console"); warned != tt.warn {
				t.Errorf("warned = %v, want %v; log %s", warned, tt.warn, logs)
			}
		})
	}
}

func TestWarnMemberModeShortToken(t *testing.T) {
	for _, tt := range []struct {
		memberMode bool
		token      string
		want       bool
	}{
		{true, "short", true},
		{true, "", false},
		{true, strings.Repeat("a", minAdminTokenLen), false},
		{false, "short", false},
	} {
		logs := captureSlog(t)
		warnMemberModeShortToken(tt.memberMode, tt.token)
		if got := strings.Contains(logs.String(), "WARDYN_ADMIN_TOKEN is short"); got != tt.want {
			t.Errorf("member=%v token=%q: warned %v, want %v", tt.memberMode, tt.token, got, tt.want)
		}
	}
}
