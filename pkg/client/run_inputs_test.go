// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestUploadRunInput(t *testing.T) {
	id := uuid.New()
	var gotName, gotType, gotAuth string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/run-inputs" {
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			return
		}
		gotName, gotType, gotAuth = r.URL.Query().Get("name"), r.Header.Get("Content-Type"), r.Header.Get("Authorization")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(RunInput{ID: id, Name: gotName, Size: int64(len(gotBody))})
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t"}

	got, err := c.UploadRunInput(context.Background(), "history.json", strings.NewReader("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != id || got.Name != "history.json" || got.Size != 5 || gotName != "history.json" || string(gotBody) != "hello" {
		t.Errorf("got %+v name %q body %q", got, gotName, gotBody)
	}
	if gotType != "application/octet-stream" || gotAuth != "Bearer t" {
		t.Errorf("content type %q, authorization %q", gotType, gotAuth)
	}

	if _, err := c.UploadRunInput(context.Background(), "big", strings.NewReader(strings.Repeat("a", MaxRunInputBytes+1))); err == nil {
		t.Error("an input over the cap was sent")
	}
}

func TestCreateRunRequest_InputsJSON(t *testing.T) {
	id := uuid.New()
	b, err := json.Marshal(CreateRunRequest{Agent: "a", Task: "t", Inputs: []uuid.UUID{id}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"inputs":["`+id.String()+`"]`) {
		t.Errorf("inputs not on the wire: %s", b)
	}
	b, _ = json.Marshal(CreateRunRequest{Agent: "a"})
	if strings.Contains(string(b), "inputs") {
		t.Errorf("empty inputs sent: %s", b)
	}
}
