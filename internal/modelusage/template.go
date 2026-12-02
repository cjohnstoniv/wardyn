// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package modelusage

import (
	"regexp"
	"slices"
	"strings"
)

// maxTemplateSegments bounds the segments URLTemplate keeps after the router prefix.
const maxTemplateSegments = 8

// routeWords is the closed vocabulary of public model-API route words URLTemplate keeps as written. A word is
// added by a code change with a test, never from a request, so a segment a sandbox chose survives only by
// being one of these.
var routeWords = []string{
	"anthropic", "openai", "api", "deployments", "models", "engines", "chat", "completions", "messages",
	"responses", "compact", "embeddings", "infer", "inference", "invoke", "predict", "generate", "invocations",
	"endpoints", "serving-endpoints", "rerank", "score",
}

var versionToken = regexp.MustCompile(`^v[0-9]{1,2}((alpha|beta)[0-9]{0,2})?$`)

// URLTemplate is path as an OpenTelemetry url.template: no query or fragment, the brokered route's own prefix and
// the closed routeWords vocabulary and version tokens kept, every other segment {id}, at most 8 after the prefix
// then {more}. A segment a request chose is never kept unless it is one of those words. Idempotent.
func URLTemplate(escapedPath string) string {
	segs := pathSegments(escapedPath)
	var out []string
	if len(segs) >= 3 && segs[0] == "wardyn" && segs[1] == "llm" && (segs[2] == "anthropic" || segs[2] == "openai") {
		out, segs = segs[:3:3], segs[3:]
	}
	more := len(segs) > maxTemplateSegments
	if more {
		segs = segs[:maxTemplateSegments]
	}
	for i, s := range segs {
		switch {
		case s == "{more}" && i == len(segs)-1 && !more:
			out = append(out, s)
		case s == "{id}", slices.Contains(routeWords, s), versionToken.MatchString(s):
			out = append(out, s)
		default:
			out = append(out, "{id}")
		}
	}
	if more {
		out = append(out, "{more}")
	}
	return "/" + strings.Join(out, "/")
}

// NotBilledPerCall reports a model route that is not one call's tokens, anchored at the path's end: a token
// count, a batch or a file.
func NotBilledPerCall(path string) bool {
	segs := pathSegments(path)
	n := len(segs)
	if n == 0 {
		return false
	}
	unbilled := func(s string) bool { return s == "batches" || s == "files" }
	last := segs[n-1]
	switch {
	case last == "count_tokens", last == "count-tokens", unbilled(last):
		return true
	case n >= 2 && unbilled(segs[n-2]):
		return true
	case n >= 3 && unbilled(segs[n-3]):
		return last == "cancel" || last == "results" || last == "content"
	}
	return false
}

// pathSegments cuts the query and fragment, then splits on "/" dropping empty segments. Segments are compared
// byte-exact by the callers: there is no case folding.
func pathSegments(path string) []string {
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	var segs []string
	for _, s := range strings.Split(path, "/") {
		if s != "" {
			segs = append(segs, s)
		}
	}
	return segs
}
