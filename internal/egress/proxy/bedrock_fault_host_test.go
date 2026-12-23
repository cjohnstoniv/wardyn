// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"net/http"
	"testing"
)

const gatewayHost = "bedrock-gw.corp.example"

// awsAnswer is a response carrying AWS's own error headers, as a Bedrock endpoint sends them.
func awsAnswer(status int, class string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{
		"X-Amzn-Errortype": {class},
		"X-Amzn-Requestid": {"00000000-0000-4000-8000-000000000001"},
	}}
}

// A custom Bedrock endpoint the run's proxy was not told of, served under a base path, still gets
// the hint: the path ends in /model/<id>/<op> and the error is AWS-shaped.
func TestBedrockDataPlaneFault_UnrestrictedGatewayUnderABasePath(t *testing.T) {
	p, _ := newLocalRouteProxy(t, "http://cp.invalid", "RUNTOK", "127.0.0.1:1", &injector{}, nil)
	const path = "/bedrock/model/us.anthropic.claude-haiku-4-5/converse"
	for i, step := range []struct {
		resp *http.Response
		want string
	}{
		{awsAnswer(http.StatusForbidden, "AccessDeniedException"), "AccessDeniedException"},
		{&http.Response{StatusCode: http.StatusOK, Header: http.Header{}}, "recovered"},
		{&http.Response{StatusCode: http.StatusOK, Header: http.Header{}}, ""},
	} {
		if got := p.bedrockUpstreamFault(gatewayHost, path, step.resp); got != step.want {
			t.Errorf("step %d: upstream_fault = %q, want %q", i, got, step.want)
		}
	}
}

// A gateway the run's proxy knows (a restricted run) is judged with its base path cut: a path under
// another base is not its model call.
func TestBedrockDataPlaneFault_RoutedGatewayCutsItsBasePath(t *testing.T) {
	p, _ := newLocalRouteProxy(t, "http://cp.invalid", "RUNTOK", "127.0.0.1:1", &injector{}, nil)
	p.allowedModels = compileAllowedModels(&[]string{"m"}, map[string]string{gatewayHost: "/bedrock"})
	if got := p.bedrockUpstreamFault(gatewayHost, "/bedrock/model/m/converse", awsAnswer(http.StatusForbidden, "AccessDeniedException")); got != "AccessDeniedException" {
		t.Errorf("under the base: upstream_fault = %q, want AccessDeniedException", got)
	}
	if got := p.bedrockUpstreamFault(gatewayHost, "/other/model/m/converse", awsAnswer(http.StatusForbidden, "AccessDeniedException")); got != "" {
		t.Errorf("outside the base: upstream_fault = %q, want none", got)
	}
}

// An error from another service never sets the hint, and another host's answer never clears it.
func TestBedrockDataPlaneFault_AnotherServiceNeverSetsTheHint(t *testing.T) {
	p, _ := newLocalRouteProxy(t, "http://cp.invalid", "RUNTOK", "127.0.0.1:1", &injector{}, nil)
	const other = "catalogue.corp.example"
	if got := p.bedrockUpstreamFault(gatewayHost, "/bedrock/catalog/models", awsAnswer(http.StatusNotFound, "ResourceNotFoundException")); got != "" {
		t.Errorf("another path on the gateway: upstream_fault = %q, want none", got)
	}
	for _, status := range []int{http.StatusNotFound, http.StatusForbidden} {
		if got := p.bedrockUpstreamFault(other, "/model/m/converse", &http.Response{StatusCode: status, Header: http.Header{}}); got != "" {
			t.Errorf("%d with no AWS headers: upstream_fault = %q, want none", status, got)
		}
	}
	if got := p.bedrockUpstreamFault(faultBedrockHost, "/model/m/converse", awsAnswer(http.StatusForbidden, "AccessDeniedException")); got != "AccessDeniedException" {
		t.Fatalf("a Bedrock refusal: upstream_fault = %q, want AccessDeniedException", got)
	}
	if got := p.bedrockUpstreamFault(other, "/model/m/converse", &http.Response{StatusCode: http.StatusOK, Header: http.Header{}}); got != "" {
		t.Errorf("another host's 200: upstream_fault = %q, want none", got)
	}
	if got := p.bedrockUpstreamFault(faultBedrockHost, "/model/m/converse", &http.Response{StatusCode: http.StatusOK, Header: http.Header{}}); got != "recovered" {
		t.Errorf("the Bedrock host's own 200: upstream_fault = %q, want recovered", got)
	}
}

// A redirect from the gateway is handed back unfollowed and does not end the fault: only the 2xx answer
// that follows the refusal is the recovery.
func TestBedrockDataPlaneFault_RedirectKeepsTheFault(t *testing.T) {
	p, _ := newLocalRouteProxy(t, "http://cp.invalid", "RUNTOK", "127.0.0.1:1", &injector{}, nil)
	const path = "/bedrock/model/us.anthropic.claude-haiku-4-5/converse"
	for i, step := range []struct {
		resp *http.Response
		want string
	}{
		{awsAnswer(http.StatusForbidden, "AccessDeniedException"), "AccessDeniedException"},
		{&http.Response{StatusCode: http.StatusFound, Header: http.Header{}}, ""},
		{&http.Response{StatusCode: http.StatusOK, Header: http.Header{}}, "recovered"},
	} {
		if got := p.bedrockUpstreamFault(gatewayHost, path, step.resp); got != step.want {
			t.Errorf("step %d: upstream_fault = %q, want %q", i, got, step.want)
		}
	}
}
