// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

const unparsedBrokeredTarget = llmAnthropicPrefix + "deployments/dep-7f3a9c/infer?api-key=sk-1"

// unparsedMeterProxy is a proxy whose sink mirrors rows into the returned buffer.
func unparsedMeterProxy() (*Proxy, *bytes.Buffer) {
	p := newProxy(Options{RunID: uuid.New()})
	buf := &bytes.Buffer{}
	p.sink = &decisionSink{out: buf, ch: make(chan queuedDecision, 64)}
	return p, buf
}

// A brokered POST to a path no parser reads is recorded at once as an uncounted call that keeps only its
// url.template: no id, no key, no query. The answer is not wrapped.
func TestUsageMeter_UnparsedBrokeredCallIsUncounted(t *testing.T) {
	p, buf := unparsedMeterProxy()
	r := withRouteShape(httptest.NewRequest(http.MethodPost, unparsedBrokeredTarget, nil), shapeAnthropic)
	r = r.WithContext(context.WithValue(r.Context(), chargedBodyKey{}, &chargedBody{buf: []byte(`{"model":"m-1"}`)}))
	body := io.NopCloser(strings.NewReader(`{"anything":true}`))
	resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: body}
	p.meterUsage(r, "gw.test", 443, "/deployments/dep-7f3a9c/infer", true, resp, "")
	if resp.Body != body {
		t.Fatal("the answer was wrapped; an unparsed call needs no tee")
	}
	rows := usageRows(t, buf)
	if len(rows) != 1 {
		t.Fatalf("%d usage rows, want 1: %s", len(rows), buf.String())
	}
	u := rows[0].Usage
	if u == nil || u.State != "uncounted" || u.Reason != "unknown_shape" || u.Vendor != "anthropic" || u.Model != "m-1" {
		t.Fatalf("usage = %+v", u)
	}
	if got, want := rows[0].Request.Path, "/wardyn/llm/anthropic/deployments/{id}/infer"; got != want {
		t.Fatalf("path = %q, want %q", got, want)
	}
	if log := buf.String(); strings.Contains(log, "sk-1") || strings.Contains(log, "dep-7f3a9c") {
		t.Fatalf("the log carries a key or an id: %s", log)
	}
	if got, _ := io.ReadAll(resp.Body); string(got) != `{"anything":true}` {
		t.Fatalf("relay = %q", got)
	}
}

// Off the brokered lane (a terminated vendor host with the agent's own credential) an unparsed call is not
// recorded: Wardyn did not broker it.
func TestUsageMeter_UnparsedCallOffTheBrokeredLaneIsNotRecorded(t *testing.T) {
	p, buf := unparsedMeterProxy()
	r := httptest.NewRequest(http.MethodPost, "https://gw.test/deployments/x/infer", nil)
	resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`))}
	p.meterUsage(r, "gw.test", 443, "/deployments/x/infer", false, resp, "")
	if n := len(usageRows(t, buf)); n != 0 {
		t.Fatalf("%d usage rows, want none", n)
	}
}

func TestUsageMeter_UnparsedCallVendorIsTheRoute(t *testing.T) {
	for _, tc := range []struct {
		name  string
		shape *errShape
		want  string
	}{
		{"anthropic route", ptr(shapeAnthropic), "anthropic"},
		{"openai route", ptr(shapeOpenAI), "openai"},
		{"plain host", nil, "other"},
	} {
		p, buf := unparsedMeterProxy()
		r := httptest.NewRequest(http.MethodPost, "https://gw.test/deployments/x/infer", nil)
		if tc.shape != nil {
			r = withRouteShape(r, *tc.shape)
		}
		resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`))}
		p.meterUsage(r, "gw.test", 443, "/deployments/x/infer", true, resp, "")
		rows := usageRows(t, buf)
		if len(rows) != 1 || rows[0].Usage.Vendor != tc.want {
			t.Errorf("%s: rows %+v, want vendor %q", tc.name, rows, tc.want)
		}
	}
}

func ptr[T any](v T) *T { return &v }

func TestUsageMeter_UnparsedNon2xxIsNotRecorded(t *testing.T) {
	p, buf := unparsedMeterProxy()
	r := httptest.NewRequest(http.MethodPost, "https://gw.test/deployments/x/infer", nil)
	resp := &http.Response{StatusCode: 404, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`))}
	p.meterUsage(r, "gw.test", 443, "/deployments/x/infer", true, resp, "")
	if n := len(usageRows(t, buf)); n != 0 {
		t.Fatalf("%d usage rows, want none", n)
	}
}

// remoteUsageProxy is a proxy behind a runner that replays usage rows and has credit for units records.
func remoteUsageProxy(t *testing.T, units int64) (*Proxy, *remoteSink) {
	t.Helper()
	rs, f := startedSink(t)
	p := newProxy(Options{RunID: rs.runID, Sink: &decisionSink{remote: rs}, AzureGates: azureGateCfgs(0)})
	c := f.next()
	if h := readFrame(t, c); h.T != FrameHello {
		t.Fatalf("hello = %+v", h)
	}
	writeFrame(t, c, SinkFrame{T: FrameAccept, Gen: 1, Usage: true})
	writeFrame(t, c, SinkFrame{T: FrameGrant, Gen: 1, Through: units, Bytes: 1 << 20})
	rs.mu.Lock()
	for rs.gen != 1 || rs.through != units {
		rs.cond.Wait()
	}
	rs.mu.Unlock()
	t.Cleanup(func() { _ = c.Close() })
	return p, rs
}

// Behind a runner that replays usage rows, a brokered unparsed POST reserves its usage row at admission, so
// meterUsage finds its ticket and the row is queued; with room for one record only it is refused, as a
// parsed call is.
func TestUsageMeter_UnparsedBrokeredCallReservesItsRow(t *testing.T) {
	p, rs := remoteUsageProxy(t, 2)
	r, release := p.admitSpoolHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, unparsedBrokeredTarget, strings.NewReader(`{}`)), "", 0)
	if r == nil {
		t.Fatal("refused with room for both rows")
	}
	defer release()
	if ticket, _ := r.Context().Value(usageTicketKey{}).(uuid.UUID); ticket == uuid.Nil {
		t.Fatal("admission reserved no usage row")
	}
	resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`))}
	p.meterUsage(r, anthropicHost, 443, "/deployments/dep-7f3a9c/infer", true, resp, "")
	if n := remoteUsageRows(t, rs); n != 1 {
		t.Fatalf("%d usage rows queued, want 1", n)
	}

	p, _ = remoteUsageProxy(t, 1)
	rec := httptest.NewRecorder()
	if r, _ := p.admitSpoolHTTP(rec, httptest.NewRequest(http.MethodPost, unparsedBrokeredTarget, strings.NewReader(`{}`)), "", 0); r != nil || rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("room for one record only: admitted=%v status %d, want refused 503", r != nil, rec.Code)
	}
}

// A call that cannot emit a usage row reserves none, so it is not refused for lack of room for one: with
// room for exactly one ordinary record each of these is admitted.
func TestUsageMeter_IneligibleCallIsNotRefusedForUsageRoom(t *testing.T) {
	for _, tc := range []struct {
		name, method, target, mitm string
		port                       int
	}{
		{"scan:mitm unparsed POST", http.MethodPost, "https://gw.test/deployments/x/infer", "gw.test", 443},
		{"brokered count_tokens", http.MethodPost, llmAnthropicPrefix + "v1/messages/count_tokens", "", 0},
		{"brokered GET", http.MethodGet, llmAnthropicPrefix + "v1/models", "", 0},
	} {
		p, _ := remoteUsageProxy(t, 1)
		rec := httptest.NewRecorder()
		r, release := p.admitSpoolHTTP(rec, httptest.NewRequest(tc.method, tc.target, strings.NewReader(`{}`)), tc.mitm, tc.port)
		if r == nil {
			t.Errorf("%s: refused with %d for lack of room for a usage row it could not emit", tc.name, rec.Code)
			continue
		}
		if ticket, _ := r.Context().Value(usageTicketKey{}).(uuid.UUID); ticket != uuid.Nil {
			t.Errorf("%s: reserved a usage row", tc.name)
		}
		release()
	}
}

// Admission and the answer ask usagePlan with the same call's inputs, computed two ways, and must get the
// same kind: a call reserves a usage row exactly when it can emit one.
func TestUsagePlan_AdmissionAgreesWithTheAnswer(t *testing.T) {
	p := newProxy(Options{RunID: uuid.New(), AzureGates: azureGateCfgs(0)})
	p.sink = &decisionSink{out: &bytes.Buffer{}, ch: make(chan queuedDecision, 8)}
	for _, tc := range []struct {
		name, method, target, mitm string
		mitmPort                   int
		host                       string // the forward's inputs
		port                       int
		path                       string
		brokered                   bool
		want                       usageKind
	}{
		{"brokered parsed", "POST", llmAnthropicPrefix + "v1/messages", "", 0, anthropicHost, 443, "/v1/messages", true, usageParsed},
		{"brokered unparsed", "POST", llmAnthropicPrefix + "deployments/x/infer", "", 0, anthropicHost, 443, "/deployments/x/infer", true, usageUnparsed},
		{"brokered openai unparsed", "POST", llmOpenAIPrefix + "deployments/x/infer", "", 0, openaiHost, 443, "/deployments/x/infer", true, usageUnparsed},
		{"brokered count_tokens", "POST", llmAnthropicPrefix + "v1/messages/count_tokens", "", 0, anthropicHost, 443, "/v1/messages/count_tokens", true, usageNone},
		{"brokered files in the middle", "POST", llmAnthropicPrefix + "v1/files/x/infer", "", 0, anthropicHost, 443, "/v1/files/x/infer", true, usageUnparsed},
		{"azure admitted pin", "POST", "https://" + azHost + "/openai/v1/responses/compact", azHost, 443, azHost, 443, "/openai/v1/responses/compact", true, usageUnparsed},
		{"azure admitted pin, parsed", "POST", "https://" + azHost + "/anthropic/v1/messages", azHost, 443, azHost, 443, "/anthropic/v1/messages", true, usageParsed},
		{"azure host, unpinned path", "POST", "https://" + azHost + "/other/infer", azHost, 443, azHost, 443, "/other/infer", false, usageNone},
		{"scan:mitm unparsed", "POST", "https://gw.test/deployments/x/infer", "gw.test", 443, "gw.test", 443, "/deployments/x/infer", false, usageNone},
		{"scan:mitm parsed", "POST", "https://gw.test/v1/messages", "gw.test", 443, "gw.test", 443, "/v1/messages", false, usageParsed},
		{"a GET", "GET", llmAnthropicPrefix + "deployments/x/infer", "", 0, anthropicHost, 443, "/deployments/x/infer", true, usageNone},
	} {
		r := httptest.NewRequest(tc.method, tc.target, nil)
		host, port, path, brokered := p.usageTargetAtAdmission(r, tc.mitm, tc.mitmPort)
		_, _, atAdmission := p.usagePlan(r, host, port, path, brokered)
		_, _, atAnswer := p.usagePlan(r, tc.host, tc.port, tc.path, tc.brokered)
		if atAdmission != tc.want || atAnswer != tc.want {
			t.Errorf("%s: admission %v, answer %v, want %v", tc.name, atAdmission, atAnswer, tc.want)
		}
	}
	p.meterOff = true
	r := httptest.NewRequest("POST", llmAnthropicPrefix+"deployments/x/infer", nil)
	if _, _, k := p.usagePlan(r, anthropicHost, 443, "/deployments/x/infer", true); k != usageNone {
		t.Errorf("meter off: kind %v", k)
	}
}

// A brokered route through an internal gateway with a path prefix is forwarded under that prefix; admission
// computes the same upstream path.
func TestUsageTargetAtAdmission_GatewayPrefix(t *testing.T) {
	p := newProxy(Options{RunID: uuid.New(), LLMUpstreams: map[string]string{anthropicHost: "https://gw.test:8443/inference"}})
	r := httptest.NewRequest("POST", llmAnthropicPrefix+"deployments/x/infer", nil)
	host, port, path, brokered := p.usageTargetAtAdmission(r, "", 0)
	if host != "gw.test" || port != 8443 || path != "/inference/deployments/x/infer" || !brokered {
		t.Fatalf("target = %q %d %q %v", host, port, path, brokered)
	}
}

// The exclusion reads the path as it is forwarded: a literal ? in a segment is a path byte, not the start of a
// query, whether the call is judged at admission (from the request's decoded path) or at the answer, and the
// stored template and the count agree with it. A real query beside it is never part of the path.
func TestUsagePlan_LiteralDelimiterInASegmentIsPathNotQuery(t *testing.T) {
	for _, tc := range []struct {
		name, target, decoded string
		want                  usageKind
		template              string
	}{
		{"a files route behind an escaped ? is still a file route", llmAnthropicPrefix + "deployments/a%3Fb/files?x=1", "/deployments/a?b/files", usageNone, ""},
		{"a segment that only starts with files is billable", llmAnthropicPrefix + "v1/files%3F/infer?x=1", "/v1/files?/infer", usageUnparsed, "/wardyn/llm/anthropic/v1/{id}/infer"},
		{"a # in a segment is a path byte too", llmAnthropicPrefix + "v1/files%23/infer?x=1", "/v1/files#/infer", usageUnparsed, "/wardyn/llm/anthropic/v1/{id}/infer"},
		{"the ordinary billable control", llmAnthropicPrefix + "deployments/dep/infer?x=1", "/deployments/dep/infer", usageUnparsed, "/wardyn/llm/anthropic/deployments/{id}/infer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, buf := unparsedMeterProxy()
			r := withRouteShape(httptest.NewRequest(http.MethodPost, tc.target, nil), shapeAnthropic)
			host, port, path, brokered := p.usageTargetAtAdmission(r, "", 0)
			if path != tc.decoded {
				t.Fatalf("admission path = %q, want %q", path, tc.decoded)
			}
			if _, _, atAdmission := p.usagePlan(r, host, port, path, brokered); atAdmission != tc.want {
				t.Errorf("admission kind = %v, want %v", atAdmission, tc.want)
			}
			resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`))}
			p.meterUsage(r, host, port, path, brokered, resp, "")
			rows := usageRows(t, buf)
			if tc.want == usageNone {
				if len(rows) != 0 {
					t.Fatalf("%d rows for a file route, want none: %s", len(rows), buf.String())
				}
				return
			}
			if len(rows) != 1 || rows[0].Request.Path != tc.template {
				t.Fatalf("rows = %d, template %q, want 1 row at %q: %s", len(rows), func() string {
					if len(rows) > 0 {
						return rows[0].Request.Path
					}
					return ""
				}(), tc.template, buf.String())
			}
		})
	}
}
