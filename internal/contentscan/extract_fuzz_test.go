// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package contentscan

import "testing"

// FuzzExtract: a request body is hostile input to every channel's extractor, so no body may panic one. Run as a
// test it runs the seeds only.
func FuzzExtract(f *testing.F) {
	channels := []Channel{ChannelAnthropicMessages, ChannelOpenAIChat, ChannelGeneric, ChannelMCP}
	for i := range channels {
		f.Add(uint8(i), []byte(`{"messages":[{"role":"user","content":"plain text"}]}`))
		f.Add(uint8(i), []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"a"},{"type":"image","source":{"type":"base64","data":"AAAA"}}]}],"system":"s"}`))
		f.Add(uint8(i), []byte(`{"jsonrpc":"2.0","method":"tools/call","params":{"arguments":{"a":[1,null,{"b":"c"}]}}}`))
		f.Add(uint8(i), []byte(`[`))
	}
	f.Add(uint8(0), []byte{})
	f.Fuzz(func(t *testing.T, ch uint8, body []byte) {
		_ = Extract(channels[int(ch)%len(channels)], body, func(Span) {})
	})
}
