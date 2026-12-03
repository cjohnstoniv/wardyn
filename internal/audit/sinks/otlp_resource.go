// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Limits on the operator's resource: a request carries it whole, every time.
const (
	defaultServiceName  = "wardynd"
	maxResourceAttrs    = 32
	maxResourceKeyLen   = 128
	maxResourceValueLen = 256
)

// resourceKey is an attribute key: letters, digits, '_' and '-' in '.'-separated segments, starting with a letter.
var resourceKey = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*(\.[A-Za-z0-9_-]+)*$`)

const (
	errServiceNameText = "sinks.otlp: service_name must be valid UTF-8 (an invalid byte or an unpaired surrogate escape was found)"
	errResourceText    = "sinks.otlp: resource_attributes must be valid UTF-8 in every key and value (an invalid byte or an unpaired surrogate escape was found)"
)

// UnmarshalJSON decodes the otlp block as the sinks config's strict decoder would. It first refuses a repeated
// service_name or resource_attributes (so exactly one raw occurrence is checked and the standard library's merge of
// repeats never runs), then invalid UTF-8, or an unpaired surrogate escape, in the raw bytes of service_name and
// resource_attributes: encoding/json would replace either with U+FFFD and report nothing.
func (c *OTLPConfig) UnmarshalJSON(b []byte) error {
	if err := refuseDuplicateResourceFields(b); err != nil {
		return err
	}
	var raw struct {
		ServiceName        json.RawMessage `json:"service_name"`
		ResourceAttributes json.RawMessage `json:"resource_attributes"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	if !rawJSONText(raw.ServiceName) {
		return errors.New(errServiceNameText)
	}
	if !rawJSONText(raw.ResourceAttributes) {
		return errors.New(errResourceText)
	}
	type plain OTLPConfig // no UnmarshalJSON: no recursion
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields() // a custom unmarshaler does not inherit the outer decoder's setting
	return dec.Decode((*plain)(c))
}

// refuseDuplicateResourceFields walks the otlp object's top-level keys and refuses service_name or
// resource_attributes given twice (names compared without case, as encoding/json matches fields), and a key given
// twice inside resource_attributes. b is already valid JSON; a value that is not an object is left to the decode.
func refuseDuplicateResourceFields(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil
	}
	var seenName, seenAttrs bool
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil
		}
		key, _ := t.(string)
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil
		}
		switch {
		case strings.EqualFold(key, "service_name"):
			if seenName {
				return errors.New("otlp sink: service_name appears more than once")
			}
			seenName = true
		case strings.EqualFold(key, "resource_attributes"):
			if seenAttrs {
				return errors.New("otlp sink: resource_attributes appears more than once")
			}
			seenAttrs = true
			if k, dup := duplicateKey(val); dup {
				return fmt.Errorf("otlp sink: resource_attributes key %q appears more than once", k)
			}
		}
	}
	return nil
}

// duplicateKey returns the first key that an object value names twice (exact match, as a map decodes), and false for
// anything that is not an object.
func duplicateKey(val []byte) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(val))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return "", false
	}
	seen := map[string]bool{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return "", false
		}
		key, _ := t.(string)
		if seen[key] {
			return key, true
		}
		seen[key] = true
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return "", false
		}
	}
	return "", false
}

// rawJSONText reports whether b, the raw bytes of a JSON value, is valid UTF-8 and every \uXXXX escape in it is
// outside the surrogate range or a high surrogate directly followed by a low one. Empty b (an absent field) passes.
func rawJSONText(b []byte) bool {
	if !utf8.Valid(b) {
		return false
	}
	for i := 0; i < len(b); i++ {
		if b[i] != '\\' {
			continue
		}
		if i+1 >= len(b) {
			return true
		}
		if b[i+1] != 'u' {
			i++ // an escaped character, so `\\u` is a backslash then text
			continue
		}
		r, ok := hex4(b, i+2)
		if !ok {
			return true // not valid JSON; the decode reports it
		}
		switch {
		case r >= 0xD800 && r <= 0xDBFF:
			if i+11 >= len(b) || b[i+6] != '\\' || b[i+7] != 'u' {
				return false
			}
			lo, ok := hex4(b, i+8)
			if !ok || lo < 0xDC00 || lo > 0xDFFF {
				return false
			}
			i += 11
		case r >= 0xDC00 && r <= 0xDFFF:
			return false
		default:
			i += 5
		}
	}
	return true
}

// hex4 reads four hex digits of b at i.
func hex4(b []byte, i int) (rune, bool) {
	if i+4 > len(b) {
		return 0, false
	}
	var r rune
	for _, c := range b[i : i+4] {
		switch {
		case c >= '0' && c <= '9':
			r = r<<4 | rune(c-'0')
		case c >= 'a' && c <= 'f':
			r = r<<4 | rune(c-'a'+10)
		case c >= 'A' && c <= 'F':
			r = r<<4 | rune(c-'A'+10)
		default:
			return 0, false
		}
	}
	return r, true
}

func hasControl(s string) bool {
	return strings.IndexFunc(s, unicode.IsControl) >= 0
}

// validateResource checks service_name and resource_attributes and returns the first problem, keys in sorted order so
// it is deterministic. No message carries a value or the service name.
func (c OTLPConfig) validateResource() error {
	if !utf8.ValidString(c.ServiceName) {
		return errors.New(errServiceNameText)
	}
	if len(c.ServiceName) > maxResourceValueLen {
		return errors.New("sinks.otlp: service_name is longer than 256 bytes")
	}
	if hasControl(c.ServiceName) {
		return errors.New("sinks.otlp: service_name must have no control characters")
	}
	if len(c.ResourceAttributes) > maxResourceAttrs {
		return fmt.Errorf("sinks.otlp: resource_attributes has %d entries; at most %d", len(c.ResourceAttributes), maxResourceAttrs)
	}
	for _, k := range slices.Sorted(maps.Keys(c.ResourceAttributes)) {
		v := c.ResourceAttributes[k]
		if !utf8.ValidString(k) || !utf8.ValidString(v) {
			return errors.New(errResourceText)
		}
		switch lk := strings.ToLower(k); {
		case lk == "service.name":
			return errors.New("sinks.otlp: resource_attributes cannot set service.name; set service_name instead")
		case lk == "service.instance.id":
			return errors.New("sinks.otlp: resource_attributes cannot set service.instance.id; WARDYN_AUDIT_SOURCE sets it")
		case strings.HasPrefix(lk, "wardyn."):
			return fmt.Errorf("sinks.otlp: resource_attributes key %q uses the wardyn. prefix, which is Wardyn's own", k)
		}
		if len(k) > maxResourceKeyLen || !resourceKey.MatchString(k) {
			return fmt.Errorf("sinks.otlp: resource_attributes key %q is not a valid attribute key (letters, digits, '_' and '-' in '.'-separated segments, starting with a letter, at most 128 bytes)", k)
		}
		switch {
		case v == "":
			return fmt.Errorf("sinks.otlp: resource_attributes %q has an empty value", k)
		case len(v) > maxResourceValueLen:
			return fmt.Errorf("sinks.otlp: resource_attributes %q value is longer than 256 bytes", k)
		case hasControl(v):
			return fmt.Errorf("sinks.otlp: resource_attributes %q value must have no control characters", k)
		}
	}
	return nil
}

// resource is the resource every logs and traces request of this sink carries: service.name (service_name, default
// wardynd), service.instance.id when WARDYN_AUDIT_SOURCE is set (read here, at send time, as before), then each
// resource_attributes entry sorted by key.
func (c OTLPConfig) resource() []otlpAttr {
	attrs := []otlpAttr{{"service.name", otlpValue{cmp.Or(c.ServiceName, defaultServiceName)}}}
	if Source != "" {
		attrs = append(attrs, otlpAttr{"service.instance.id", otlpValue{Source}})
	}
	for _, k := range slices.Sorted(maps.Keys(c.ResourceAttributes)) {
		attrs = append(attrs, otlpAttr{k, otlpValue{c.ResourceAttributes[k]}})
	}
	return attrs
}

// OTLPResource returns the otlp block's effective service_name and its resource_attributes, and set false when
// cfgJSON has no otlp block or the block sets neither (the old resource, so no row). The config was already
// refused at boot if invalid; an error here is the decode's.
func OTLPResource(cfgJSON []byte) (serviceName string, attrs map[string]string, set bool, err error) {
	if len(bytes.TrimSpace(cfgJSON)) == 0 {
		return "", nil, false, nil
	}
	cfg, err := decodeConfig(cfgJSON)
	if err != nil {
		return "", nil, false, configErr("sinks.OTLPResource", err)
	}
	if cfg.OTLP == nil || (cfg.OTLP.ServiceName == "" && len(cfg.OTLP.ResourceAttributes) == 0) {
		return "", nil, false, nil
	}
	return cmp.Or(cfg.OTLP.ServiceName, defaultServiceName), maps.Clone(cfg.OTLP.ResourceAttributes), true, nil
}

// ServiceName is the service.name this sink's own resource carries.
func (o *OTLPSink) ServiceName() string { return cmp.Or(o.cfg.ServiceName, defaultServiceName) }
