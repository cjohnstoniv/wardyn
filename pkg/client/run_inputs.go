// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"
)

// RunInput is an uploaded run input (POST /api/v1/run-inputs).
type RunInput struct {
	ID        uuid.UUID `json:"id"`
	Name      string    `json:"name"`
	Size      int64     `json:"size"`
	SHA256    string    `json:"sha256"`
	ExpiresAt time.Time `json:"expires_at"`
}

// MaxRunInputBytes is the most one run input may hold.
const MaxRunInputBytes = 8 << 20

// UploadRunInput uploads r (at most MaxRunInputBytes) as an input named name, for one run within the hour. An empty
// name is stored as "input".
func (c *Client) UploadRunInput(ctx context.Context, name string, r io.Reader) (RunInput, error) {
	var out RunInput
	data, err := io.ReadAll(io.LimitReader(r, MaxRunInputBytes+1))
	if err != nil {
		return out, fmt.Errorf("read input: %w", err)
	}
	if len(data) > MaxRunInputBytes {
		return out, fmt.Errorf("run input is over %d bytes", MaxRunInputBytes)
	}
	path := "/api/v1/run-inputs"
	if name != "" {
		path += "?name=" + url.QueryEscape(name)
	}
	req, err := c.newRequest(ctx, http.MethodPost, path, bytes.NewReader(data), false)
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return out, fmt.Errorf("http: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxPendingErrBody))
		return out, cappedAPIError(resp.StatusCode, raw)
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return out, fmt.Errorf("decode response: %w", err)
	}
	return out, nil
}

// DeleteRunInput deletes an input no run has used.
func (c *Client) DeleteRunInput(ctx context.Context, id uuid.UUID) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/run-inputs/"+id.String(), nil, nil)
}
