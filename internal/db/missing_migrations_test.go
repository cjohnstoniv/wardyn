// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package db

import (
	"slices"
	"testing"
)

func TestMissingMigrations(t *testing.T) {
	shipped := []string{"0001_a.sql", "0069_secret_envelope_v1.sql", "0070_c.sql"}
	for _, c := range []struct {
		name    string
		applied []string
		want    []string
	}{
		{"every name recorded", []string{"0001_a.sql", "0069_secret_envelope_v1.sql", "0070_c.sql"}, nil},
		{"a gap below the newest", []string{"0069_secret_envelope_v1.sql", "0070_c.sql"}, []string{"0001_a.sql"}},
		{"a retired name alone does not stand for its new one", []string{"0001_a.sql", "0065_secret_envelope_v1.sql", "0070_c.sql"}, []string{"0069_secret_envelope_v1.sql"}},
		{"both the retired and the current name", []string{"0001_a.sql", "0065_secret_envelope_v1.sql", "0069_secret_envelope_v1.sql", "0070_c.sql"}, nil},
		{"an unrelated name stands for nothing", []string{"0001_a.sql", "0070_c.sql", "0002_x.sql"}, []string{"0069_secret_envelope_v1.sql"}},
	} {
		if got := missingMigrations(shipped, c.applied); !slices.Equal(got, c.want) {
			t.Errorf("%s: missingMigrations = %v, want %v", c.name, got, c.want)
		}
	}
}
