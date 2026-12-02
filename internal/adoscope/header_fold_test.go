// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package adoscope

import (
	"net/http"
	"testing"
)

// The override header is read ignoring punctuation and case: a server that reads "X.HTTP.Method.Override"
// as it acts on the override, so the gate classifies by it exactly as by the hyphen spelling.
func TestClassifyMethodOverrideIgnoresPunctuation(t *testing.T) {
	wiPath := "/acme/proj/_apis/wit/workitems/7" // a POST is work_write, a DELETE work_admin
	var cases []caseT
	for _, name := range []string{"X-HTTP-Method-Override", "X_HTTP_Method_Override", "X.HTTP.Method.Override",
		"x~http~method~override", "X+HTTP+Method+Override"} {
		raised := adoReq(http.MethodPost, wiPath, `{"status":"active"}`)
		raised.Header = hdr(name, "DELETE")
		lowered := adoReq(http.MethodPost, "/acme/proj/_apis/wit/workitems/$task", "")
		lowered.Header = hdr(name, "GET")
		twice := adoReq(http.MethodPost, wiPath, "")
		twice.Header = hdr(name, "PATCH", "X-HTTP-Method-Override", "DELETE")
		cases = append(cases,
			caseT{name: name + " raises a POST to the DELETE it names", req: raised, want: CapWorkAdmin},
			caseT{name: name + " lowering a POST is refused", req: lowered, wantErr: true},
			caseT{name: name + " beside the hyphen spelling is refused", req: twice, wantErr: true},
		)
	}
	// Headers that merely resemble it are no override.
	plain := adoReq(http.MethodPost, wiPath, `{"status":"active"}`)
	plain.Header = hdr("X-HTTP-Method-Override-Hint", "DELETE")
	control := adoReq(http.MethodPost, wiPath, `{"status":"active"}`)
	cases = append(cases,
		caseT{name: "a longer name is no override", req: plain, want: CapWorkWrite},
		caseT{name: "no override is the request line's method", req: control, want: CapWorkWrite})
	runCases(t, cases)
}

// A $batch operation's own header is held to the same rule.
func TestClassifyBatchOperationOverrideIgnoresPunctuation(t *testing.T) {
	var cases []caseT
	for _, name := range []string{"x-http-method-override", "X_HTTP_Method_Override", "X.Http.Method.Override", "x~http~method~override", "X+HTTP+Method+Override"} {
		cases = append(cases, caseT{name: name, wantErr: true, req: adoReq(http.MethodPost, "/acme/_apis/wit/$batch",
			`[{"method":"PATCH","uri":"/_apis/wit/workitems/1","headers":{"`+name+`":"DELETE"}}]`)})
	}
	cases = append(cases, caseT{name: "an unrelated operation header", want: "work_write", req: adoReq(http.MethodPost, "/acme/_apis/wit/$batch",
		`[{"method":"PATCH","uri":"/_apis/wit/workitems/1","headers":{"Content-Type":"application/json-patch+json"}}]`)})
	runCases(t, cases)
}
