// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package modelusage

import (
	"math/rand"
	"slices"
	"strings"
	"testing"
)

var templateCases = []struct{ in, want string }{
	{"/wardyn/llm/anthropic/deployments/dep-7f3a9c/infer", "/wardyn/llm/anthropic/deployments/{id}/infer"},
	{"/wardyn/llm/anthropic/deployments/prod/infer?api-key=sk-123", "/wardyn/llm/anthropic/deployments/{id}/infer"},
	{"/wardyn/llm/anthropic/acme-payments-team/infer", "/wardyn/llm/anthropic/{id}/infer"},
	{"/wardyn/llm/anthropic/deployments/staging/infer", "/wardyn/llm/anthropic/deployments/{id}/infer"},
	{"/wardyn/llm/anthropic/deployments/secretword/infer", "/wardyn/llm/anthropic/deployments/{id}/infer"},
	{"/wardyn/llm/openai/foo/bar", "/wardyn/llm/openai/{id}/{id}"},
	{"/wardyn/llm/openai/foo/bar/baz", "/wardyn/llm/openai/{id}/{id}/{id}"},
	{"/wardyn/llm/openai/v1/chat/completions", "/wardyn/llm/openai/v1/chat/completions"},
	{"/inference/deployments/3f2a1b6c-1111/infer", "/inference/deployments/{id}/infer"},
	{"/t/sk-ant-api03-abc/infer", "/{id}/{id}/infer"},
	{"/openai/v1/responses/compact", "/openai/v1/responses/compact"},
	{"/wardyn/llm/anthropic/a/b/c/d/e/f/g/h/i/j", "/wardyn/llm/anthropic/{id}/{id}/{id}/{id}/{id}/{id}/{id}/{id}/{more}"},
	{"/wardyn/llm/anthropic/a/b/c/d/e/f/g/h/i", "/wardyn/llm/anthropic/{id}/{id}/{id}/{id}/{id}/{id}/{id}/{id}/{more}"},
	{"/wardyn/llm/anthropic/a/b/c/d/e/f/g/h", "/wardyn/llm/anthropic/{id}/{id}/{id}/{id}/{id}/{id}/{id}/{id}"},
	{"/WARDYN/llm/anthropic/x", "/{id}/{id}/anthropic/{id}"},
	{"", "/"},
	{"/", "/"},
	{"/wardyn/llm/anthropic", "/wardyn/llm/anthropic"},
	{"/{more}/x", "/{id}/{id}"},
	{"/x/{more}", "/{id}/{more}"},
	{"/v1/v1beta1/v2alpha/v123/v1gamma/V1", "/v1/v1beta1/v2alpha/{id}/{id}/{id}"},
	{"/a%2Fb/c:d/e@f/x#frag", "/{id}/{id}/{id}/{id}"},
	{"/deployments/x/infer/", "/deployments/{id}/infer"},
}

func TestURLTemplate(t *testing.T) {
	for _, c := range templateCases {
		if got := URLTemplate(c.in); got != c.want {
			t.Errorf("URLTemplate(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestURLTemplate_Idempotent(t *testing.T) {
	for _, c := range templateCases {
		once := URLTemplate(c.in)
		if twice := URLTemplate(once); twice != once {
			t.Errorf("URLTemplate(URLTemplate(%q)) = %q, want %q", c.in, twice, once)
		}
	}
}

func TestURLTemplate_OutputAlphabetIsClosed(t *testing.T) {
	closed := func(seg string) bool {
		return seg == "wardyn" || seg == "llm" || seg == "{id}" || seg == "{more}" ||
			slices.Contains(routeWords, seg) || versionToken.MatchString(seg)
	}
	check := func(in string) {
		t.Helper()
		for _, seg := range strings.Split(strings.TrimPrefix(URLTemplate(in), "/"), "/") {
			if seg != "" && !closed(seg) {
				t.Errorf("URLTemplate(%q) kept %q", in, seg)
			}
		}
	}
	for _, c := range templateCases {
		check(c.in)
	}
	rng := rand.New(rand.NewSource(7))
	alphabet := []string{"wardyn", "llm", "anthropic", "openai", "v1", "infer", "{id}", "{more}", "prod", "sk-ant-1", "a%2Fb", "x:y", "", "Z"}
	for range 1000 {
		var b strings.Builder
		for range rng.Intn(14) {
			b.WriteString("/" + alphabet[rng.Intn(len(alphabet))])
		}
		if rng.Intn(3) == 0 {
			b.WriteString("?k=v")
		}
		check(b.String())
	}
}

func TestNotBilledPerCall(t *testing.T) {
	for _, p := range []string{
		"/v1/messages/count_tokens", "/model/x/count-tokens", "/v1/messages/batches", "/v1/messages/batches/b1",
		"/v1/messages/batches/b1/results", "/v1/batches/abc/cancel", "/v1/files", "/v1/files/f1/content",
		"/v1/messages/count_tokens?x=1",
	} {
		if !NotBilledPerCall(p) {
			t.Errorf("NotBilledPerCall(%q) = false, want true", p)
		}
	}
	for _, p := range []string{
		"", "/", "/deployments/x/infer", "/v1/messages", "/v1/filesystem", "/v1/files/x/infer", "/files/a/b/c/infer",
		"/batches/x/y/predict",
	} {
		if NotBilledPerCall(p) {
			t.Errorf("NotBilledPerCall(%q) = true, want false", p)
		}
	}
}
