// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const testRunID = "11111111-1111-1111-1111-111111111111"

var (
	// testSecret is the 32-byte key of the Collector known-answer test, built so no key-shaped literal sits in the source.
	testSecret = strings.Repeat("0123456789abcdef", 2)
	testKeyDoc = `"redact_key":{"id":"k1","secret":"` + testSecret + `"}`
)

func testKey() *RedactKey { return &RedactKey{ID: "k1", Secret: testSecret} }

func hmacHex(s string) string {
	m := hmac.New(sha256.New, []byte(testSecret))
	m.Write([]byte(s))
	return hex.EncodeToString(m.Sum(nil))
}

func mustRedactor(t *testing.T, drop, hash []string) *redactor {
	t.Helper()
	r, err := newRedactor(RedactConfig{Drop: drop, Hash: hash}, testKey())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// testEvent is a run row with every column and chain field set.
func testEvent(action, data string) types.AuditEvent {
	run := uuid.MustParse(testRunID)
	return types.AuditEvent{
		ID: uuid.MustParse("22222222-2222-2222-2222-222222222222"), Time: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		RunID: &run, ActorType: types.ActorHuman, Actor: "admin@example.com", Action: action, Target: "example.org",
		Outcome: "success", SourceIP: "203.0.113.9", Data: json.RawMessage(data), PrevHash: "prev-hash", RowHash: "row-hash",
	}
}

func dataMap(t *testing.T, ev types.AuditEvent) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(ev.Data, &m); err != nil {
		t.Fatalf("data %q: %v", ev.Data, err)
	}
	return m
}

func redactedFields(t *testing.T, ev types.AuditEvent) []string {
	t.Helper()
	var out []string
	for _, v := range dataMap(t, ev)[redactedFieldsKey].([]any) {
		out = append(out, v.(string))
	}
	return out
}

// wires is what each sink put on the wire for one event.
type wires struct{ syslog, file, webhook, logs, spans, acked []byte }

func (w wires) all() map[string][]byte {
	return map[string][]byte{"syslog": w.syslog, "file": w.file, "webhook": w.webhook, "otlp logs": w.logs, "otlp spans": w.spans, "acked": w.acked}
}

// export sends ev through every sink with the same redact block (rules is its JSON, "null" for none): syslog to
// a local UDP listener, the file sink to a temp dir, webhook and otlp to an httptest server, and the
// acknowledged encoder on its own.
func export(t *testing.T, rules string, ev types.AuditEvent) wires {
	t.Helper()
	var mu sync.Mutex
	var w wires
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/v1/logs":
			w.logs = append(w.logs, b...)
		case "/v1/traces":
			w.spans = append(w.spans, b...)
		default:
			w.webhook = append(w.webhook, b...)
		}
	}))
	defer srv.Close()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	path := filepath.Join(t.TempDir(), "audit.log")
	cfg := fmt.Sprintf(`{%s,"syslog":{"network":"udp","addr":%q,"redact":%s},"webhook":{"url":%q,"flush_interval":"20ms","redact":%s},`+
		`"file":{"path":%q,"redact":%s},"otlp":{"endpoint":%q,"traces":true,"flush_interval":"20ms","redact":%s}}`,
		testKeyDoc, pc.LocalAddr().String(), rules, srv.URL+"/hook", rules, path, rules, srv.URL, rules)
	children, err := ParseSinks([]byte(cfg))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range children {
		if r, ok := c.(interface{ Run(context.Context) }); ok {
			go r.Run(context.Background())
		}
		if err := c.Emit(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range children {
		if err := c.(io.Closer).Close(); err != nil {
			t.Fatal(err)
		}
	}
	buf := make([]byte, 65536)
	_ = pc.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _, err := pc.ReadFrom(buf)
	if err != nil {
		t.Fatalf("syslog: %v", err)
	}
	_, w.syslog, _ = bytes.Cut(buf[:n], []byte("{"))
	w.syslog = bytes.TrimRight(append([]byte("{"), w.syslog...), "\n")
	if w.file, err = os.ReadFile(path); err != nil {
		t.Fatal(err)
	}
	ack, err := AcknowledgedWebhook([]byte(fmt.Sprintf(`{%s,"webhook":{"url":%q,"delivery":"acknowledged","redact":%s}}`, testKeyDoc, srv.URL, rules)))
	if err != nil {
		t.Fatal(err)
	}
	if w.acked, err = encodeAckedBatch([]types.FederatedAuditEvent{{AuditEvent: ev, Seq: 41}}, ack.redactor); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	return w
}

func TestRedactConfig_Refusals(t *testing.T) {
	const short = "abcdefghijklmnopqrstuvwxyz01234"
	const classes = "path, requester, tool_arguments, hostname, client_address, actor, target, source_ip or data.<key>[.<key>...]"
	protected := ": id, time, run_id, actor_type, action, outcome, prev_hash, row_hash and seq are what a collector deduplicates and verifies on"
	hook := func(redact string) string {
		return `{` + testKeyDoc + `,"webhook":{"url":"https://h.example.com/i","redact":` + redact + `}}`
	}
	cases := []struct{ name, cfg, want string }{
		{"key id", `{"redact_key":{"id":"bad id","secret":"` + testSecret + `"}}`,
			"sinks.ParseSinks: redact_key: id must be 1 to 32 characters of A-Z, a-z, 0-9, '.', '_' or '-'"},
		{"key id empty", `{"redact_key":{"id":"","secret":"` + testSecret + `"}}`,
			"sinks.ParseSinks: redact_key: id must be 1 to 32 characters of A-Z, a-z, 0-9, '.', '_' or '-'"},
		{"secret short", `{"redact_key":{"id":"k","secret":"` + short + `"}}`, "sinks.ParseSinks: redact_key: secret must be at least 32 bytes"},
		{"hash without key", `{"file":{"path":"/x","redact":{"hash":["path"]}}}`,
			"sinks.ParseSinks: file: redact: hash needs redact_key at the top level of the sinks config"},
		{"unknown", hook(`{"drop":["nope"]}`), `sinks.ParseSinks: webhook: redact: "nope" is not a field class or selector; want ` + classes},
		{"bare data key", hook(`{"drop":["subject"]}`), `sinks.ParseSinks: webhook: redact: "subject" is not a field class or selector; want ` + classes},
		{"upper selector", hook(`{"drop":["data.Foo"]}`), `sinks.ParseSinks: webhook: redact: "data.Foo" is not a field class or selector; want ` + classes},
		{"empty selector key", hook(`{"drop":["data."]}`), `sinks.ParseSinks: webhook: redact: "data." is not a field class or selector; want ` + classes},
		{"too deep", hook(`{"drop":["data.a.b.c.d.e.f.g.h.i"]}`), `sinks.ParseSinks: webhook: redact: "data.a.b.c.d.e.f.g.h.i" is not a field class or selector; want ` + classes},
		{"protected row_hash", hook(`{"drop":["row_hash"]}`), `sinks.ParseSinks: webhook: redact: "row_hash" cannot be redacted` + protected},
		{"protected seq", hook(`{"hash":["seq"]}`), `sinks.ParseSinks: webhook: redact: "seq" cannot be redacted` + protected},
		{"whole data", hook(`{"drop":["data"]}`), `sinks.ParseSinks: webhook: redact: "data" names the whole payload; name its keys (data.<key>) or a class`},
		{"twice", hook(`{"drop":["path","path"]}`), `sinks.ParseSinks: webhook: redact: "path" is listed twice`},
		{"empty", hook(`{}`), "sinks.ParseSinks: webhook: redact: empty"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseSinks([]byte(c.cfg))
			if err == nil || err.Error() != c.want {
				t.Fatalf("ParseSinks error = %v, want %q", err, c.want)
			}
			for _, secret := range []string{short, testSecret} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error echoes the secret: %v", err)
				}
			}
		})
	}
	// The acknowledged path refuses the same block at boot, with its own prefix.
	_, err := AcknowledgedWebhook([]byte(`{"webhook":{"url":"https://h.example.com/i","delivery":"acknowledged","redact":{"hash":["path"]}}}`))
	if want := "sinks.AcknowledgedWebhook: webhook: redact: hash needs redact_key at the top level of the sinks config"; err == nil || err.Error() != want {
		t.Errorf("AcknowledgedWebhook error = %v, want %q", err, want)
	}
	// A key with no hash rule is accepted, so the next key can be staged; a drop and a hash of one field is not a duplicate.
	if _, err := ParseSinks([]byte(hook(`{"drop":["path"],"hash":["path"]}`))); err != nil {
		t.Errorf("drop and hash of one field: %v", err)
	}
	if _, err := ParseSinks([]byte(`{` + testKeyDoc + `,"file":{"path":"` + filepath.Join(t.TempDir(), "a") + `","redact":{"drop":["path"]}}}`)); err != nil {
		t.Errorf("key with no hash rule: %v", err)
	}
}

func TestRedactConfig_UnknownKeyOnOTLPMetrics(t *testing.T) {
	_, err := ParseSinks([]byte(`{"otlp_metrics":{"endpoint":"https://o.example.com","redact":{"drop":["path"]}}}`))
	if err == nil || !strings.Contains(err.Error(), `unknown field "redact"`) {
		t.Fatalf("otlp_metrics with redact: %v, want an unknown field refusal", err)
	}
}

func TestRedact_NilIsIdentity(t *testing.T) {
	ev := testEvent("run.egress.edit", `{"subject":"owner@example.com","path":"/etc/passwd","host":"a.example.com"}`)
	got, changed := (*redactor)(nil).apply(ev)
	if changed || !bytes.Equal(got.Data, ev.Data) || got.Actor != ev.Actor || got.Target != ev.Target || got.SourceIP != ev.SourceIP {
		t.Fatalf("nil redactor changed the event: %+v", got)
	}
	const golden = `{"id":"22222222-2222-2222-2222-222222222222","time":"2026-12-01T00:00:00Z","run_id":"` + testRunID + `","actor_type":"human",` +
		`"actor":"admin@example.com","action":"run.egress.edit","target":"example.org","outcome":"success","source_ip":"203.0.113.9",` +
		`"data":{"subject":"owner@example.com","path":"/etc/passwd","host":"a.example.com"},"prev_hash":"prev-hash","row_hash":"row-hash"}`
	w := export(t, "null", ev)
	if string(w.syslog) != golden {
		t.Errorf("syslog = %s\nwant   %s", w.syslog, golden)
	}
	for name, b := range map[string][]byte{"file": w.file, "webhook": w.webhook} {
		if string(b) != golden+"\n" {
			t.Errorf("%s = %s\nwant   %s", name, b, golden)
		}
	}
	if want := `{"id":"22222222-2222-2222-2222-222222222222",`; !bytes.HasPrefix(w.acked, []byte(want)) || !bytes.Contains(w.acked, []byte(`"seq":41}`+"\n")) ||
		!bytes.Contains(w.acked, []byte(`"actor":"admin@example.com"`)) || !bytes.Contains(w.acked, []byte(`"data":{"subject":"owner@example.com"`)) {
		t.Errorf("acked = %s", w.acked)
	}
	if !bytes.Contains(w.logs, []byte("admin@example.com")) || !bytes.Contains(w.spans, []byte(testRunID)) ||
		bytes.Contains(w.logs, []byte(redactedFieldsKey)) || bytes.Contains(w.spans, []byte(redactedFieldsKey)) {
		t.Errorf("otlp = %s %s", w.logs, w.spans)
	}
}

func TestRedact_HashMatchesCollectorHMAC(t *testing.T) {
	// HMAC-SHA256(key, "alice@example.com") under the Collector redaction processor's hmac-sha256, computed once.
	const want = "841240d2a5b6654b3ae21fc4499db7b7867077cdd67c3e16cef1f9843e27d1fa"
	ev := testEvent("x.y", `{"email":"alice@example.com"}`)
	got, changed := mustRedactor(t, nil, []string{"data.email"}).apply(ev)
	if !changed || dataMap(t, got)["email"] != want {
		t.Fatalf("data = %s, want email %s (bare lowercase hex, no prefix)", got.Data, want)
	}
}

func TestRedact_ValueShapes(t *testing.T) {
	ev := testEvent("x.y", `{"s":"x","n":12,"f":1.50,"b":true,"sa":["a","","b"],"ma":["a",1],"o":{"k":"v"},"nl":null,"e":"","ea":[],"html":"<a&b>"}`)
	r := mustRedactor(t, nil, []string{"data.s", "data.n", "data.f", "data.b", "data.sa", "data.ma", "data.o", "data.nl", "data.e", "data.ea", "data.html"})
	got, _ := r.apply(ev)
	d := dataMap(t, got)
	want := map[string]any{
		"s": hmacHex("x"), "n": hmacHex("12"), "f": hmacHex("1.50"), "b": hmacHex("true"),
		"sa": []any{hmacHex("a"), "", hmacHex("b")}, "ma": hmacHex(`["a",1]`), "o": hmacHex(`{"k":"v"}`),
		"nl": nil, "e": "", "ea": []any{}, "html": hmacHex("<a&b>"),
	}
	for k, w := range want {
		if fmt.Sprint(d[k]) != fmt.Sprint(w) {
			t.Errorf("%s = %v, want %v", k, d[k], w)
		}
	}
	if fields := redactedFields(t, got); slices.Contains(fields, "data.nl") || slices.Contains(fields, "data.e") || slices.Contains(fields, "data.ea") || !slices.Contains(fields, "data.sa") {
		t.Errorf("redacted_fields = %v: an untouched null, empty string or empty array must not be listed", fields)
	}
}

func TestRedact_DropBeatsHash(t *testing.T) {
	ev := testEvent("x.y", `{"a":"1","b":"2","path":"/p","subject":"s"}`)
	r := mustRedactor(t, []string{"data.a", "requester"}, []string{"data.a", "data.b", "requester", "path"})
	got, _ := r.apply(ev)
	d := dataMap(t, got)
	if _, has := d["a"]; has || d["b"] != hmacHex("2") || d["path"] != hmacHex("/p") {
		t.Errorf("data = %s: a dropped, b and path hashed", got.Data)
	}
	if _, has := d["subject"]; has || got.Actor != "" {
		t.Errorf("subject %v, actor %q: requester is dropped where drop and hash both name it", d["subject"], got.Actor)
	}
}

func TestRedact_DoesNotMutateCaller(t *testing.T) {
	dir := t.TempDir()
	pa, pb := filepath.Join(dir, "a.log"), filepath.Join(dir, "b.log")
	a, err := NewFileSink(FileConfig{Path: pa, redactor: mustRedactor(t, []string{"requester"}, nil)})
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewFileSink(FileConfig{Path: pb, redactor: mustRedactor(t, nil, []string{"path"})})
	if err != nil {
		t.Fatal(err)
	}
	f := NewFanout(a, b)
	ev := testEvent("run.egress.edit", `{"subject":"owner@example.com","path":"/etc/passwd"}`)
	data := bytes.Clone(ev.Data)
	for range 20 {
		if err := f.Emit(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(ev.Data, data) || ev.Actor != "admin@example.com" || ev.Target != "example.org" {
		t.Errorf("the caller's event changed: %+v", ev)
	}
	ga, _ := os.ReadFile(pa)
	gb, _ := os.ReadFile(pb)
	if bytes.Contains(ga, []byte("owner@example.com")) || bytes.Contains(ga, []byte("admin@example.com")) || !bytes.Contains(ga, []byte("/etc/passwd")) {
		t.Errorf("sink a (drop requester) = %s", ga)
	}
	if bytes.Contains(gb, []byte("/etc/passwd")) || !bytes.Contains(gb, []byte("owner@example.com")) || !bytes.Contains(gb, []byte(hmacHex("/etc/passwd"))) {
		t.Errorf("sink b (hash path) = %s", gb)
	}
}

func TestRedact_ChainFieldsPreservedPerSink(t *testing.T) {
	ev := testEvent("run.egress.edit", `{"subject":"owner@example.com","path":"/etc/passwd","argv":["ls"],"host":"a.example.com","address":"10.0.0.1"}`)
	all := `["path","requester","tool_arguments","hostname","client_address"]`
	for _, rules := range []string{`{"drop":` + all + `}`, `{"hash":` + all + `}`, "null"} {
		w := export(t, rules, ev)
		for name, b := range map[string][]byte{"syslog": w.syslog, "file": w.file, "webhook": w.webhook, "acked": w.acked} {
			var row map[string]any
			if err := json.Unmarshal(bytes.TrimSpace(b), &row); err != nil {
				t.Fatalf("%s %s: %v", rules, name, err)
			}
			if row["id"] != ev.ID.String() || row["prev_hash"] != "prev-hash" || row["row_hash"] != "row-hash" ||
				row["run_id"] != testRunID || row["action"] != "run.egress.edit" || row["outcome"] != "success" || row["actor_type"] != "human" {
				t.Errorf("%s with %s: protected fields changed: %s", name, rules, b)
			}
			if _, has := row["seq"]; has != (name == "acked") || (has && row["seq"] != float64(41)) {
				t.Errorf("%s with %s: seq = %v", name, rules, row["seq"])
			}
		}
		for name, b := range map[string][]byte{"otlp logs": w.logs, "otlp spans": w.spans} {
			for _, f := range []string{"prev_hash", "row_hash", `"seq"`, `"id"`} {
				if bytes.Contains(b, []byte(f)) {
					t.Errorf("%s with %s carries %s: %s", name, rules, f, b)
				}
			}
		}
	}
}

func TestRedact_MarkerListsConcretePaths(t *testing.T) {
	ev := testEvent("x.y", `{"after":{"spec":{"host":"h.example.com"}},"subject":"s","xs":[{"host":"a"},{"host":"b"}],"redacted_fields":["data.old"],"keep":1}`)
	got, changed := mustRedactor(t, nil, []string{"hostname", "requester"}).apply(ev)
	if !changed {
		t.Fatal("nothing changed")
	}
	want := []string{"actor", "data.after.spec.host", "data.old", "data.subject", "data.xs.host"}
	if fields := redactedFields(t, got); !slices.Equal(fields, want) {
		t.Errorf("redacted_fields = %v, want %v", fields, want)
	}
	if dataMap(t, got)["keep"] != float64(1) {
		t.Errorf("an unrelated key changed: %s", got.Data)
	}
	// No data and a changed column: the marker is the whole payload.
	bare := testEvent("x.y", "")
	bare.Data = nil
	got, _ = mustRedactor(t, []string{"source_ip"}, nil).apply(bare)
	if string(got.Data) != `{"redacted_fields":["source_ip"]}` || got.SourceIP != "" {
		t.Errorf("bare row = %q source_ip %q", got.Data, got.SourceIP)
	}
	// Nothing to change: the row is returned as it was, with no marker.
	same, changed := mustRedactor(t, []string{"data.absent"}, nil).apply(testEvent("x.y", `{"keep":1}`))
	if changed || string(same.Data) != `{"keep":1}` {
		t.Errorf("untouched row = %q changed=%v", same.Data, changed)
	}
}

func TestRedact_NonObjectData(t *testing.T) {
	for _, data := range []string{`["a"]`, `"str"`, `7`, `{bad`, `{"a":1} {"b":2}`, `{"a":1}}`, `{"a":1}]`, `{}]`, `{"a":1} x`} {
		got, changed := mustRedactor(t, []string{"path"}, nil).apply(testEvent("x.y", data))
		if !changed || string(got.Data) != `{"redacted_fields":["data"]}` {
			t.Errorf("data %s -> %s changed=%v", data, got.Data, changed)
		}
	}
	got, _ := mustRedactor(t, nil, []string{"actor"}).apply(testEvent("x.y", `["a"]`))
	if string(got.Data) != `{"redacted_fields":["actor","data"]}` {
		t.Errorf("data = %s", got.Data)
	}
}

func TestRedact_HostnameTargetOnlyOnHostActions(t *testing.T) {
	r := mustRedactor(t, nil, []string{"hostname"})
	for action, hashed := range map[string]bool{"egress.deny": true, "egress.allow": true, "egress.hold": true, "run.dns.query": true, "llm.scan.block": true,
		"run.create": false, "person.suspend": false} {
		got, _ := r.apply(testEvent(action, `{"name":"n.example.com"}`))
		if (got.Target == hmacHex("example.org")) != hashed || (!hashed && got.Target != "example.org") {
			t.Errorf("%s: target = %q, hashed want %v", action, got.Target, hashed)
		}
		if hostNameKey := dataMap(t, got)["name"] != "n.example.com"; hostNameKey != (action == "run.dns.query") {
			t.Errorf("%s: data.name changed = %v, want only on run.dns.query", action, hostNameKey)
		}
	}
}

func TestRedact_RequesterActorTypes(t *testing.T) {
	r := mustRedactor(t, nil, []string{"requester"})
	for typ, hashed := range map[types.ActorType]bool{types.ActorHuman: true, types.ActorService: true, types.ActorAgent: false, types.ActorSystem: false} {
		ev := testEvent("x.y", `{}`)
		ev.ActorType = typ
		got, _ := r.apply(ev)
		if (got.Actor != ev.Actor) != hashed || (hashed && got.Actor != hmacHex(ev.Actor)) {
			t.Errorf("%s actor = %q, hashed want %v", typ, got.Actor, hashed)
		}
	}
}

func TestRedact_RequesterSubjectNotActor(t *testing.T) {
	const admin, owner = "admin@example.com", "owner@example.com"
	ev := testEvent("run.egress.edit", `{"subject":"`+owner+`","before":{"subject":"`+owner+`"},"after":{"subject":"`+owner+`","hosts":["a.example.com"]}}`)
	drop := export(t, `{"drop":["requester"]}`, ev)
	for name, b := range drop.all() {
		if bytes.Contains(b, []byte(admin)) || bytes.Contains(b, []byte(owner)) {
			t.Errorf("%s with drop requester still names a person: %s", name, b)
		}
	}
	hash := export(t, `{"hash":["requester"]}`, ev)
	if hmacHex(admin) == hmacHex(owner) {
		t.Fatal("digests collide")
	}
	for name, b := range hash.all() {
		if bytes.Contains(b, []byte(admin)) || bytes.Contains(b, []byte(owner)) {
			t.Errorf("%s with hash requester: %s", name, b)
		}
		// A span carries no actor and OTLP no data: only the JSON sinks and the log record hold a person.
		if name != "otlp spans" && !bytes.Contains(b, []byte(hmacHex(admin))) {
			t.Errorf("%s with hash requester lacks the actor's digest: %s", name, b)
		}
		if name != "otlp spans" && name != "otlp logs" && !bytes.Contains(b, []byte(hmacHex(owner))) {
			t.Errorf("%s with hash requester lacks the owner's digest: %s", name, b)
		}
	}
	for _, c := range []struct{ action, data, target, clear string }{
		{"capability.grant.create", `{"subject":"grantee@example.com"}`, "grant-1", "grantee@example.com"},
		{"session.promote", `{"previous_holder":"holder@example.com"}`, "sess-1", "holder@example.com"},
		{"person.suspend", `{}`, "person@example.com", "person@example.com"},
	} {
		ev := testEvent(c.action, c.data)
		ev.Target = c.target
		for _, rules := range []string{`{"drop":["requester"]}`, `{"hash":["requester"]}`} {
			for name, b := range export(t, rules, ev).all() {
				if bytes.Contains(b, []byte(c.clear)) {
					t.Errorf("%s %s with %s: %s names %s", c.action, name, rules, b, c.clear)
				}
			}
		}
	}
}

type otlpBody struct {
	ResourceLogs []struct {
		ScopeLogs []struct {
			LogRecords []struct {
				Attributes []otlpAttr `json:"attributes"`
				TraceID    string     `json:"traceId"`
			} `json:"logRecords"`
		} `json:"scopeLogs"`
	} `json:"resourceLogs"`
	ResourceSpans []struct {
		ScopeSpans []struct {
			Spans []struct {
				Attributes []otlpAttr `json:"attributes"`
				TraceID    string     `json:"traceId"`
			} `json:"spans"`
		} `json:"scopeSpans"`
	} `json:"resourceSpans"`
}

func attrMap(as []otlpAttr) map[string]string {
	m := map[string]string{}
	for _, a := range as {
		m[a.Key] = a.Value.StringValue
	}
	return m
}

func TestRedact_OTLPProjection(t *testing.T) {
	ev := testEvent("egress.deny", `{"correlation_id":"build-42","path":"/etc/passwd","subject":"s@example.com"}`)
	parse := func(w wires) (logs, spans map[string]string, logTrace, spanTrace string) {
		var l, s otlpBody
		if err := json.Unmarshal(w.logs, &l); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(w.spans, &s); err != nil {
			t.Fatal(err)
		}
		lr, sp := l.ResourceLogs[0].ScopeLogs[0].LogRecords[0], s.ResourceSpans[0].ScopeSpans[0].Spans[0]
		return attrMap(lr.Attributes), attrMap(sp.Attributes), lr.TraceID, sp.TraceID
	}
	for name, b := range export(t, `{"hash":["requester","hostname"]}`, ev).all() {
		if strings.HasPrefix(name, "otlp") && (bytes.Contains(b, []byte(`"data"`)) || bytes.Contains(b, []byte(redactedFieldsKey))) {
			t.Errorf("%s carries data or a marker: %s", name, b)
		}
	}
	logs, spans, _, _ := parse(export(t, `{"hash":["requester","hostname"]}`, ev))
	if logs["wardyn.actor"] != hmacHex("admin@example.com") || logs["wardyn.target"] != hmacHex("example.org") || logs["wardyn.correlation_id"] != "build-42" {
		t.Errorf("log attributes = %v", logs)
	}
	if _, has := spans["wardyn.actor"]; has || len(spans) != 3 || spans["wardyn.run_id"] != testRunID || spans["wardyn.outcome"] != "success" || spans["wardyn.correlation_id"] != "build-42" {
		t.Errorf("span attributes = %v, want run_id, outcome and correlation_id only", spans)
	}
	kept := export(t, "null", ev)
	_, _, keptLogTrace, keptSpanTrace := parse(kept)
	logs, spans, logTrace, spanTrace := parse(export(t, `{"drop":["data.correlation_id"]}`, ev))
	if _, has := logs["wardyn.correlation_id"]; has {
		t.Errorf("log still has the correlation id: %v", logs)
	}
	if _, has := spans["wardyn.correlation_id"]; has || len(spans) != 2 {
		t.Errorf("span attributes = %v, want run_id and outcome", spans)
	}
	wantTrace := strings.ReplaceAll(testRunID, "-", "")
	if logTrace != wantTrace || spanTrace != wantTrace || keptLogTrace == wantTrace || keptSpanTrace != keptLogTrace {
		t.Errorf("trace ids = %s/%s (kept %s/%s), want the run id %s once the correlation id is dropped", logTrace, spanTrace, keptLogTrace, keptSpanTrace, wantTrace)
	}
}

// capture keeps what it is handed.
type capture struct {
	mu  sync.Mutex
	got []types.AuditEvent
}

func (*capture) Name() string { return "capture" }
func (c *capture) Emit(_ context.Context, ev types.AuditEvent) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.got = append(c.got, ev)
	return nil
}

func TestRedact_AfterCorrelationEnricher(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.log")
	file, err := NewFileSink(FileConfig{Path: path, redactor: mustRedactor(t, nil, []string{"data.correlation_id"})})
	if err != nil {
		t.Fatal(err)
	}
	plain := &capture{}
	f := NewFanout(file, plain)
	f.EnrichRuns(func(context.Context, uuid.UUID) (string, bool, error) { return "build-42", true, nil }, nil, nil)
	if err := f.Emit(context.Background(), testEvent("x.y", `{"k":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	if bytes.Contains(got, []byte("build-42")) || !bytes.Contains(got, []byte(`"data.correlation_id"`)) {
		t.Errorf("file = %s: the stamped correlation id must be redacted", got)
	}
	if len(plain.got) != 1 || !bytes.Contains(plain.got[0].Data, []byte("build-42")) {
		t.Errorf("the other sink must see the stamp: %+v", plain.got)
	}
}

func TestRedact_EverySinkTypeIsWired(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	emit := regexp.MustCompile(`(?s)func \(\w+ \*(\w+)\) Emit\(.*?\n}\n`)
	seen := map[string]bool{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, _ := os.ReadFile(f)
		for _, m := range emit.FindAllSubmatch(src, -1) {
			if name := string(m[1]); name != "Fanout" {
				seen[name] = true
				if !bytes.Contains(m[0], []byte(".redactor.apply(")) {
					t.Errorf("%s.Emit in %s never calls .redactor.apply", name, f)
				}
			}
		}
		if f == "acked.go" && !bytes.Contains(src, []byte("func encodeAckedBatch(rows []types.FederatedAuditEvent, r *redactor)")) {
			t.Error("encodeAckedBatch does not take a *redactor")
		}
	}
	for _, name := range []string{"SyslogSink", "FileSink", "WebhookSink", "OTLPSink"} {
		if !seen[name] {
			t.Errorf("no Emit found for %s: the scan is stale", name)
		}
	}
}

func TestRedact_ConfigDigest(t *testing.T) {
	digest := func(cfg string) string {
		t.Helper()
		red, _, err := Redactions([]byte(cfg))
		if err != nil {
			t.Fatal(err)
		}
		return red["file"].Digest
	}
	file := func(redact string) string { return `"file":{"path":"/x","redact":` + redact + `}` }
	key := func(id, secret string) string { return `"redact_key":{"id":"` + id + `","secret":"` + secret + `"}` }
	base := digest(`{` + key("k1", testSecret) + `,` + file(`{"drop":["path","actor"],"hash":["requester"]}`) + `}`)
	if len(base) != 12 || base == "none" {
		t.Fatalf("digest = %q, want 12 hex", base)
	}
	if got := digest(`{` + file(`{"hash":["requester"],"drop":["actor","path"]}`) + `,` + key("k1", testSecret) + `}`); got != base {
		t.Errorf("key order changed the digest: %s vs %s", got, base)
	}
	if got := digest(`{` + key("k1", strings.Repeat("z", 40)) + `,` + file(`{"drop":["path","actor"],"hash":["requester"]}`) + `}`); got != base {
		t.Errorf("the secret changed the digest: %s vs %s", got, base)
	}
	for _, other := range []string{
		`{` + key("k2", testSecret) + `,` + file(`{"drop":["path","actor"],"hash":["requester"]}`) + `}`,
		`{` + key("k1", testSecret) + `,` + file(`{"drop":["path"],"hash":["requester"]}`) + `}`,
	} {
		if digest(other) == base {
			t.Errorf("digest did not change for %s", other)
		}
	}
	red, keyID, err := Redactions([]byte(`{"file":{"path":"/x"},"syslog":{"network":"udp","addr":"127.0.0.1:9"}}`))
	if err != nil || keyID != "" || red["file"].Digest != "none" || red["syslog"].Digest != "none" || len(red) != 2 {
		t.Errorf("no redact block: %+v key %q err %v", red, keyID, err)
	}
}

func TestRedact_AckedBatchCarriesNoSalt(t *testing.T) {
	rows := []types.FederatedAuditEvent{{AuditEvent: testEvent("x.y", `{"path":"/p"}`), Seq: 3}}
	b, err := encodeAckedBatch(rows, mustRedactor(t, []string{"path"}, nil))
	if err != nil || bytes.Contains(b, []byte("hash_salt")) || bytes.Contains(b, []byte("/p")) || !bytes.Contains(b, []byte(`"seq":3`)) {
		t.Errorf("batch = %s err %v", b, err)
	}
	if string(rows[0].Data) != `{"path":"/p"}` {
		t.Errorf("encodeAckedBatch changed the caller's rows: %s", rows[0].Data)
	}
}

// TestRedact_DriveMountHomes: a drive's home can be the member's username (a sub or email_local home on a share,
// a home_override on a managed volume), and run.drive.mount carries it in the target, data.drive and data.object.
// None of the three may survive a requester drop or hash on any sink, OTLP included.
func TestRedact_DriveMountHomes(t *testing.T) {
	share := types.UserDrive{ID: uuid.New(), Name: "shared", Backend: types.DriveBackendHostPath, HostRoot: "/srv/drives", HomeTemplate: types.HomeTemplateEmailLocal}
	shareSub := share
	shareSub.HomeTemplate = types.HomeTemplateSub
	managed := types.UserDrive{ID: uuid.New(), Name: "scratch", Backend: types.DriveBackendDockerVolume}
	type mount struct{ name, home, object string }
	var mounts []mount
	for _, c := range []struct {
		name              string
		d                 types.UserDrive
		subject, override string
	}{
		{"share email_local", share, "Alice@Example.com", ""},
		{"share sub", shareSub, "alice", ""},
		{"managed override", managed, "ignored", "alice"},
	} {
		home, err := types.DriveHomeName(c.d, c.subject, c.override)
		if err != nil || home != "alice" {
			t.Fatalf("%s: home %q, %v; want the username", c.name, home, err)
		}
		// driveAuditTarget: a share's row names <drive>/<home>, a managed volume its object name.
		object := types.DriveObjectName(c.d, home)
		if c.d.Backend == types.DriveBackendHostPath {
			object = c.d.Name + "/" + home
		}
		mounts = append(mounts, mount{c.name, home, object})
	}
	for _, m := range mounts {
		ev := testEvent("run.drive.mount", `{"backend":"x","drive":"`+m.home+`","drive_id":"d1","enforcement":"none","mode":"rw","object":"`+m.object+`","target":"/mnt/drive"}`)
		ev.ActorType, ev.Actor, ev.Target = types.ActorSystem, "wardynd", m.object
		for name, b := range export(t, "null", ev).all() {
			if name != "otlp spans" && !bytes.Contains(b, []byte("alice")) {
				t.Fatalf("%s %s: the fixture carries no username to redact: %s", m.name, name, b)
			}
		}
		for _, rules := range []string{`{"drop":["requester"]}`, `{"hash":["requester"]}`} {
			for name, b := range export(t, rules, ev).all() {
				if bytes.Contains(bytes.ToLower(b), []byte("alice")) {
					t.Errorf("%s %s with %s still names the member: %s", m.name, name, rules, b)
				}
			}
		}
		got, _ := mustRedactor(t, nil, []string{"requester"}).apply(ev)
		d := dataMap(t, got)
		if got.Target != hmacHex(m.object) || d["drive"] != hmacHex(m.home) || d["object"] != hmacHex(m.object) || d["target"] != "/mnt/drive" {
			t.Errorf("%s: target %q data %s", m.name, got.Target, got.Data)
		}
	}
}

// TestRedact_LegacyEgressPending: a row written before the hold rename keeps its action, seq and hashes, and its
// host is redacted like a current hold's, on the plain sinks and through the acknowledged encoder.
func TestRedact_LegacyEgressPending(t *testing.T) {
	const host = "evil.example.org"
	ev := testEvent("egress.pending", `{"host":"`+host+`","reason":"first use"}`)
	ev.ActorType, ev.Actor, ev.Target = types.ActorAgent, "spiffe://wardyn/agent-run/x", host
	for _, rules := range []string{`{"drop":["hostname"]}`, `{"hash":["hostname"]}`} {
		w := export(t, rules, ev)
		for name, b := range w.all() {
			if bytes.Contains(b, []byte(host)) {
				t.Errorf("%s with %s still names the host: %s", name, rules, b)
			}
			if !bytes.Contains(b, []byte("egress.pending")) {
				t.Errorf("%s with %s lost the row's action: %s", name, rules, b)
			}
		}
		for name, b := range map[string][]byte{"syslog": w.syslog, "file": w.file, "webhook": w.webhook, "acked": w.acked} {
			var row map[string]any
			if err := json.Unmarshal(bytes.TrimSpace(b), &row); err != nil {
				t.Fatal(err)
			}
			if row["id"] != ev.ID.String() || row["prev_hash"] != "prev-hash" || row["row_hash"] != "row-hash" || row["action"] != "egress.pending" ||
				(name == "acked") != (row["seq"] == float64(41)) {
				t.Errorf("%s with %s changed the row's identity: %s", name, rules, b)
			}
			if strings.Contains(rules, "hash") && !bytes.Contains(b, []byte(hmacHex(host))) {
				t.Errorf("%s lacks the host's digest: %s", name, b)
			}
		}
	}
}

// TestRedact_ProducerBackedActions: the host-target and person-target sets cover what the producers emit, now
// and in history, not only what the doc's wildcard rows say.
func TestRedact_ProducerBackedActions(t *testing.T) {
	// The proxy's decision enum is the suffix of every egress.* row (decisionEvents, store_runner_spool).
	for _, d := range []egress.Decision{egress.Allow, egress.Deny, egress.Pending} {
		if a := "egress." + string(d); !hostTargetAction(a) {
			t.Errorf("%s is emitted with the host as its target but is not a host-target action", a)
		}
	}
	// The store's walls reader names every egress.* action a retained row can carry, the pre-0.8 egress.pending included.
	src, err := os.ReadFile("../../store/audit_walls.go")
	if err != nil {
		t.Fatal(err)
	}
	found := regexp.MustCompile(`"(egress\.[a-z]+)"`).FindAllSubmatch(src, -1)
	if len(found) < 3 {
		t.Fatalf("found %d egress.* literals in the store's walls reader; the scan is stale", len(found))
	}
	for _, m := range found {
		got, _ := mustRedactor(t, nil, []string{"hostname"}).apply(testEvent(string(m[1]), `{}`))
		if got.Target != hmacHex("example.org") {
			t.Errorf("%s: the host target stays in clear", m[1])
		}
	}
	for _, a := range append(audit.PersonTargetActions(), "run.drive.mount") {
		got, _ := mustRedactor(t, nil, []string{"requester"}).apply(testEvent(a, `{}`))
		if got.Target != hmacHex("example.org") {
			t.Errorf("%s: a person-capable target stays in clear", a)
		}
	}
}

// TestRedact_AuditExportFilter: an audit.export row keeps the filter the export was asked for, whose actor and target
// may name a person and whose target may be a host.
func TestRedact_AuditExportFilter(t *testing.T) {
	ev := testEvent("audit.export", `{"count":3,"filter":{"action":"ssh_key.delete","actor":"alice","target":"alice@corp.example"}}`)
	ev.ActorType, ev.Actor, ev.Target = types.ActorHuman, "bob", "events"
	for _, rules := range []string{`{"drop":["requester"]}`, `{"hash":["requester"]}`} {
		for name, b := range export(t, rules, ev).all() {
			if bytes.Contains(b, []byte("alice")) {
				t.Errorf("%s with %s still names the person: %s", name, rules, b)
			}
		}
	}
	got, _ := mustRedactor(t, nil, []string{"hostname"}).apply(ev)
	filter, _ := dataMap(t, got)["filter"].(map[string]any)
	if got.Target != "events" || filter["target"] != hmacHex("alice@corp.example") || filter["actor"] != "alice" {
		t.Errorf("hostname class: target %q data %s", got.Target, got.Data)
	}
}

// TestRedact_DeprovisionAlsoNamed: a suspension's person.deprovision row lists the other principals its form
// named (internal/api/scim_suspend.go auditSuspension). The row is built the way the producer builds it, with the
// Entra form of scim_pg_test.go, and every export drops the list or hashes each element.
func TestRedact_DeprovisionAlsoNamed(t *testing.T) {
	const first, second = "entra:tenant-1:object-leaver", "other-person@corp.example"
	alsoNamed := []string{first, second}
	data, err := json.Marshal(map[string]any{
		"kind": "suspend", "sessions_cut": 2, "tokens_revoked": 1, "keys_deleted": 0, "runs_killed": 1, "also_named": alsoNamed,
	})
	if err != nil {
		t.Fatal(err)
	}
	ev := testEvent("person.deprovision", string(data))
	ev.ActorType, ev.Actor, ev.Target = types.ActorService, "scim", "0b9d2f3e-0000-4000-8000-000000000001"
	for name, b := range export(t, "null", ev).all() {
		if !strings.HasPrefix(name, "otlp") && !bytes.Contains(b, []byte(first)) {
			t.Fatalf("%s: the fixture carries no surviving principal to redact: %s", name, b)
		}
	}
	for name, b := range export(t, `{"drop":["requester"]}`, ev).all() {
		for _, p := range alsoNamed {
			if bytes.Contains(b, []byte(p)) {
				t.Errorf("%s drop: still names %s: %s", name, p, b)
			}
		}
	}
	for name, b := range export(t, `{"hash":["requester"]}`, ev).all() {
		for _, p := range alsoNamed {
			if bytes.Contains(b, []byte(p)) {
				t.Errorf("%s hash: still names %s: %s", name, p, b)
			}
		}
	}
	got, changed := mustRedactor(t, nil, []string{"requester"}).apply(ev)
	if !changed {
		t.Fatal("the row was not redacted")
	}
	d := dataMap(t, got)
	if fmt.Sprint(d["also_named"]) != fmt.Sprint([]any{hmacHex(first), hmacHex(second)}) {
		t.Errorf("hash: also_named %v, want one HMAC per element", d["also_named"])
	}
	if d["sessions_cut"] != float64(2) || d["kind"] != "suspend" {
		t.Errorf("counts and kind changed: %v", d)
	}
	if !slices.Contains(redactedFields(t, got), "data.also_named") {
		t.Errorf("the marker does not name also_named: %s", got.Data)
	}
	got, _ = mustRedactor(t, []string{"requester"}, nil).apply(ev)
	if _, ok := dataMap(t, got)["also_named"]; ok {
		t.Errorf("drop: also_named is still on the row: %s", got.Data)
	}
	// Another action's also_named is not a principal list.
	for _, r := range []*redactor{mustRedactor(t, nil, []string{"requester"}), mustRedactor(t, []string{"requester"}, nil)} {
		if got, _ = r.apply(testEvent("run.create", `{"also_named":["x"]}`)); fmt.Sprint(dataMap(t, got)["also_named"]) != "[x]" {
			t.Errorf("run.create also_named changed: %s", got.Data)
		}
	}
}
