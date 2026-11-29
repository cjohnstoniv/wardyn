// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// AssistantTarget is what an assistant tool call reads: a kind (run, unit, template or change) and its id, or
// "new" for a run or template draft that has no id yet.
type AssistantTarget = types.AssistantTarget

// assistantCallBody is the POST /api/v1/assistant/tools/{name} body. It mirrors internal/api's
// assistantPersonToolCall.
type assistantCallBody struct {
	Purpose string          `json:"purpose"`
	Target  AssistantTarget `json:"target"`
	Args    json.RawMessage `json:"args,omitempty"`
}

// AssistantTools lists the assistant's read-only tools for a purpose, "compose" or "review" (empty is compose):
// each tool's name, description and input schema, as the server sent them. It answers a signed-in person, or an
// assistant token (kind "assistant"). GET /api/v1/assistant/tools.
func (c *Client) AssistantTools(ctx context.Context, purpose string) (json.RawMessage, error) {
	path := "/api/v1/assistant/tools"
	if purpose != "" {
		path += "?purpose=" + url.QueryEscape(purpose)
	}
	var out json.RawMessage
	err := c.do(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

// AssistantCall runs one assistant tool against a target, with no session and no model, and returns the tool's
// JSON answer as the server sent it. purpose is "compose" or "review"; args is the tool's own arguments (nil is
// none). The call reads the target as the signed-in person may read it, and writes nothing.
// POST /api/v1/assistant/tools/{name}.
func (c *Client) AssistantCall(ctx context.Context, name, purpose string, target AssistantTarget, args json.RawMessage) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.do(ctx, http.MethodPost, "/api/v1/assistant/tools/"+url.PathEscape(name), assistantCallBody{Purpose: purpose, Target: target, Args: args}, &out)
	return out, err
}
