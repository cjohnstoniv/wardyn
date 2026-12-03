// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package adoscope

import (
	"net/http"
	"testing"
)

// Azure DevOps reads the override from its exact name, in any case. A key that differs from it in punctuation
// may or may not be read as it, and the request is forwarded with the header unchanged, so such a request is
// refused rather than classified as the method it claims or as the one on the request line.
func TestClassifyPunctuatedMethodOverrideIsRefused(t *testing.T) {
	wiPath := "/acme/proj/_apis/wit/workitems/7" // a POST is work_write, a DELETE work_admin
	refs := "/acme/proj/_apis/git/repositories/r/refs"
	var cases []caseT
	for _, name := range []string{"X_HTTP_Method_Override", "X.HTTP.Method.Override", "X.http.method.override",
		"x~http~method~override", "X+HTTP+Method+Override"} {
		raised := adoReq(http.MethodPost, wiPath, `{"status":"active"}`)
		raised.Header = hdr(name, "DELETE")
		lowered := adoReq(http.MethodPost, wiPath, "")
		lowered.Header = hdr(name, "GET")
		// A POST to refs that moves main under a filter naming a run branch.
		moves := withQuery(adoReq(http.MethodPost, refs, `[{"name":"refs/heads/main","oldObjectId":"1","newObjectId":"2"}]`), "filter=heads/wardyn/run/x")
		moves.Header = hdr(name, "PATCH")
		cases = append(cases,
			caseT{name: name + " naming DELETE is refused", req: raised, wantErr: true},
			caseT{name: name + " naming GET is refused", req: lowered, wantErr: true},
			caseT{name: name + " on a POST to refs is refused", req: moves, wantErr: true},
		)
	}
	// The exact name, in any case, behaves as it always did, and a longer name is no override at all.
	exact := adoReq(http.MethodPost, wiPath, `{"status":"active"}`)
	exact.Header = hdr("x-http-method-override", "DELETE")
	plain := adoReq(http.MethodPost, wiPath, `{"status":"active"}`)
	plain.Header = hdr("X-HTTP-Method-Override-Hint", "DELETE")
	control := adoReq(http.MethodPost, wiPath, `{"status":"active"}`)
	cases = append(cases,
		caseT{name: "the exact name in lower case raises a POST", req: exact, want: CapWorkAdmin},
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
