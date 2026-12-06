// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/google/uuid"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"golang.org/x/text/unicode/norm"
	"google.golang.org/protobuf/proto"

	"github.com/cjohnstoniv/wardyn/internal/tracectx"
)

// SandboxSpanRun is the run a sandbox export is checked against: wardynd's own record, never the export's.
type SandboxSpanRun struct {
	RunID   uuid.UUID
	TraceID string // the run's minted trace id
	// ReservedServiceName is the otlp sink's service_name (OTLPSink.ServiceName). An export whose resource
	// service.name equals it, in any case, is refused reserved_name, as one starting with "wardyn" is. "" adds nothing.
	ReservedServiceName string
}

var (
	ErrSandboxSpansInvalid    = errors.New("not an OTLP trace export Wardyn accepts")
	ErrSandboxSpansOtherTrace = errors.New("a span is not in the run's trace")
	ErrSandboxSpansHoldSecret = errors.New("the export holds a value registered as one of the run's secrets")
	ErrSandboxSpansUnchecked  = errors.New("the run's secrets could not all be checked")
)

// Refusal labels: the only text an ErrSandboxSpansInvalid carries.
const (
	labelNotProtobuf      = "not_protobuf"
	labelTooMuchWork      = "too_much_work"
	labelValueTooDeep     = "value_too_deep"
	labelValueTooWide     = "value_too_wide"
	labelTooManyResources = "too_many_resources"
	labelSpanCount        = "span_count"
	labelTooManyAttrs     = "too_many_attributes"
	labelTooManyEvents    = "too_many_events"
	labelTooManyLinks     = "too_many_links"
	labelTooManyScopes    = "too_many_scopes"
	labelStringTooLong    = "string_too_long"
	labelBadEnum          = "bad_enum"
	labelStrindex         = "strindex"
	labelBytesValue       = "bytes_value"
	labelBadSpanID        = "bad_span_id"
	labelBadParentID      = "bad_parent_id"
	labelBadLink          = "bad_link"
	labelReservedName     = "reserved_name"
	labelScanTooLarge     = "scan_too_large"
)

// Limits on one sandbox export.
const (
	maxSandboxResources   = 64
	maxSandboxSpans       = 2048
	maxSandboxAttrs       = 128 // on one resource, scope, span, event or link
	maxSandboxEvents      = 128 // events per span, links per span
	maxSandboxString      = 16 << 10
	maxSandboxValueDepth  = 4
	maxSandboxValueWidth  = 128
	maxSandboxScopes      = 1024
	maxSandboxTotalAttrs  = 32768
	maxSandboxEventsLinks = 32768
)

const (
	reservedKeyPrefix   = "wardyn."
	reservedNamePrefix  = "wardyn"
	attrRunID           = "wardyn.run_id"
	attrEvidenceSource  = "wardyn.evidence_source"
	evidenceSourceValue = "sandbox"
	attrServiceName     = "service.name"
)

// CheckedSpans is Wardyn's re-encoding of a checked export and the number of spans it holds.
type CheckedSpans struct {
	Body  []byte
	Spans int64
}

func invalidExport(label string) error { return fmt.Errorf("%w: %s", ErrSandboxSpansInvalid, label) }

// CheckSandboxSpans decodes a run's own OTLP/HTTP protobuf trace export, checks it against the run, and returns
// Wardyn's re-encoding of it. TRUST BOUNDARY: every byte of body is the sandbox's. Nothing in it
// names the run; the run comes from run. Only fields of the pinned schema survive, each under a fixed rule: kept,
// cleared, checked or refused. Unknown fields are dropped.
// An error never carries caller content: an invalid export's error wraps ErrSandboxSpansInvalid with one rule label
// from a fixed list.
func CheckSandboxSpans(body []byte, run SandboxSpanRun, mask RunValueMasker) (CheckedSpans, error) {
	if mask == nil || !tracectx.ValidTraceID(run.TraceID) {
		return CheckedSpans{}, ErrSandboxSpansUnchecked
	}
	if label := otlpWireBudget(body); label != "" {
		return CheckedSpans{}, invalidExport(label)
	}
	td := &tracepb.TracesData{}
	if err := (proto.UnmarshalOptions{DiscardUnknown: true, RecursionLimit: 32}).Unmarshal(body, td); err != nil {
		return CheckedSpans{}, invalidExport(labelNotProtobuf)
	}
	for _, rs := range td.GetResourceSpans() {
		if rs.GetResource() != nil {
			rs.Resource.EntityRefs = nil
		}
	}
	spans, label := checkShape(td)
	if label != "" {
		return CheckedSpans{}, invalidExport(label)
	}
	if err := checkIDs(td, run); err != nil {
		return CheckedSpans{}, err
	}
	if err := checkSecrets(td, run, mask); err != nil {
		return CheckedSpans{}, err
	}
	if reservedNames(td, run.ReservedServiceName) {
		return CheckedSpans{}, invalidExport(labelReservedName)
	}
	stampAndStrip(td, run.RunID)
	out, err := proto.MarshalOptions{Deterministic: true}.Marshal(td)
	if err != nil {
		return CheckedSpans{}, invalidExport(labelNotProtobuf)
	}
	return CheckedSpans{Body: out, Spans: spans}, nil
}

// shapeCheck holds the running totals of the request-wide limits and the first label refused.
type shapeCheck struct {
	label                       string
	spans, scopes, kvs, eventsL int
}

func (s *shapeCheck) refuse(label string) {
	if s.label == "" {
		s.label = label
	}
}

func (s *shapeCheck) str(v string) {
	if len(v) > maxSandboxString {
		s.refuse(labelStringTooLong)
	}
}

// checkShape applies the limits table and the per-field refusals. It returns the span count.
func checkShape(td *tracepb.TracesData) (int64, string) {
	s := &shapeCheck{}
	if len(td.GetResourceSpans()) > maxSandboxResources {
		return 0, labelTooManyResources
	}
	for _, rs := range td.GetResourceSpans() {
		s.str(rs.GetSchemaUrl())
		s.attrs(rs.GetResource().GetAttributes())
		s.scopes += len(rs.GetScopeSpans())
		if s.scopes > maxSandboxScopes {
			s.refuse(labelTooManyScopes)
		}
		for _, ss := range rs.GetScopeSpans() {
			s.scopeSpans(ss)
			if s.label != "" {
				return 0, s.label
			}
		}
		if s.label != "" {
			return 0, s.label
		}
	}
	if s.spans < 1 || s.spans > maxSandboxSpans {
		return 0, labelSpanCount
	}
	return int64(s.spans), ""
}

func (s *shapeCheck) scopeSpans(ss *tracepb.ScopeSpans) {
	s.str(ss.GetSchemaUrl())
	s.str(ss.GetScope().GetName())
	s.str(ss.GetScope().GetVersion())
	s.attrs(ss.GetScope().GetAttributes())
	s.spans += len(ss.GetSpans())
	if s.spans > maxSandboxSpans {
		s.refuse(labelSpanCount)
		return
	}
	for _, sp := range ss.GetSpans() {
		s.span(sp)
		if s.label != "" {
			return
		}
	}
}

func (s *shapeCheck) span(sp *tracepb.Span) {
	s.str(sp.GetTraceState())
	s.str(sp.GetName())
	s.str(sp.GetStatus().GetMessage())
	if sp.GetKind() < 0 || sp.GetKind() > tracepb.Span_SPAN_KIND_CONSUMER {
		s.refuse(labelBadEnum)
	}
	if c := sp.GetStatus().GetCode(); c < 0 || c > tracepb.Status_STATUS_CODE_ERROR {
		s.refuse(labelBadEnum)
	}
	s.attrs(sp.GetAttributes())
	if len(sp.GetEvents()) > maxSandboxEvents {
		s.refuse(labelTooManyEvents)
	}
	if len(sp.GetLinks()) > maxSandboxEvents {
		s.refuse(labelTooManyLinks)
	}
	s.eventsL += len(sp.GetEvents()) + len(sp.GetLinks())
	if s.eventsL > maxSandboxEventsLinks {
		s.refuse(labelTooManyEvents)
	}
	for _, ev := range sp.GetEvents() {
		s.str(ev.GetName())
		s.attrs(ev.GetAttributes())
	}
	for _, l := range sp.GetLinks() {
		s.str(l.GetTraceState())
		s.attrs(l.GetAttributes())
	}
}

// attrs checks the attribute list of one resource, scope, span, event or link.
func (s *shapeCheck) attrs(kvs []*commonpb.KeyValue) {
	if len(kvs) > maxSandboxAttrs {
		s.refuse(labelTooManyAttrs)
		return
	}
	s.kvList(kvs, 1)
}

func (s *shapeCheck) kvList(kvs []*commonpb.KeyValue, depth int) {
	s.kvs += len(kvs)
	if s.kvs > maxSandboxTotalAttrs {
		s.refuse(labelTooManyAttrs)
		return
	}
	for _, kv := range kvs {
		s.str(kv.GetKey())
		if kv.GetKeyStrindex() != 0 {
			s.refuse(labelStrindex)
		}
		s.value(kv.GetValue(), depth)
		if s.label != "" {
			return
		}
	}
}

// value checks an AnyValue at depth, where an attribute's own value is depth 1.
func (s *shapeCheck) value(v *commonpb.AnyValue, depth int) {
	if v == nil {
		return
	}
	if depth > maxSandboxValueDepth {
		s.refuse(labelValueTooDeep)
		return
	}
	switch x := v.GetValue().(type) {
	case *commonpb.AnyValue_StringValue:
		s.str(x.StringValue)
	case *commonpb.AnyValue_BytesValue:
		s.refuse(labelBytesValue)
	case *commonpb.AnyValue_StringValueStrindex:
		s.refuse(labelStrindex)
	case *commonpb.AnyValue_ArrayValue:
		vals := x.ArrayValue.GetValues()
		if len(vals) > maxSandboxValueWidth {
			s.refuse(labelValueTooWide)
			return
		}
		for _, e := range vals {
			s.value(e, depth+1)
			if s.label != "" {
				return
			}
		}
	case *commonpb.AnyValue_KvlistValue:
		kvs := x.KvlistValue.GetValues()
		if len(kvs) > maxSandboxValueWidth {
			s.refuse(labelValueTooWide)
			return
		}
		s.kvList(kvs, depth+1)
	}
}

// checkIDs applies step 6: the span, parent and link ids and the run's trace.
func checkIDs(td *tracepb.TracesData, run SandboxSpanRun) error {
	trace, err := hex.DecodeString(run.TraceID)
	if err != nil {
		return ErrSandboxSpansUnchecked
	}
	runSpan, _ := hex.DecodeString(tracectx.RunSpanID(run.TraceID, run.RunID))
	for _, rs := range td.GetResourceSpans() {
		for _, ss := range rs.GetScopeSpans() {
			for _, sp := range ss.GetSpans() {
				if !bytes.Equal(sp.GetTraceId(), trace) {
					return ErrSandboxSpansOtherTrace
				}
				if !validID(sp.GetSpanId(), 8) || bytes.Equal(sp.GetSpanId(), runSpan) {
					return invalidExport(labelBadSpanID)
				}
				if p := sp.GetParentSpanId(); len(p) != 0 && !validID(p, 8) {
					return invalidExport(labelBadParentID)
				}
				for _, l := range sp.GetLinks() {
					if !validID(l.GetTraceId(), 16) || !validID(l.GetSpanId(), 8) {
						return invalidExport(labelBadLink)
					}
				}
			}
		}
	}
	return nil
}

// validID reports whether id is n bytes and not all zero.
func validID(id []byte, n int) bool {
	return len(id) == n && slices.ContainsFunc(id, func(b byte) bool { return b != 0 })
}

// maxSecretBuf bounds the one buffer the run's masker sees. A formatted double or a long run of decimal numbers is
// larger than the wire bytes that carried it, so the request's size does not bound the buffer: the buffer is refused
// as scan_too_large before it grows past this, and before it is cloned. 8 MiB is twice the proxy's 4 MiB export cap.
// A var so a test can lower it.
var maxSecretBuf = 8 << 20

// maxFloatText is more than the longest text strconv gives a float64 in 'f' form (a little over 330 bytes).
const maxFloatText = 400

// secretBuf is the one buffer the run's masker sees. Zero numbers and empty strings that no oneof selected are
// left out: the re-encoding does not carry them either. An AnyValue's selected string, integer or double is always
// in it, at its default value too, since the re-encoding keeps the selection.
type secretBuf struct {
	b    []byte
	over bool // a value would have taken the buffer past maxSecretBuf; nothing more is added
}

// room reports whether n more bytes fit, and records that they did not.
func (s *secretBuf) room(n int) bool {
	if s.over || len(s.b)+n > maxSecretBuf {
		s.over = true
		return false
	}
	return true
}

func (s *secretBuf) str(v string) {
	if v != "" {
		s.selStr(v)
	}
}

// selStr adds v and its delimiter, even when v is empty.
func (s *secretBuf) selStr(v string) {
	if s.room(len(v) + 1) {
		s.b = append(append(s.b, v...), 0)
	}
}

func (s *secretBuf) num(v uint64) {
	if v != 0 && s.room(21) {
		s.b = append(strconv.AppendUint(s.b, v, 10), 0)
	}
}

func (s *secretBuf) selSigned(v int64) {
	if s.room(21) {
		s.b = append(strconv.AppendInt(s.b, v, 10), 0)
	}
}

func (s *secretBuf) selFloat(v float64) {
	if s.room(maxFloatText) {
		s.b = append(strconv.AppendFloat(s.b, v, 'f', -1, 64), 0)
	}
}

func (s *secretBuf) id(v []byte) {
	if len(v) != 0 && s.room(2*len(v)+1) {
		s.b = append(hex.AppendEncode(s.b, v), 0)
	}
}

// checkSecrets is step 7: one masker call over every string, number and id of the request as decoded.
func checkSecrets(td *tracepb.TracesData, run SandboxSpanRun, mask RunValueMasker) error {
	var sb secretBuf
	for _, rs := range td.GetResourceSpans() {
		sb.str(rs.GetSchemaUrl())
		sb.num(uint64(rs.GetResource().GetDroppedAttributesCount()))
		sb.attrs(rs.GetResource().GetAttributes())
		for _, ss := range rs.GetScopeSpans() {
			sb.str(ss.GetSchemaUrl())
			sb.str(ss.GetScope().GetName())
			sb.str(ss.GetScope().GetVersion())
			sb.num(uint64(ss.GetScope().GetDroppedAttributesCount()))
			sb.attrs(ss.GetScope().GetAttributes())
			for _, sp := range ss.GetSpans() {
				sb.span(sp)
			}
		}
	}
	if sb.over {
		return invalidExport(labelScanTooLarge)
	}
	masked, whole := mask(run.RunID, slices.Clone(sb.b))
	if !whole {
		return ErrSandboxSpansUnchecked
	}
	if !bytes.Equal(masked, sb.b) {
		return ErrSandboxSpansHoldSecret
	}
	return nil
}

func (s *secretBuf) span(sp *tracepb.Span) {
	s.id(sp.GetSpanId())
	s.id(sp.GetParentSpanId())
	s.str(sp.GetTraceState())
	s.str(sp.GetName())
	s.num(uint64(sp.GetFlags()))
	s.num(uint64(sp.GetKind()))
	s.num(sp.GetStartTimeUnixNano())
	s.num(sp.GetEndTimeUnixNano())
	s.num(uint64(sp.GetDroppedAttributesCount()))
	s.num(uint64(sp.GetDroppedEventsCount()))
	s.num(uint64(sp.GetDroppedLinksCount()))
	s.attrs(sp.GetAttributes())
	s.str(sp.GetStatus().GetMessage())
	s.num(uint64(sp.GetStatus().GetCode()))
	for _, ev := range sp.GetEvents() {
		s.num(ev.GetTimeUnixNano())
		s.str(ev.GetName())
		s.num(uint64(ev.GetDroppedAttributesCount()))
		s.attrs(ev.GetAttributes())
	}
	for _, l := range sp.GetLinks() {
		s.id(l.GetTraceId())
		s.id(l.GetSpanId())
		s.str(l.GetTraceState())
		s.num(uint64(l.GetFlags()))
		s.num(uint64(l.GetDroppedAttributesCount()))
		s.attrs(l.GetAttributes())
	}
}

func (s *secretBuf) attrs(kvs []*commonpb.KeyValue) {
	for _, kv := range kvs {
		s.str(kv.GetKey())
		s.value(kv.GetValue())
	}
}

func (s *secretBuf) value(v *commonpb.AnyValue) {
	switch x := v.GetValue().(type) {
	case *commonpb.AnyValue_StringValue:
		s.selStr(x.StringValue)
	case *commonpb.AnyValue_IntValue:
		s.selSigned(x.IntValue)
	case *commonpb.AnyValue_DoubleValue:
		s.selFloat(x.DoubleValue)
	case *commonpb.AnyValue_ArrayValue:
		for _, e := range x.ArrayValue.GetValues() {
			s.value(e)
		}
	case *commonpb.AnyValue_KvlistValue:
		s.attrs(x.KvlistValue.GetValues())
	}
}

// reservedNames is step 8: a resource service.name or a scope name that starts with "wardyn" is Wardyn's, and so is a
// resource service.name equal, in any case, to the receiving sink's own service_name (name, when not empty). The
// equality is read after sameName's normalising, and a service.name that is not a string is refused outright.
func reservedNames(td *tracepb.TracesData, name string) bool {
	reserved := func(v string) bool { return strings.HasPrefix(strings.ToLower(v), reservedNamePrefix) }
	for _, rs := range td.GetResourceSpans() {
		for _, kv := range rs.GetResource().GetAttributes() {
			if kv.GetKey() != attrServiceName {
				continue
			}
			sv, isString := kv.GetValue().GetValue().(*commonpb.AnyValue_StringValue)
			if !isString {
				return true
			}
			v := sv.StringValue
			if reserved(v) || (name != "" && sameName(v, name)) {
				return true
			}
		}
		for _, ss := range rs.GetScopeSpans() {
			if reserved(ss.GetScope().GetName()) {
				return true
			}
		}
	}
	return false
}

// sameName reports whether two service names are one name once the look-alikes are removed: surrounding white
// space and zero-width and other invisible format characters are dropped, any dash becomes "-", the rest is
// compared under NFKC, and case is ignored.
func sameName(a, b string) bool {
	return strings.EqualFold(foldName(a), foldName(b))
}

func foldName(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.Is(unicode.Cf, r):
			return -1
		case unicode.Is(unicode.Dash, r):
			return '-'
		}
		return r
	}, norm.NFKC.String(s))
	return strings.TrimSpace(s)
}

// stampAndStrip is step 9: it removes every "wardyn."-prefixed attribute the sandbox wrote and stamps each
// resource with the run and the evidence source.
func stampAndStrip(td *tracepb.TracesData, runID uuid.UUID) {
	for _, rs := range td.GetResourceSpans() {
		if rs.Resource == nil {
			rs.Resource = &resourcepb.Resource{}
		}
		rs.Resource.Attributes = append(stripReserved(rs.Resource.Attributes),
			stringAttr(attrRunID, runID.String()), stringAttr(attrEvidenceSource, evidenceSourceValue))
		for _, ss := range rs.GetScopeSpans() {
			if ss.Scope != nil {
				ss.Scope.Attributes = stripReserved(ss.Scope.Attributes)
			}
			for _, sp := range ss.GetSpans() {
				sp.Attributes = stripReserved(sp.Attributes)
				for _, ev := range sp.GetEvents() {
					ev.Attributes = stripReserved(ev.Attributes)
				}
				for _, l := range sp.GetLinks() {
					l.Attributes = stripReserved(l.Attributes)
				}
			}
		}
	}
}

func stripReserved(kvs []*commonpb.KeyValue) []*commonpb.KeyValue {
	return slices.DeleteFunc(kvs, func(kv *commonpb.KeyValue) bool {
		return strings.HasPrefix(strings.ToLower(kv.GetKey()), reservedKeyPrefix)
	})
}

func stringAttr(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
}
