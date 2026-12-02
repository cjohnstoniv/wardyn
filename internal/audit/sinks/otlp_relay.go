// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

// maxRelayAnswer bounds how much of the collector's answer is read or discarded.
const maxRelayAnswer = 64 << 10

// RelayOutcome is how the collector took a relayed export.
type RelayOutcome int

const (
	RelayAccepted RelayOutcome = iota // 2xx
	RelayRetry                        // 429, 502, 503, 504, a transport error or a timeout: the SDK may send again
	RelayRefused                      // any other answer, a redirect included
)

// RelayResult is the outcome and, for an accepted export, what the collector's answer said about it.
type RelayResult struct {
	Outcome  RelayOutcome
	Rejected int64 // spans the collector said it rejected, within 0..spans sent; RelayAccepted only
	Unread   bool  // RelayAccepted, but the answer could not be read within its bound or did not validate: Rejected is unknown
	Warned   bool  // RelayAccepted with Rejected 0, and the collector's answer carried a warning; its text is never kept
}

var errNoTraceRelay = errors.New("sinks.otlp: no otlp sink relays run spans")

// RelayTraces posts req, a checked re-encoding from CheckSandboxSpans, to this sink's <endpoint>/v1/traces with the
// sink's bearer_token and headers. One attempt, no redirect: the run's SDK retries. Of the collector's answer only
// the status, a validated rejected count and whether a warning was present are kept; never its text or headers.
// Not an audit row: never queued, never counted as a drop. Nil-safe: a nil sink is RelayRefused.
// The error is set only when no answer came (a transport failure, never carrying the endpoint).
func (o *OTLPSink) RelayTraces(ctx context.Context, req CheckedSpans) (RelayResult, error) {
	if o == nil || o.traces == "" {
		return RelayResult{Outcome: RelayRefused}, errNoTraceRelay
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, o.traces, bytes.NewReader(req.Body))
	if err != nil {
		return RelayResult{Outcome: RelayRefused}, fmt.Errorf("build request: %w", withoutURL(err))
	}
	for name, value := range o.cfg.Headers {
		hr.Header.Set(name, value)
	}
	hr.Header.Set("Content-Type", "application/x-protobuf")
	if o.cfg.BearerToken != "" {
		hr.Header.Set("Authorization", "Bearer "+o.cfg.BearerToken)
	}
	client := &http.Client{
		Timeout:       o.client.Timeout,
		Transport:     o.client.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(hr)
	if err != nil {
		return RelayResult{Outcome: RelayRetry}, relayTransportError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxRelayAnswer))
		return RelayResult{Outcome: relayOutcomeFor(resp.StatusCode)}, nil
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxRelayAnswer+1))
	res := RelayResult{Outcome: RelayAccepted}
	if err != nil {
		res.Unread = true
		return res, nil
	}
	readRelayAnswer(&res, b, resp.Header.Get("Content-Type"), req.Spans)
	return res, nil
}

// relayTransportError is what a failed post reports: one of three fixed sentences, never the error itself. Go's
// HTTP client puts what the collector sent into some of its errors (a malformed status token, a header line), and
// this error is logged, so none of its text is kept. The outcome is a retry whatever the cause.
func relayTransportError(err error) error {
	var ne net.Error
	var op *net.OpError
	switch {
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()):
		return errRelayTimeout
	case errors.As(err, &op) && op.Op == "dial":
		return errRelayDial
	}
	return errRelayTransport
}

var (
	errRelayTimeout   = errors.New("otlp relay: the collector did not answer in time")
	errRelayDial      = errors.New("otlp relay: the collector could not be reached")
	errRelayTransport = errors.New("otlp relay: the post to the collector failed")
)

func relayOutcomeFor(status int) RelayOutcome {
	switch status {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return RelayRetry
	}
	return RelayRefused
}

// readRelayAnswer reads a 2xx answer b into res. Of it only a validated rejected count and the presence of a
// warning are kept.
func readRelayAnswer(res *RelayResult, b []byte, contentType string, sent int64) {
	if len(b) > maxRelayAnswer {
		res.Unread = true
		return
	}
	if len(b) == 0 {
		return
	}
	if contentType != "" {
		if mt, _, err := mime.ParseMediaType(contentType); err != nil || mt != "application/x-protobuf" {
			res.Unread = true
			return
		}
	}
	var msg coltracepb.ExportTraceServiceResponse
	if err := (proto.UnmarshalOptions{DiscardUnknown: true, RecursionLimit: 4}).Unmarshal(b, &msg); err != nil {
		res.Unread = true
		return
	}
	ps := msg.GetPartialSuccess()
	n := ps.GetRejectedSpans()
	switch {
	case n < 0 || n > sent:
		res.Unread = true
	case n > 0:
		res.Rejected = n
	case ps.GetErrorMessage() != "":
		res.Warned = true
	}
}

// TraceExportAnswer is the OTLP/HTTP success body Wardyn gives the run's SDK for an accepted export of sent spans:
// an ExportTraceServiceResponse written fresh, with only Wardyn's text, never the collector's.
func TraceExportAnswer(r RelayResult, sent int64) []byte {
	var ps *coltracepb.ExportTracePartialSuccess
	switch {
	case r.Unread:
		ps = &coltracepb.ExportTracePartialSuccess{
			ErrorMessage: "wardyn: the collector took the export, but its answer could not be read, so some spans may have been rejected",
		}
	case r.Rejected > 0:
		ps = &coltracepb.ExportTracePartialSuccess{
			RejectedSpans: r.Rejected,
			ErrorMessage:  fmt.Sprintf("wardyn: the collector rejected %d of %d spans", r.Rejected, sent),
		}
	case r.Warned:
		ps = &coltracepb.ExportTracePartialSuccess{
			ErrorMessage: "wardyn: the collector took every span and returned a warning, which Wardyn does not pass on",
		}
	}
	b, _ := proto.Marshal(&coltracepb.ExportTraceServiceResponse{PartialSuccess: ps})
	return b
}

// TraceRelay is f's otlp sink when it relays run spans (sandbox_traces), else nil.
func (f *Fanout) TraceRelay() *OTLPSink {
	if f == nil {
		return nil
	}
	for _, c := range f.children {
		if s, ok := c.sink.(*OTLPSink); ok && s != nil && s.cfg.SandboxTraces {
			return s
		}
	}
	return nil
}
