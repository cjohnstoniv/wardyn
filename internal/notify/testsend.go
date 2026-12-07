// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
)

// testTitle marks every chat and mail test message as a test.
const testTitle = "Test message: approval notifications"

// testNote is the last row of a chat or mail test message.
const testNote = "This message does not request approval. An administrator sent it from Wardyn to check this channel."

// TestResult is one test send. An empty Class means the endpoint accepted it.
type TestResult struct{ Channel, Type, Class, DeliveryID string }

// testClient is the delivery client a test send uses, built on first use, after boot has given the
// default transport its trusted CA and proxy. A test replaces it.
var testClient = sync.OnceValue(newClient)

// TestSend sends channel id a fixed test message now. ok is false when notifications are off or no
// channel has that id. It writes nothing: no outbox row, no counter, no audit row (the caller audits).
// It is one attempt and is never retried.
func TestSend(ctx context.Context, id string, now time.Time) (TestResult, bool) {
	c := active.Load()
	if c == nil {
		return TestResult{}, false
	}
	ch := c.channel(id)
	if ch == nil {
		return TestResult{}, false
	}
	deliveryID := uuid.New()
	res := TestResult{Channel: ch.ID, Type: ch.Type, DeliveryID: deliveryID.String()}
	body, err := ch.testBody(deliveryID, now)
	switch {
	case errors.Is(err, errNoRecipient):
		res.Class = classNoRecipient
		return res, true
	case err != nil:
		res.Class = classStore
		return res, true
	}
	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	res.Class = ch.send(sendCtx, testClient(), res.DeliveryID, body, now).class
	return res, true
}

// testBody builds the body this channel's type expects, marked as a test. It carries no run, approval,
// person, caller or console link.
func (ch Channel) testBody(deliveryID uuid.UUID, now time.Time) ([]byte, error) {
	if ch.Type != TypeTeams && ch.Type != TypeSlack && ch.Type != TypeSMTP {
		return json.Marshal(struct {
			Schema     string `json:"schema"`
			DeliveryID string `json:"delivery_id"`
			Event      string `json:"event"`
		}{SchemaV1, deliveryID.String(), "test"})
	}
	msg := message{Title: testTitle, Rows: [][2]string{
		{"Channel", ch.ID},
		{"Sent", now.UTC().Format("2006-01-02 15:04") + " UTC"},
		{"Note", testNote},
	}}
	switch ch.Type {
	case TypeTeams:
		return renderTeams(msg)
	case TypeSlack:
		return renderSlack(msg)
	}
	return ch.renderMail(deliveryID, msg, nil)
}
