// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package egress

import (
	"sync"
	"time"

	"github.com/google/uuid"
)

// CallSpan is one sandbox request's call span, kept by the run proxy while it serves the request: made when the
// proxy takes the request, prepared when the proxy stamps its trace context, sent when a request carrying it
// reaches the upstream transport, and turned into one call-end record when its handler returns. A span that was
// prepared and never sent ends with nothing: no row carries its id and no call record is written. It never reads
// a URL or a header. Every method is safe for concurrent use (the usage meter and the answer's body report from
// other goroutines) and does nothing on a nil *CallSpan.
type CallSpan struct {
	started     time.Time
	reservation uuid.UUID

	mu       sync.Mutex
	id       string
	context  string
	prepared bool
	sent     bool
	sentAt   time.Time

	answered     bool
	answeredAt   time.Time
	status       int
	answerStream bool
	hasBody      bool
	sendFailed   bool
	bodyEnded    bool
	bodyComplete bool

	model      string
	noteStream bool
	tool       string
	usage      *ModelUsage

	haveRow    bool
	host       string
	port       int
	method     string
	ruleSource string
	refused    bool
}

// NewCallSpan is a holder for a request taken at started. reservation is the room held on the run's spool for the
// call record, copied to the record's Request.AuditReservation; uuid.Nil when none is held.
func NewCallSpan(started time.Time, reservation uuid.UUID) *CallSpan {
	return &CallSpan{started: started, reservation: reservation}
}

// Prepare names the span when the proxy stamps the request. It reports true only on the call that named it; later
// stamps (a retry, an HTTP/2 fallback) share the name.
func (c *CallSpan) Prepare(id, context string) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.prepared {
		return false
	}
	c.prepared, c.id, c.context = true, id, context
	return true
}

// Sent records that a request carrying the span reached the upstream transport at at. The first call after Prepare
// sets SentAt; later calls change nothing; a call before Prepare does nothing.
func (c *CallSpan) Sent(at time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.prepared || c.sent {
		return
	}
	c.sent, c.sentAt = true, at
}

// ID is the span id, "" before Prepare.
func (c *CallSpan) ID() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.id
}

// Context is the span's CallContext*, "" before Prepare.
func (c *CallSpan) Context() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.context
}

// Answered records the answer to a send: at, its status, whether it is an event stream, and whether it has a body
// to read (false for none and for a 101 upgrade, which counts as read). A later answer replaces an earlier one.
func (c *CallSpan) Answered(at time.Time, status int, stream, hasBody bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.answered, c.answeredAt, c.status, c.answerStream, c.hasBody = true, at, status, stream, hasBody
	c.sendFailed, c.bodyEnded, c.bodyComplete = false, false, false
}

// SendFailed records a send that got no answer. An answer an earlier send got was discarded with it, so its
// status, time and body state go too: a Deny written after this is no refusal of a response.
func (c *CallSpan) SendFailed() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sendFailed = true
	c.answered, c.answeredAt, c.status, c.answerStream, c.hasBody = false, time.Time{}, 0, false, false
	c.bodyEnded, c.bodyComplete = false, false
}

// BodyEnded records how the last answer's body ended: complete at EOF, else closed early.
func (c *CallSpan) BodyEnded(complete bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bodyEnded, c.bodyComplete = true, complete
}

// NoteModel records a metered call's request model (already cut to 256 bytes) and ORs the stream flag.
func (c *CallSpan) NoteModel(model string, stream bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.model = model
	c.noteStream = c.noteStream || stream
}

// NoteTool records the one tool an MCP tools/call named.
func (c *CallSpan) NoteTool(tool string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tool = tool
}

// NoteRow stamps d and learns from it; nothing before Sent, nothing for a CallEnded record. A usage record gives the
// span its counts and gets no SpanID. Any other row gets SpanID; the first such row also gives the span its host,
// port, method and rule source, never its path; a Deny written after an answer marks the call refused.
func (c *CallSpan) NoteRow(d *DecisionLog) {
	if c == nil || d == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.sent || d.Decision == CallEnded {
		return
	}
	if d.Usage != nil {
		u := *d.Usage
		c.usage = &u
		return
	}
	d.SpanID = c.id
	if !c.haveRow {
		c.haveRow = true
		c.host, c.port, c.method, c.ruleSource = d.Request.Host, d.Request.Port, d.Request.Method, d.RuleSource
	}
	if d.Decision == Deny && c.answered {
		c.refused = true
	}
}

// End is the call-end record at now; false unless Sent was called. Request: RunID runID, Time now, Relayed relayed,
// AuditReservation the holder's reservation, and Host, Port, Method from the first row ("" and 0 when none was
// written). Decision CallEnded, RuleSource the first row's, SpanID the span's, and Call filled from the fields above.
func (c *CallSpan) End(runID uuid.UUID, relayed bool, now time.Time) (DecisionLog, bool) {
	if c == nil {
		return DecisionLog{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.sent {
		return DecisionLog{}, false
	}
	end := &CallEnd{
		SpanID:       c.id,
		Context:      c.context,
		StartedAt:    c.started,
		SentAt:       c.sentAt,
		EndedAt:      now,
		Status:       c.status,
		Ending:       c.ending(),
		Stream:       c.answerStream || c.noteStream,
		RequestModel: c.model,
		Tool:         c.tool,
	}
	if c.answered {
		at := c.answeredAt
		end.AnsweredAt = &at
	}
	if c.usage != nil {
		u := *c.usage
		end.Usage = &u
	}
	return DecisionLog{
		Request: Request{
			AuditReservation: c.reservation,
			RunID:            runID,
			Host:             c.host,
			Port:             c.port,
			Method:           c.method,
			Time:             now,
			Relayed:          relayed,
		},
		Decision:   CallEnded,
		RuleSource: c.ruleSource,
		SpanID:     c.id,
		Call:       end,
	}, true
}

// ending is the CallEnding* the span's state reads as; the caller holds mu.
func (c *CallSpan) ending() string {
	switch {
	case c.refused:
		return CallEndingRefused
	case c.sendFailed || !c.answered:
		return CallEndingError
	case !c.hasBody || (c.bodyEnded && c.bodyComplete):
		return CallEndingComplete
	default:
		return CallEndingCut
	}
}
