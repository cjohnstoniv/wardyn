// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The Teams trigger's schema lists contentUrl as required, with the value null. Every Teams attachment,
// an approval card and a test card alike, carries it explicitly.
func TestRenderTeams_AttachmentCarriesNullContentURL(t *testing.T) {
	approval, err := chatChannel(TypeTeams).render(uuid.New(), 0, fixedFacts(types.ApprovalCredential), consoleURL, secretmask.Masker{})
	if err != nil {
		t.Fatal(err)
	}
	test, err := Channel{ID: "chat", Type: TypeTeams, URL: "https://h.example.com/p"}.testBody(uuid.New(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string][]byte{"approval": approval, "test": test} {
		var msg struct {
			Attachments []map[string]json.RawMessage `json:"attachments"`
		}
		if err := json.Unmarshal(body, &msg); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(msg.Attachments) != 1 {
			t.Fatalf("%s: %d attachments, want 1", name, len(msg.Attachments))
		}
		a := msg.Attachments[0]
		if raw, ok := a["contentUrl"]; !ok || string(raw) != "null" {
			t.Errorf("%s: contentUrl = %s (present %v), want an explicit null", name, raw, ok)
		}
		if string(a["contentType"]) != `"application/vnd.microsoft.card.adaptive"` {
			t.Errorf("%s: contentType = %s", name, a["contentType"])
		}
	}
}
