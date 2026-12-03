// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	statuspb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// routeOTLPTraces is where a traced run's OpenTelemetry SDK posts its spans (OTEL_EXPORTER_OTLP_TRACES_ENDPOINT).
const routeOTLPTraces = "/wardyn/v1/otlp/v1/traces"

// ruleSourceOTLP marks each export's decision row. Never activity (egress.CountsAsActivity).
const ruleSourceOTLP = egress.RuleSourceOTLP

// maxOTLPExportBytes caps one export. The OpenTelemetry SDKs' default batch (512 spans) fits well under it.
const maxOTLPExportBytes = 4 << 20

const (
	otlpContentType      = "application/x-protobuf"
	otlpControlPlanePath = "/api/v1/internal/otlp/v1/traces"
	otlpAnswerHeader     = "X-Wardyn-OTLP-Answer"
	// maxOTLPReasonText bounds each of the control plane's reason and text in a message to the run.
	maxOTLPReasonText = 256
	// maxOTLPRetryAfter is the longest Retry-After, in seconds, passed on to the run.
	maxOTLPRetryAfter = 60
)

// servesOTLP is whether r is a run's own span export this proxy takes: a POST to the route, on a run that may export.
func (p *Proxy) servesOTLP(r *http.Request) bool {
	return p.exportSpans && r.Method == http.MethodPost && r.URL.Path == routeOTLPTraces
}

// handleBrokerOTLP forwards a traced run's own OTLP/HTTP protobuf trace export to wardynd with the run token.
// TRUST BOUNDARY: the body is the sandbox's and is not parsed here; wardynd decodes and checks it. Of wardynd's answer
// only its status, its reason and text, its Retry-After and its own success body reach the run, as an OTLP Status or
// as that body: never a header or a body that is the collector's.
func (p *Proxy) handleBrokerOTLP(w http.ResponseWriter, r *http.Request) {
	deny := func(cause string, code int, msg string, retryAfter int) {
		p.emitLocalDecisionCause(r, egress.Deny, ruleSourceOTLP, nil, cause)
		writeOTLPStatus(w, code, msg, retryAfter)
	}
	if encoded(r.Header.Values("Content-Encoding")) {
		deny("otlp_export_encoded", http.StatusUnsupportedMediaType,
			"wardyn: send OTLP uncompressed (OTEL_EXPORTER_OTLP_TRACES_COMPRESSION=none)", 0)
		return
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != otlpContentType {
		deny("otlp_export_type", http.StatusUnsupportedMediaType,
			"wardyn: the OTLP trace route takes application/x-protobuf only (OTEL_EXPORTER_OTLP_TRACES_PROTOCOL=http/protobuf)", 0)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxOTLPExportBytes+1))
	if err != nil {
		writeOTLPStatus(w, http.StatusBadRequest, "wardyn: the export could not be read", 0)
		return
	}
	if len(body) > maxOTLPExportBytes {
		deny("otlp_export_too_large", http.StatusRequestEntityTooLarge,
			"wardyn: an OTLP trace export may be at most 4 MiB; send smaller batches", 0)
		return
	}
	unreachable := func() {
		deny("otlp_control_plane_unreachable", http.StatusBadGateway,
			"wardyn: the control plane could not be reached; send again later", 5)
	}
	hdr := http.Header{}
	hdr.Set("Content-Type", otlpContentType)
	resp, err := p.forwardToControlPlaneWith(r.Context(), http.MethodPost, otlpControlPlanePath, body, hdr)
	if err != nil {
		unreachable()
		return
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := readWholeAnswer(resp.Body)
	if err != nil {
		unreachable()
		return
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		answer := ""
		switch v := resp.Header.Get(otlpAnswerHeader); v {
		case "partial", "unread", "warning":
			answer = v
		}
		p.emitLocalDecisionCause(r, egress.Allow, ruleSourceOTLP, nil, answer)
		h := w.Header()
		h.Set("Content-Type", otlpContentType)
		h.Set("Content-Length", strconv.Itoa(len(respBody)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(respBody)
		return
	}
	reason, msg := otlpRefusal(resp.StatusCode, respBody)
	ra := 0
	if n, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && n >= 1 && n <= maxOTLPRetryAfter {
		ra = n
	}
	deny(reason, resp.StatusCode, msg, ra)
}

// encoded reports whether any Content-Encoding value is something other than identity.
func encoded(values []string) bool {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" && !strings.EqualFold(v, "identity") {
			return true
		}
	}
	return false
}

// otlpRefusal is wardynd's reason token (the row's cause, "" when it carries none) and the sentence for the run, from
// its JSON error body.
func otlpRefusal(status int, body []byte) (reason, msg string) {
	reason = orgRefusalReason(body)
	if reason == "" {
		return "", "wardyn: the control plane refused the export (HTTP " + strconv.Itoa(status) + ")"
	}
	var m struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &m)
	return reason, "wardyn: " + cutText(reason, maxOTLPReasonText) + ": " + cutText(m.Error, maxOTLPReasonText)
}

// cutText is s cut to at most n bytes at a character boundary, and valid UTF-8.
func cutText(s string, n int) string {
	if len(s) > n {
		s = s[:n]
		for len(s) > 0 && !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	return strings.ToValidUTF8(s, "")
}

// writeOTLPStatus answers the run's SDK with an OTLP/HTTP failure: status code, Content-Type application/x-protobuf,
// and a google.rpc.Status whose message is Wardyn's text. retryAfter > 0 sets Retry-After in seconds.
func writeOTLPStatus(w http.ResponseWriter, code int, msg string, retryAfter int) {
	if code < http.StatusBadRequest {
		code = http.StatusBadGateway // a status this route never writes as a failure
	}
	b, err := proto.Marshal(&statuspb.Status{Code: rpcCode(code), Message: cutText(msg, 2*maxOTLPReasonText+64)})
	if err != nil {
		b = nil
	}
	h := w.Header()
	h.Set("Content-Type", otlpContentType)
	h.Set("Content-Length", strconv.Itoa(len(b)))
	if retryAfter > 0 {
		h.Set("Retry-After", strconv.Itoa(retryAfter))
	}
	w.WriteHeader(code)
	_, _ = w.Write(b)
}

// rpcCode is the google.rpc.Code for an HTTP status (the OTLP/HTTP mapping).
func rpcCode(httpStatus int) int32 {
	switch httpStatus {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		return 3 // INVALID_ARGUMENT
	case http.StatusUnauthorized:
		return 16 // UNAUTHENTICATED
	case http.StatusForbidden:
		return 7 // PERMISSION_DENIED
	case http.StatusNotFound:
		return 5 // NOT_FOUND
	case http.StatusConflict:
		return 9 // FAILED_PRECONDITION
	case http.StatusTooManyRequests:
		return 8 // RESOURCE_EXHAUSTED
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return 14 // UNAVAILABLE
	}
	return 13 // INTERNAL
}
