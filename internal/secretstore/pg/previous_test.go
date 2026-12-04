// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package pg

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/subjectkey"
)

// idKEK is a KEK that is only an id: reader and pkReader choose by id alone.
type idKEK string

func (k idKEK) ID() string { return string(k) }
func (idKEK) Wrap(context.Context, []byte, map[string]string) ([]byte, error) {
	return nil, errors.New("not used")
}
func (idKEK) Unwrap(context.Context, []byte, map[string]string) ([]byte, error) {
	return nil, errors.New("not used")
}

// The previous slot opens a row, and a principal key, by exact kek_id and
// nothing else: another azurekv id, a near miss and an empty id are refused,
// and a boot key under a previous key is refused beside a platform key service
// (it moves only under -rewrap-adopt-boot-keys).
func TestReader_PreviousSlotMatchesByExactID(t *testing.T) {
	cur, prev := idKEK("azurekv-key:v/new/new-sig"), idKEK("azurekv-key:v/old/old-sig")
	s := &Store{service: cur, serviceWrites: true, previous: []kek.KEK{prev}}
	for _, c := range []struct {
		name, owner, kekID string
		want               kek.KEK
	}{
		{"the current key service", "alice", cur.ID(), cur},
		{"the previous key service", "alice", prev.ID(), prev},
		{"a kek_id that is not an id", "alice", "github-app-key", nil},
	} {
		got, err := s.reader(envelope{ownedBy: c.owner, name: "pat", kekID: c.kekID})
		if (c.want == nil) != (err != nil) || got != c.want {
			t.Errorf("%s: reader = (%v, %v); want %v", c.name, got, err, c.want)
		}
	}
	for _, id := range []string{"azurekv-key:v/old/other-sig", "azurekv-key:v/old/old-sig ", ""} {
		if k, err := s.reader(envelope{ownedBy: "alice", name: "pat", kekID: id}); err == nil {
			t.Errorf("reader(%q) = %v; want a refusal", id, k)
		}
		if k, err := s.pkReader(subjectkey.DomainDefault, id); err == nil {
			t.Errorf("pkReader(default, %q) = %v; want a refusal", id, k)
		}
	}
	if k, err := s.pkReader(subjectkey.DomainDefault, prev.ID()); err != nil || k != prev {
		t.Errorf("pkReader(default, previous) = (%v, %v); want the previous key service", k, err)
	}
	// A declared domain reads its own key and the previous one, no other.
	dom := idKEK("azurekv-key:v/dom/dom-sig")
	s.domains = secretstore.KeyDomains{"team": dom}
	if k, err := s.pkReader("team", prev.ID()); err != nil || k != prev {
		t.Errorf("pkReader(team, previous) = (%v, %v); want the previous key service", k, err)
	}
	if _, err := s.pkReader("team", "azurekv-key:v/else/else-sig"); err == nil {
		t.Error("pkReader(team, an unknown id) succeeded")
	}
	// With no previous slot the old id is unreachable, by name.
	bare := &Store{service: cur, serviceWrites: true}
	if _, err := bare.reader(envelope{ownedBy: "alice", name: "pat", kekID: prev.ID()}); err == nil || !strings.Contains(err.Error(), "not configured to reach") {
		t.Errorf("reader with no previous slot = %v; want the not-configured refusal", err)
	}
}

// A boot key under the previous key service, beside a platform key service
// that writes, is refused at serving with the adopt instruction, and opens only
// through the adopting copy -rewrap makes (no platform service on it).
func TestReader_PreviousBootKeyNeedsAdoption(t *testing.T) {
	cur, plat, prev := idKEK("azurekv-key:v/new/new-sig"), idKEK("azurekv-key:v/plat/plat-sig"), idKEK("azurekv-key:v/old/old-sig")
	s := &Store{service: cur, serviceWrites: true, platformService: plat, platformWrites: true, previous: []kek.KEK{prev}}
	e := envelope{ownedBy: "", name: "wardyn-signing-key", kekID: prev.ID()}
	if k, err := s.reader(e); !errors.Is(err, ErrAdoptNotRequested) {
		t.Fatalf("serving reader of a boot key under the previous key = (%v, %v); want ErrAdoptNotRequested", k, err)
	}
	adopt := *s
	adopt.platformService, adopt.platformWrites = nil, false
	if k, err := adopt.reader(e); err != nil || k != prev {
		t.Fatalf("adopting reader = (%v, %v); want the previous key service", k, err)
	}
}
