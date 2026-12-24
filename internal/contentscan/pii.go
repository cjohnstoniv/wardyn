// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package contentscan

import "regexp"

// piiDetector flags common PII formats (detect_pii). Best-effort and off-by-default:
// high false-negative/false-positive rates make it a poor control, yet its findings block
// like any other in block mode at or above block_min_severity (default low). Findings are content-free (Sample is a placeholder, not the value).
type piiDetector struct{}

// piiRule is a simple regex PII rule; validate optionally rejects a regex match
// (e.g. Luhn for credit cards) to cut false positives.
type piiRule struct {
	name     string
	re       *regexp.Regexp
	severity Severity
	validate func(string) bool // nil => accept any regex match
}

var piiRules = []piiRule{
	{"email", regexp.MustCompile(`\b[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}\b`), SevLow, nil},
	{"us-ssn", regexp.MustCompile(`\b\d{3}-\d{2}-\d{4}\b`), SevMedium, nil},
	{"credit-card", regexp.MustCompile(`\b(?:\d[ \-]?){13,19}\b`), SevMedium, validLuhn},
	{"iban", regexp.MustCompile(`\b[A-Z]{2}\d{2}[A-Z0-9]{11,30}\b`), SevMedium, nil},
	{"e164-phone", regexp.MustCompile(`\+[1-9]\d{7,14}\b`), SevLow, nil},
}

func (piiDetector) Scan(s Span, dst *[]Finding) {
	path := maskFormats(s.FieldPath)
	for _, rule := range piiRules {
		for _, loc := range rule.re.FindAllStringIndex(s.Text, -1) {
			match := s.Text[loc[0]:loc[1]]
			if rule.validate != nil && !rule.validate(match) {
				continue
			}
			*dst = append(*dst, Finding{
				Detector:  "pii:" + rule.name,
				Category:  CategoryPII,
				FieldPath: path,
				Offset:    loc[0],
				Length:    loc[1] - loc[0],
				Severity:  rule.severity,
				Sample:    maskedPlaceholder,
			})
			// One finding per (rule, span) bounds output.
			break
		}
	}
}

// maskPII masks every piiRules match in a field path, a rule's validator deciding as it does in Scan.
// The path is built from agent-controlled JSON keys, so a personal-data value used as a key would
// otherwise ride into the content-free finding; Engine.sanitizeFieldPath runs it on every finding,
// whether or not detect_pii is on.
func maskPII(path string) string {
	out := path
	for _, rule := range piiRules {
		out = rule.re.ReplaceAllStringFunc(out, func(m string) string {
			if rule.validate != nil && !rule.validate(m) {
				return m
			}
			return maskedPlaceholder
		})
	}
	return out
}

// validLuhn reports whether s's digits pass the Luhn checksum (cuts credit-card false positives).
func validLuhn(s string) bool {
	sum, alt, n := 0, false, 0
	for i := len(s) - 1; i >= 0; i-- {
		c := s[i]
		if c < '0' || c > '9' {
			continue
		}
		d := int(c - '0')
		if alt {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		alt = !alt
		n++
	}
	return n >= 13 && sum%10 == 0
}
