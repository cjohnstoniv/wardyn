// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// sanitized runs SanitizeAuditEvent on data and returns the event and its data decoded.
func sanitized(t *testing.T, data string) (types.AuditEvent, map[string]any) {
	t.Helper()
	ev := types.AuditEvent{Action: "egress.deny", Data: json.RawMessage(data)}
	store.SanitizeAuditEvent(&ev)
	var got map[string]any
	if len(ev.Data) > 0 {
		if err := json.Unmarshal(ev.Data, &got); err != nil {
			t.Fatalf("data after sanitizing is not an object: %s", ev.Data)
		}
	}
	return ev, got
}

func TestSanitizeAuditEvent_ValueAndList(t *testing.T) {
	_, got := sanitized(t, `{"host":"a.example","path":"/x\u0000y","n":12345678901234567890123}`)
	if got["path"] != "/x�y" {
		t.Errorf("path = %q, want the NUL replaced by U+FFFD", got["path"])
	}
	if !reflect.DeepEqual(got["sanitized"], []any{"data/path"}) {
		t.Errorf("sanitized = %v, want [data/path]", got["sanitized"])
	}
	if got["host"] != "a.example" {
		t.Errorf("host = %v, want it untouched", got["host"])
	}
}

// An unaffected large integer keeps every digit: the data is decoded with UseNumber, not as float64.
func TestSanitizeAuditEvent_LargeIntegerExact(t *testing.T) {
	ev, _ := sanitized(t, `{"n":12345678901234567890123,"p":"\u0000"}`)
	if !bytes.Contains(ev.Data, []byte(`12345678901234567890123`)) {
		t.Errorf("data = %s, want the large integer kept exactly", ev.Data)
	}
}

// A row with no NUL is left byte for byte as it was, odd spacing and HTML characters included, and a literal
// backslash then "u0000" (written \\u0000 in JSON) holds no NUL and is left alone.
func TestSanitizeAuditEvent_NoNULIsByteIdentical(t *testing.T) {
	for name, data := range map[string]string{
		"plain":           `{"a" :  "<b>&" , "n": 1.50}`,
		"literal escaped": `{"p":"\\u0000","q":"a\\u0000b"}`,
		"none":            ``,
	} {
		ev := types.AuditEvent{Target: "/ok", Actor: "a", SourceIP: "10.0.0.1", Data: json.RawMessage(data)}
		store.SanitizeAuditEvent(&ev)
		if string(ev.Data) != data || ev.Target != "/ok" {
			t.Errorf("%s: data %q target %q, want both unchanged", name, ev.Data, ev.Target)
		}
	}
}

func TestSanitizeAuditEvent_TargetActorSourceIP(t *testing.T) {
	ev := types.AuditEvent{Target: "/a\x00b", Actor: "x\x00", SourceIP: "\x001.2.3.4"}
	store.SanitizeAuditEvent(&ev)
	if ev.Target != "/a�b" || ev.Actor != "x�" || ev.SourceIP != "�1.2.3.4" {
		t.Errorf("event = %+v, want every NUL replaced", ev)
	}
	var got map[string]any
	if err := json.Unmarshal(ev.Data, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got["sanitized"], []any{"target", "actor", "source_ip"}) {
		t.Errorf("sanitized = %v, want [target actor source_ip]", got["sanitized"])
	}
}

func TestSanitizeAuditEvent_KeyAndNesting(t *testing.T) {
	_, got := sanitized(t, `{"k\u0000":1,"items":[{"v":"\u0000"}]}`)
	if got["k�"] != json.Number("1") && got["k�"] != float64(1) {
		t.Errorf("data = %v, want the key k\\uFFFD kept with its value", got)
	}
	want := []any{"data/items/0/v", "data/k�"}
	if gotList, _ := got["sanitized"].([]any); len(gotList) != 2 || !(reflect.DeepEqual(gotList, want) || reflect.DeepEqual(gotList, []any{want[1], want[0]})) {
		t.Errorf("sanitized = %v, want %v", got["sanitized"], want)
	}
}

// A replaced member name that collides with another keeps both: the replaced one takes a suffix.
func TestSanitizeAuditEvent_KeyCollision(t *testing.T) {
	_, got := sanitized(t, `{"a�":1,"a\u0000":2}`)
	if got["a�"] != float64(1) || got["a�#2"] != float64(2) {
		t.Errorf("data = %v, want a\\uFFFD:1 and a\\uFFFD#2:2", got)
	}
	_, got = sanitized(t, `{"a�":1,"a�#2":3,"a\u0000":2}`)
	if got["a�"] != float64(1) || got["a�#2"] != float64(3) || got["a�#3"] != float64(2) {
		t.Errorf("data = %v, want the existing #2 kept and the replaced name at #3", got)
	}
}

// The list never overwrites a member the row already has: it goes under the first free of sanitized,
// _sanitized, __sanitized, ... and the existing members stay as they were.
func TestSanitizeAuditEvent_ListNameTaken(t *testing.T) {
	_, got := sanitized(t, `{"sanitized":"mine","p":"\u0000"}`)
	if got["sanitized"] != "mine" || !reflect.DeepEqual(got["_sanitized"], []any{"data/p"}) {
		t.Errorf("data = %v, want sanitized kept and the list at _sanitized", got)
	}
	_, got = sanitized(t, `{"sanitized":"mine","_sanitized":"too","p":"\u0000"}`)
	if got["sanitized"] != "mine" || got["_sanitized"] != "too" || !reflect.DeepEqual(got["__sanitized"], []any{"data/p"}) {
		t.Errorf("data = %v, want both kept and the list at __sanitized", got)
	}
}

// Applying it to a row it already changed changes nothing, so a replayed line or a retried batch stores the same bytes.
func TestSanitizeAuditEvent_Idempotent(t *testing.T) {
	ev, _ := sanitized(t, `{"p":"\u0000","k\u0000":"v"}`)
	again := ev
	store.SanitizeAuditEvent(&again)
	if !bytes.Equal(ev.Data, again.Data) {
		t.Errorf("second pass changed the data: %s -> %s", ev.Data, again.Data)
	}
}

// Data that is not an object has its NULs replaced and carries no list.
func TestSanitizeAuditEvent_NonObjectData(t *testing.T) {
	ev := types.AuditEvent{Data: json.RawMessage(`["a\u0000"]`)}
	store.SanitizeAuditEvent(&ev)
	var got []string
	if err := json.Unmarshal(ev.Data, &got); err != nil || len(got) != 1 || got[0] != "a�" {
		t.Errorf("data = %s, %v, want [\"a\\uFFFD\"]", ev.Data, err)
	}
}

// CapAuditTarget only bounds the length: a NUL is left for SanitizeAuditEvent, which runs first and records where it was.
func TestCapAuditTarget_LeavesNULToSanitize(t *testing.T) {
	if got := store.CapAuditTarget("/a\x00b"); got != "/a\x00b" {
		t.Errorf("CapAuditTarget = %q, want the NUL kept", got)
	}
}

// Data that is not exactly one valid JSON value keeps its original bytes, so the insert's own validation error
// stands: trailing bytes, a second value, a truncated value. A NUL in the target is still replaced.
func TestSanitizeAuditEvent_NotOneValueKeepsBytes(t *testing.T) {
	for name, data := range map[string]string{
		"trailing garbage": `{"p":"\u0000"} x`,
		"two values":       `{"p":"\u0000"}{"q":"\u0000"}`,
		"truncated":        `{"p":"\u0000"`,
		"trailing comma":   `{"p":"\u0000",}`,
	} {
		ev := types.AuditEvent{Target: "/a\x00", Data: json.RawMessage(data)}
		store.SanitizeAuditEvent(&ev)
		if string(ev.Data) != data {
			t.Errorf("%s: data %q, want the original bytes", name, ev.Data)
		}
		if ev.Target != "/a\uFFFD" {
			t.Errorf("%s: target %q, want the NUL replaced", name, ev.Target)
		}
	}
	ok := types.AuditEvent{Data: json.RawMessage(" {\"p\":\"\\u0000\"} \n")} // surrounding whitespace is still one value
	store.SanitizeAuditEvent(&ok)
	if bytes.Contains(ok.Data, []byte(`\u0000`)) {
		t.Errorf("data %q, want a value with surrounding whitespace sanitized", ok.Data)
	}
}
