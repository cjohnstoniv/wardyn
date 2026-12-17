// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package contentscan

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// sidecarDetector forwards each span's text to an OPERATOR-CONFIGURED
// out-of-process detection service over HTTP and maps its content-free
// findings back — how Python-only PII/NER engines plug into the Go proxy.
// Scan is FAIL-OPEN: any error/timeout/non-200 yields no findings and never
// blocks the traffic path; whether the outage itself blocks is a separate
// Engine-level decision (ShouldBlock, keyed on OnScannerError). The URL is
// trusted operator config, not agent-chosen, so this is not an SSRF surface.
type sidecarDetector struct {
	url    string
	client *http.Client
	// presidio sends and reads Presidio's /analyze format instead of Wardyn's own.
	presidio bool
}

func newSidecarDetector(url string, client *http.Client) *sidecarDetector {
	if client == nil {
		client = &http.Client{
			Timeout: 2 * time.Second,
			// The configured URL is the only recipient of a span's text, so a redirect is
			// returned as the response, and its non-200 status is a sidecar error.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	return &sidecarDetector{url: url, client: client}
}

// maxSidecarCallsPerRequest bounds the sidecar round trips one scanned request may
// cost: a body of many one-character strings is one span each, and the byte budget
// does not see them. Past it the sidecar counts as failed for the request, as any
// other sidecar error does, but is recorded as sidecar_call_cap so audit can tell a cap from an outage.
const maxSidecarCallsPerRequest = 64

var errSidecarCallCap = fmt.Errorf("sidecar: more than %d spans in one request", maxSidecarCallsPerRequest)

type sidecarRequest struct {
	Text      string `json:"text"`
	FieldPath string `json:"field_path"`
}

type sidecarFinding struct {
	Type     string `json:"type"`
	Category string `json:"category"` // "secret" | "pii" | "classified"
	Start    int    `json:"start"`
	End      int    `json:"end"`
	Severity string `json:"severity"`
}

type sidecarResponse struct {
	Findings []sidecarFinding `json:"findings"`
}

// maxSidecarType bounds the finding type a detector service names.
const maxSidecarType = 64

// sidecarType is a detector service's finding type as the finding's detector name keeps it: the type itself
// when it is 1 to maxSidecarType characters, each an ASCII letter, digit, '_', '.' or '-' (the shape of an
// entity label), else "finding". The check bounds length and characters only: matched text of that shape,
// one word or an unbroken run of digits, is kept as it is, so the detector service is trusted to name labels.
func sidecarType(typ string) string {
	if typ == "" || len(typ) > maxSidecarType {
		return "finding"
	}
	for _, r := range typ {
		if !('a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || r == '_' || r == '.' || r == '-') {
			return "finding"
		}
	}
	return typ
}

// Scan satisfies the Detector interface, swallowing the underlying error so a
// sidecar hiccup never bricks the pipeline. The Engine calls scanReport
// directly instead, so it can record a failed scan as degraded rather than
// indistinguishable from a genuinely clean inspection.
func (d *sidecarDetector) Scan(s Span, dst *[]Finding) {
	_ = d.scanReport(context.Background(), s, dst)
}

// scanReport returns a non-nil error when the sidecar could NOT be consulted,
// letting the Engine mark Result.Skipped/"sidecar_error" so ShouldBlock can
// honor OnScannerError. The traffic path never blocks on this error directly.
func (d *sidecarDetector) scanReport(ctx context.Context, s Span, dst *[]Finding) error {
	if d.presidio {
		return d.scanPresidio(ctx, s, dst)
	}
	body, err := json.Marshal(sidecarRequest{Text: s.Text, FieldPath: s.FieldPath})
	if err != nil {
		return fmt.Errorf("sidecar: marshal request: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("sidecar: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("sidecar: request failed: %w", err)
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("sidecar: non-200 status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("sidecar: read response: %w", err)
	}
	// A reply is one JSON object with a findings field. null, {} or an {"error":...} body would
	// decode to no findings and read as a clean scan, and a second document after the first was
	// never read, so each is a sidecar error. {"findings":null} names the field (a Go sidecar's
	// empty slice encodes to it) and is a clean reply. The field is found as the decoder below
	// finds it, in any letter case, so a detector that writes "Findings" keeps reporting.
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return fmt.Errorf("sidecar: decode response: %w", err)
	}
	named := false
	for k := range top {
		named = named || strings.EqualFold(k, "findings")
	}
	if !named {
		return fmt.Errorf("sidecar: reply has no findings field")
	}
	var sr sidecarResponse
	if err := json.Unmarshal(raw, &sr); err != nil {
		return fmt.Errorf("sidecar: decode response: %w", err)
	}
	path := maskFormats(s.FieldPath)
	for _, f := range sr.Findings {
		cat := Category(strings.ToLower(f.Category))
		switch cat {
		case CategorySecret, CategoryPII, CategoryClassified:
		default:
			cat = CategoryPII
		}
		sev := Severity(strings.ToLower(f.Severity))
		if sev == SevInfo || severityRank(sev) == 0 {
			sev = SevMedium
		}
		length := f.End - f.Start
		if length < 0 {
			length = 0
		}
		typ := sidecarType(f.Type)
		*dst = append(*dst, Finding{
			Detector:  "sidecar:" + typ,
			Category:  cat,
			FieldPath: path,
			Offset:    f.Start,
			Length:    length,
			Severity:  sev,
			Sample:    maskedPlaceholder,
		})
	}
	return nil
}
