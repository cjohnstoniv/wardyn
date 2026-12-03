// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks

import (
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"

	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

const (
	// maxWireFields bounds the field occurrences, known or not, one export may hold.
	maxWireFields = 262144
	// maxWireDepth bounds message nesting. A valid export within the value-depth rule nests at most 17.
	maxWireDepth = 24
)

// otlpWireBudget bounds the work decoding body would do, before anything is decoded or allocated. It walks the
// wire format against the pinned TracesData descriptor, descending into every length-delimited field whose
// descriptor field is a message, and counts each field occurrence, known or not. It keeps a depth counter and a
// total, and allocates nothing per field. It returns "" when body is within the budget, else a refusal label.
// TRUST BOUNDARY: body is the sandbox's.
func otlpWireBudget(body []byte) string {
	var fields int
	return wireMessage(body, (*tracepb.TracesData)(nil).ProtoReflect().Descriptor(), 1, &fields)
}

func wireMessage(b []byte, md protoreflect.MessageDescriptor, depth int, fields *int) string {
	if depth > maxWireDepth {
		return labelValueTooDeep
	}
	known := md.Fields()
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 || typ == protowire.StartGroupType || typ == protowire.EndGroupType {
			return labelNotProtobuf
		}
		b = b[n:]
		*fields++
		if *fields > maxWireFields {
			return labelTooMuchWork
		}
		fd := known.ByNumber(num)
		if fd != nil && !wireTypeFits(fd, typ) {
			return labelNotProtobuf
		}
		if fd != nil && fd.Message() != nil {
			inner, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return labelNotProtobuf
			}
			if label := wireMessage(inner, fd.Message(), depth+1, fields); label != "" {
				return label
			}
			b = b[n:]
			continue
		}
		n = protowire.ConsumeFieldValue(num, typ, b)
		if n < 0 {
			return labelNotProtobuf
		}
		b = b[n:]
	}
	return ""
}

// wireTypeFits reports whether typ is a wire type the descriptor field can be written with.
func wireTypeFits(fd protoreflect.FieldDescriptor, typ protowire.Type) bool {
	switch fd.Kind() {
	case protoreflect.MessageKind, protoreflect.StringKind, protoreflect.BytesKind:
		return typ == protowire.BytesType
	case protoreflect.GroupKind:
		return false
	case protoreflect.Fixed64Kind, protoreflect.Sfixed64Kind, protoreflect.DoubleKind:
		return typ == protowire.Fixed64Type || (fd.IsList() && typ == protowire.BytesType)
	case protoreflect.Fixed32Kind, protoreflect.Sfixed32Kind, protoreflect.FloatKind:
		return typ == protowire.Fixed32Type || (fd.IsList() && typ == protowire.BytesType)
	default:
		return typ == protowire.VarintType || (fd.IsList() && typ == protowire.BytesType)
	}
}
