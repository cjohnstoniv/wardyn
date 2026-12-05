// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit/sinks"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	valueMarker = "VALUEMARKER-7f3a"
	nameMarker  = "NAMEMARKER-91c2"
)

// otlpCfg is an otlp block for ParseSinks whose endpoint is endpoint and whose extra fields are extra (a JSON
// fragment, "" for none).
func otlpCfg(endpoint, extra string) string {
	if extra != "" {
		extra = "," + extra
	}
	return `{"otlp":{"endpoint":"` + endpoint + `","flush_interval":"20ms","batch_size":1` + extra + `}}`
}

// resourceCfg is otlpCfg with resource_attributes set to attrs, and service_name when name is not "".
func resourceCfg(endpoint, name string, attrs map[string]string) string {
	raw, _ := json.Marshal(attrs)
	extra := `"resource_attributes":` + string(raw)
	if name != "" {
		n, _ := json.Marshal(name)
		extra += `,"service_name":` + string(n)
	}
	return otlpCfg(endpoint, extra)
}

// bootOTLP builds the otlp sink from cfgJSON the way boot does, runs it, sends one run row and returns the bodies of
// the logs and traces requests the collector received ("" for a signal it did not get).
func bootOTLP(t *testing.T, rcv *otlpReceiver, cfgJSON string, ev types.AuditEvent) (logs, traces string) {
	t.Helper()
	got, err := sinks.ParseSinks([]byte(cfgJSON))
	if err != nil || len(got) != 1 {
		t.Fatalf("ParseSinks(%s) = %v, %v", cfgJSON, got, err)
	}
	sink := got[0].(*sinks.OTLPSink)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { sink.Run(ctx); close(done) }()
	if err := sink.Emit(ctx, ev); err != nil {
		t.Fatalf("Emit: %v", err)
	}
	want := 1
	if strings.Contains(cfgJSON, `"traces":true`) {
		want = 2
	}
	waitThenSettle(t, 60*time.Millisecond, func() bool { return rcv.count() >= want })
	cancel()
	<-done
	for i := 0; i < rcv.count(); i++ {
		switch r := rcv.get(i); r.path {
		case "/v1/logs":
			logs = string(r.body)
		case "/v1/traces":
			traces = string(r.body)
		}
	}
	return logs, traces
}

// resourceOf returns the resource attributes, in order, as key=value, and the scope name of the first resource
// block of a logs or traces request body.
func resourceOf(t *testing.T, body, rootKey, scopeKey string) (attrs []string, scope string) {
	t.Helper()
	type attr struct {
		Key   string `json:"key"`
		Value struct {
			StringValue string `json:"stringValue"`
		} `json:"value"`
	}
	var req map[string][]struct {
		Resource struct {
			Attributes []attr `json:"attributes"`
		} `json:"resource"`
	}
	// The scope list key differs by signal, so it is read from a second, generic decode.
	var generic map[string][]map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &req); err != nil || len(req[rootKey]) != 1 {
		t.Fatalf("request is not one %s block: %v: %s", rootKey, err, body)
	}
	if err := json.Unmarshal([]byte(body), &generic); err != nil {
		t.Fatal(err)
	}
	var scopes []struct {
		Scope struct {
			Name string `json:"name"`
		} `json:"scope"`
	}
	if err := json.Unmarshal(generic[rootKey][0][scopeKey], &scopes); err != nil || len(scopes) != 1 {
		t.Fatalf("not one %s: %v", scopeKey, err)
	}
	for _, a := range req[rootKey][0].Resource.Attributes {
		attrs = append(attrs, a.Key+"="+a.Value.StringValue)
	}
	return attrs, scopes[0].Scope.Name
}

func withSource(t *testing.T, v string) {
	t.Helper()
	orig := sinks.Source
	sinks.Source = v
	t.Cleanup(func() { sinks.Source = orig })
}

// Not t.Parallel(): sinks.Source is process-global.
func TestOTLPSink_DefaultResourceUnchanged(t *testing.T) {
	withSource(t, "")
	rcv := newOTLPReceiver(t, nil)
	logs, traces := bootOTLP(t, rcv, otlpCfg(rcv.srv.URL, `"traces":true`), goldenEvent())
	const want = `"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"wardynd"}}]}`
	for name, body := range map[string]string{"logs": logs, "traces": traces} {
		if !strings.Contains(body, want) {
			t.Errorf("%s request resource is not exactly service.name=wardynd: %s", name, body)
		}
	}
}

// Not t.Parallel(): sinks.Source is process-global.
func TestOTLPSink_ResourceFromConfigEndToEnd(t *testing.T) {
	withSource(t, "replica-a")
	rcv := newOTLPReceiver(t, nil)
	cfg := resourceCfg(rcv.srv.URL, "agents-staging", map[string]string{"z.key": "2", "deployment.environment.name": "staging"})
	cfg = strings.Replace(cfg, `"batch_size":1`, `"batch_size":1,"traces":true`, 1)
	logs, traces := bootOTLP(t, rcv, cfg, goldenEvent())
	want := []string{"service.name=agents-staging", "service.instance.id=replica-a", "deployment.environment.name=staging", "z.key=2"}
	for _, c := range []struct{ name, body, root, scope string }{
		{"logs", logs, "resourceLogs", "scopeLogs"}, {"traces", traces, "resourceSpans", "scopeSpans"},
	} {
		attrs, scope := resourceOf(t, c.body, c.root, c.scope)
		if strings.Join(attrs, ",") != strings.Join(want, ",") || scope != "wardynd" {
			t.Errorf("%s resource = %v scope %q, want %v scope wardynd", c.name, attrs, scope, want)
		}
	}
}

func TestOTLPConfig_ResourceRefusals(t *testing.T) {
	t.Parallel()
	const prefix = "sinks.ParseSinks: otlp: "
	long := func(n int) string { return strings.Repeat("a", n) }
	many := func(n int) map[string]string {
		m := map[string]string{}
		for i := 0; i < n; i++ {
			m[fmt.Sprintf("k%d", i)] = "v"
		}
		return m
	}
	const badKey = "is not a valid attribute key (letters, digits, '_' and '-' in '.'-separated segments, starting with a letter, at most 128 bytes)"
	tests := []struct {
		name  string
		svc   string
		attrs map[string]string
		want  string // "" accepted
	}{
		{"service_name 256 passes", long(256), nil, ""},
		{"service_name over 256", long(257), nil, "sinks.otlp: service_name is longer than 256 bytes"},
		{"service_name control", "a\u0007b", nil, "sinks.otlp: service_name must have no control characters"},
		{"32 entries pass", "", many(32), ""},
		{"33 entries", "", many(33), "sinks.otlp: resource_attributes has 33 entries; at most 32"},
		{"service.name", "", map[string]string{"service.name": "x"}, "sinks.otlp: resource_attributes cannot set service.name; set service_name instead"},
		{"Service.Name", "", map[string]string{"Service.Name": "x"}, "sinks.otlp: resource_attributes cannot set service.name; set service_name instead"},
		{"service.instance.id", "", map[string]string{"service.instance.id": "x"}, "sinks.otlp: resource_attributes cannot set service.instance.id; WARDYN_AUDIT_SOURCE sets it"},
		{"SERVICE.INSTANCE.ID", "", map[string]string{"SERVICE.INSTANCE.ID": "x"}, "sinks.otlp: resource_attributes cannot set service.instance.id; WARDYN_AUDIT_SOURCE sets it"},
		{"wardyn.run_id", "", map[string]string{"wardyn.run_id": "x"}, `sinks.otlp: resource_attributes key "wardyn.run_id" uses the wardyn. prefix, which is Wardyn's own`},
		{"Wardyn.Run_ID", "", map[string]string{"Wardyn.Run_ID": "x"}, `sinks.otlp: resource_attributes key "Wardyn.Run_ID" uses the wardyn. prefix, which is Wardyn's own`},
		{"key with space", "", map[string]string{"a b": "x"}, `sinks.otlp: resource_attributes key "a b" ` + badKey},
		{"key starts with digit", "", map[string]string{"1a": "x"}, `sinks.otlp: resource_attributes key "1a" ` + badKey},
		{"key empty segment", "", map[string]string{"a..b": "x"}, `sinks.otlp: resource_attributes key "a..b" ` + badKey},
		{"key 128 passes", "", map[string]string{long(128): "x"}, ""},
		{"key 129", "", map[string]string{long(129): "x"}, `sinks.otlp: resource_attributes key "` + long(129) + `" ` + badKey},
		{"empty value", "", map[string]string{"a": ""}, `sinks.otlp: resource_attributes "a" has an empty value`},
		{"value 256 passes", "", map[string]string{"a": long(256)}, ""},
		{"value 257", "", map[string]string{"a": long(257)}, `sinks.otlp: resource_attributes "a" value is longer than 256 bytes`},
		{"value control", "", map[string]string{"a": "x\u0007y"}, `sinks.otlp: resource_attributes "a" value must have no control characters`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := sinks.ParseSinks([]byte(resourceCfg("http://127.0.0.1:1", tt.svc, tt.attrs)))
			switch {
			case tt.want == "" && err != nil:
				t.Fatalf("want accepted, got %v", err)
			case tt.want != "" && err == nil:
				t.Fatalf("want %q, got no error", tt.want)
			case tt.want != "" && !strings.Contains(err.Error(), prefix+tt.want):
				t.Fatalf("error %q does not contain %q", err, prefix+tt.want)
			}
		})
	}
}

func TestOTLPConfig_ResourceErrorsCarryNoValue(t *testing.T) {
	t.Parallel()
	cfgs := map[string]string{
		"control in value":    resourceCfg("http://127.0.0.1:1", nameMarker, map[string]string{"a": valueMarker + "\u0007"}),
		"empty value":         resourceCfg("http://127.0.0.1:1", nameMarker+"\u0007", map[string]string{"a": ""}),
		"long value":          resourceCfg("http://127.0.0.1:1", nameMarker, map[string]string{"a": valueMarker + strings.Repeat("a", 300)}),
		"reserved key":        resourceCfg("http://127.0.0.1:1", nameMarker, map[string]string{"service.name": valueMarker}),
		"wardyn key":          resourceCfg("http://127.0.0.1:1", nameMarker, map[string]string{"wardyn.x": valueMarker}),
		"bad key":             resourceCfg("http://127.0.0.1:1", nameMarker, map[string]string{"a b": valueMarker}),
		"long service_name":   resourceCfg("http://127.0.0.1:1", nameMarker+strings.Repeat("a", 300), map[string]string{"a": valueMarker}),
		"number":              otlpCfg("http://127.0.0.1:1", `"service_name":"`+nameMarker+`","resource_attributes":{"a":123456}`),
		"bool":                otlpCfg("http://127.0.0.1:1", `"service_name":"`+nameMarker+`","resource_attributes":{"a":true}`),
		"array":               otlpCfg("http://127.0.0.1:1", `"service_name":"`+nameMarker+`","resource_attributes":{"a":["`+valueMarker+`"]}`),
		"string not object":   otlpCfg("http://127.0.0.1:1", `"service_name":"`+nameMarker+`","resource_attributes":"`+valueMarker+`"`),
		"null (empty value)":  otlpCfg("http://127.0.0.1:1", `"service_name":"`+nameMarker+`","resource_attributes":{"a":null}`),
		"number service_name": otlpCfg("http://127.0.0.1:1", `"service_name":123456,"resource_attributes":{"a":"`+valueMarker+`"}`),
	}
	for name, cfg := range cfgs {
		_, err := sinks.ParseSinks([]byte(cfg))
		if err == nil {
			t.Errorf("%s: booted, want a refusal", name)
			continue
		}
		if strings.Contains(err.Error(), valueMarker) || strings.Contains(err.Error(), nameMarker) {
			t.Errorf("%s: the error carries a configured value: %v", name, err)
		}
	}
	for _, name := range []string{"number", "bool", "array", "string not object"} {
		_, err := sinks.ParseSinks([]byte(cfgs[name]))
		if err == nil || !strings.Contains(err.Error(), "resource_attributes") {
			t.Errorf("%s: error %v does not name resource_attributes", name, err)
		}
	}
}

// Not t.Parallel(): sinks.Source is process-global.
func TestOTLPConfig_ReservedKeysNeverReachTheWire(t *testing.T) {
	withSource(t, "replica-a")
	rcv := newOTLPReceiver(t, nil)
	cfg := resourceCfg(rcv.srv.URL, "", map[string]string{"wardyn.run_id": "x", "deployment.environment.name": "staging"})
	if got, err := sinks.ParseSinks([]byte(cfg)); err == nil || len(got) != 0 {
		t.Fatalf("a wardyn.* key built a sink: %v, %v", got, err)
	}
	if rcv.count() != 0 {
		t.Fatalf("%d requests for a refused config", rcv.count())
	}
	ok := strings.Replace(resourceCfg(rcv.srv.URL, "agents-staging", map[string]string{"deployment.environment.name": "staging"}), `"batch_size":1`, `"batch_size":1,"traces":true`, 1)
	logs, traces := bootOTLP(t, rcv, ok, goldenEvent())
	for name, c := range map[string][3]string{"logs": {logs, "resourceLogs", "scopeLogs"}, "traces": {traces, "resourceSpans", "scopeSpans"}} {
		attrs, _ := resourceOf(t, c[0], c[1], c[2])
		for _, a := range attrs {
			if strings.HasPrefix(strings.ToLower(a), "wardyn.") {
				t.Errorf("%s resource carries %s", name, a)
			}
		}
	}
}

func TestOTLPResource_ForTheBootRow(t *testing.T) {
	t.Parallel()
	for name, cfg := range map[string]string{
		"blank":             "  ",
		"no otlp block":     `{"file":{"path":"/tmp/x"}}`,
		"neither field":     `{"otlp":{"endpoint":"http://o"}}`,
		"empty map":         `{"otlp":{"endpoint":"http://o","resource_attributes":{}}}`,
		"empty service":     `{"otlp":{"endpoint":"http://o","service_name":""}}`,
		"empty object":      `{}`,
		"only otlp_metrics": `{"otlp_metrics":{"endpoint":"http://o"}}`,
	} {
		if _, _, set, err := sinks.OTLPResource([]byte(cfg)); set || err != nil {
			t.Errorf("%s: set=%v err=%v, want false, nil", name, set, err)
		}
	}
	name, attrs, set, err := sinks.OTLPResource([]byte(`{"otlp":{"endpoint":"http://o","resource_attributes":{"a.b":"c"}}}`))
	if err != nil || !set || name != "wardynd" || len(attrs) != 1 || attrs["a.b"] != "c" {
		t.Fatalf("attrs only: %q %v %v %v", name, attrs, set, err)
	}
	attrs["a.b"] = "changed" // a copy: a second read is unaffected
	if _, again, _, _ := sinks.OTLPResource([]byte(`{"otlp":{"endpoint":"http://o","resource_attributes":{"a.b":"c"}}}`)); again["a.b"] != "c" {
		t.Error("the returned map is shared")
	}
	name, attrs, set, err = sinks.OTLPResource([]byte(`{"otlp":{"endpoint":"http://o","service_name":"agents"}}`))
	if err != nil || !set || name != "agents" || len(attrs) != 0 {
		t.Fatalf("name only: %q %v %v %v", name, attrs, set, err)
	}
	if _, _, _, err := sinks.OTLPResource([]byte(`{"otlp":`)); err == nil {
		t.Error("broken JSON: no error")
	}
}

func TestOTLPSink_SampledFlag(t *testing.T) {
	flagsOf := func(recs []map[string]any) []any {
		var out []any
		for _, r := range recs {
			out = append(out, r["flags"])
		}
		return out
	}
	sampled := func(name string, x exported, wantSpans int) {
		t.Helper()
		if len(x.spans) != wantSpans || len(x.logs) != wantSpans {
			t.Fatalf("%s: %d spans, %d logs, want %d each", name, len(x.spans), len(x.logs), wantSpans)
		}
		for _, f := range append(flagsOf(x.spans), flagsOf(x.logs)...) {
			if f != float64(1) {
				t.Errorf("%s: flags = %v, want 1 on every span and log record", name, f)
			}
		}
	}
	const tp00 = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-00"
	sampled("untraced", exportRows(t, nil, traceEvent("")), 1)
	sampled("traceparent 01", exportRows(t, nil, traceEvent(validTP)), 1)
	sampled("traceparent 00", exportRows(t, nil, traceEvent(tp00)), 1)
	sampled("traced", exportRows(t, traced, traceEv("run.exec", "success", map[string]any{})), 1)

	// A row with no run has a log record and neither ids nor a flag.
	noRun := traceEvent("")
	noRun.RunID = nil
	x := exportRows(t, nil, noRun)
	if len(x.spans) != 0 || len(x.logs) != 1 || strings.Contains(x.rawLogs, `"flags"`) || x.logs[0]["traceId"] != nil {
		t.Errorf("a row with no run: spans %d, logs %s", len(x.spans), x.rawLogs)
	}

	// A lookup that failed: the log record is kept with no ids and no flag, and there is no span.
	down := exportRows(t, func(f *sinks.Fanout) { f.EnrichTraces(lookupOf("", false, errors.New("store down"))) }, traceEv("run.exec", "success", map[string]any{}))
	if len(down.spans) != 0 || len(down.logs) != 1 || strings.Contains(down.rawLogs, `"flags"`) || down.logs[0]["traceId"] != nil {
		t.Errorf("trace_unavailable: spans %d, logs %s", len(down.spans), down.rawLogs)
	}

	// A link names the caller's context and carries no flags.
	link := exportRows(t, func(f *sinks.Fanout) { f.EnrichRuns(lookupCorr(validTP), nil, nil); traced(f) }, traceEv("run.trace.start", "success", map[string]any{}))
	if len(link.spans) != 1 {
		t.Fatalf("run span: %s", link.rawSpans)
	}
	links, _ := link.spans[0]["links"].([]any)
	if len(links) != 1 || links[0].(map[string]any)["flags"] != nil || link.spans[0]["flags"] != float64(1) {
		t.Errorf("link or span flags wrong: %s", link.rawSpans)
	}

	// A covered run: the run span links the caller's trace and span, and is not in the caller's trace.
	covered := exportRows(t, func(f *sinks.Fanout) {
		f.EnrichRuns(lookupCorr(validTP), nil, func(uuid.UUID) bool { return true })
		traced(f)
	}, traceEv("run.trace.start", "success", map[string]any{}))
	if len(covered.spans) != 1 {
		t.Fatalf("run span: %s", covered.rawSpans)
	}
	links, _ = covered.spans[0]["links"].([]any)
	if len(links) != 1 || links[0].(map[string]any)["traceId"] != tpTraceID || links[0].(map[string]any)["spanId"] != tpParent ||
		covered.spans[0]["traceId"] != minted {
		t.Errorf("a covered run's span does not link the caller from its own trace: %s", covered.rawSpans)
	}
	// An uncovered run gets no id, so no link: the run span's row is written once the run is covered.
	uncovered := exportRows(t, func(f *sinks.Fanout) {
		f.EnrichRuns(lookupCorr(validTP), nil, func(uuid.UUID) bool { return false })
		traced(f)
	}, traceEv("run.trace.start", "success", map[string]any{}))
	if len(uncovered.spans) != 1 || uncovered.spans[0]["links"] != nil {
		t.Errorf("an uncovered run's span: %s", uncovered.rawSpans)
	}

	// Traces off: no ids, no flag.
	rcv := newOTLPReceiver(t, nil)
	logs, _ := bootOTLP(t, rcv, otlpCfg(rcv.srv.URL, ""), traceEvent(validTP))
	if strings.Contains(logs, `"flags"`) || strings.Contains(logs, `"traceId"`) {
		t.Errorf("traces off: %s", logs)
	}
}

// refuses runs cfgJSON bytes through ParseSinks and returns the error, "" when it booted.
func refuses(cfg string) string {
	if _, err := sinks.ParseSinks([]byte(cfg)); err != nil {
		return err.Error()
	}
	return ""
}

func TestOTLPConfig_RawUTF8(t *testing.T) {
	t.Parallel()
	const (
		wantName = "sinks.ParseSinks: invalid JSON: sinks.otlp: service_name must be valid UTF-8 (an invalid byte or an unpaired surrogate escape was found)"
		wantRes  = "sinks.ParseSinks: invalid JSON: sinks.otlp: resource_attributes must be valid UTF-8 in every key and value (an invalid byte or an unpaired surrogate escape was found)"
	)
	bad := map[string]string{
		"raw 0xff":      "a\xffb",
		"high alone":    `a\ud800b`,
		"low alone":     `a\udc00b`,
		"high then x":   `a\ud800x`,
		"high then esc": `a\ud800A`,
		"upper hex":     `a\uDC00`,
	}
	for name, s := range bad {
		if got := refuses(otlpCfg("http://o", `"service_name":"`+s+`"`)); !strings.HasSuffix(got, strings.TrimPrefix(wantName, "sinks.ParseSinks: invalid JSON: ")) {
			t.Errorf("service_name %s: %q", name, got)
		}
		if got := refuses(otlpCfg("http://o", `"resource_attributes":{"k":"`+s+`"}`)); !strings.HasSuffix(got, strings.TrimPrefix(wantRes, "sinks.ParseSinks: invalid JSON: ")) {
			t.Errorf("value %s: %q", name, got)
		}
		if got := refuses(otlpCfg("http://o", `"resource_attributes":{"k`+s+`":"v"}`)); !strings.HasSuffix(got, strings.TrimPrefix(wantRes, "sinks.ParseSinks: invalid JSON: ")) {
			t.Errorf("key %s: %q", name, got)
		}
	}
	if got := refuses(otlpCfg("http://o", `"service_name":"a\ud800"`)); got != wantName {
		t.Errorf("exact service_name text: %q", got)
	}
	if got := refuses(otlpCfg("http://o", `"resource_attributes":{"k":"a\udc00"}`)); got != wantRes {
		t.Errorf("exact resource_attributes text: %q", got)
	}

	// A paired escape, an escaped backslash before u, and a written U+FFFD all boot.
	for name, cfg := range map[string]string{
		"raw fffd":        otlpCfg("http://o", "\"resource_attributes\":{\"k\":\"a\xef\xbf\xbd\"}"),
		"escaped fffd":    otlpCfg("http://o", `"resource_attributes":{"k":"a�"}`),
		"paired":          otlpCfg("http://o", `"resource_attributes":{"k":"a😀"}`),
		"backslash ud800": otlpCfg("http://o", `"resource_attributes":{"k":"a\\ud800"}`),
		"name raw fffd":   otlpCfg("http://o", "\"service_name\":\"a\xef\xbf\xbd\""),
	} {
		if got := refuses(cfg); got != "" {
			t.Errorf("%s: %q", name, got)
		}
	}
	if got := refuses(otlpCfg("http://o", `"resource_attributes":{"k":"a\u0007"}`)); !strings.Contains(got, `resource_attributes "k" value must have no control characters`) {
		t.Errorf("escaped control char: %q", got)
	}
	if got := refuses(otlpCfg("http://o", `"nope":1`)); !strings.Contains(got, `unknown field "nope"`) {
		t.Errorf("an unknown key inside the otlp block: %q", got)
	}
}

// Not t.Parallel(): sinks.Source is process-global.
func TestOTLPConfig_RawUTF8_ExportsUnchanged(t *testing.T) {
	withSource(t, "")
	for name, tc := range map[string]struct{ in, want string }{
		"raw fffd":     {"a\xef\xbf\xbd", "a�"},
		"escaped fffd": {`a�`, "a�"},
		"paired":       {`a😀`, "a\U0001F600"},
		"backslash":    {`a\\ud800`, `a\ud800`},
	} {
		rcv := newOTLPReceiver(t, nil)
		logs, _ := bootOTLP(t, rcv, otlpCfg(rcv.srv.URL, `"resource_attributes":{"k":"`+tc.in+`"}`), goldenEvent())
		attrs, _ := resourceOf(t, logs, "resourceLogs", "scopeLogs")
		if len(attrs) != 2 || attrs[1] != "k="+tc.want {
			t.Errorf("%s: exported %q, want %q", name, attrs, tc.want)
		}
	}
}

func TestOTLPConfig_RawUTF8_NoMerge(t *testing.T) {
	t.Parallel()
	a := refuses(otlpCfg("http://o", `"resource_attributes":{"k":"a\udc00"}`))
	b := refuses(otlpCfg("http://o", "\"resource_attributes\":{\"k\":\"a\xef\xbf\xbd\"}"))
	if a == "" || b != "" {
		t.Errorf("the unpaired escape booted (%q) or the written U+FFFD was refused (%q): two inputs could export one value", a, b)
	}
}

func TestOTLPConfig_DuplicateResourceFields(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ extra, want string }{
		"sibling attrs, bad value first": {`"resource_attributes":{"a":""},"resource_attributes":{"b":"ok"}`, "otlp sink: resource_attributes appears more than once"},
		"sibling attrs, bad raw first":   {`"resource_attributes":{"a":"x\ud800"},"resource_attributes":{"b":"ok"}`, "otlp sink: resource_attributes appears more than once"},
		"different case":                 {`"Resource_Attributes":{"a":"x"},"resource_attributes":{"b":"ok"}`, "otlp sink: resource_attributes appears more than once"},
		"duplicate service_name":         {`"service_name":"a","service_name":"b"`, "otlp sink: service_name appears more than once"},
		"service_name case":              {`"service_name":"a","SERVICE_NAME":"b"`, "otlp sink: service_name appears more than once"},
		"duplicate inner key":            {`"resource_attributes":{"a":"x","a":"y"}`, `otlp sink: resource_attributes key "a" appears more than once`},
	} {
		if got := refuses(otlpCfg("http://o", tc.extra)); !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q does not contain %q", name, got, tc.want)
		}
	}
	if got := refuses(otlpCfg("http://o", `"service_name":"a","resource_attributes":{"a":"x","b":"y"}`)); got != "" {
		t.Errorf("a single valid field was refused: %q", got)
	}
	if got := refuses(otlpCfg("http://o", `"resource_attributes":{"a":"x","A":"y"}`)); got != "" {
		t.Errorf("keys that differ in case are distinct map keys and boot: %q", got)
	}
}
