// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// streamServer answers GET /runs/{id}/output/stream with body as an event stream.
func streamServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

const streamEndComplete = "id: 1:6\nevent: end\ndata: {\"state\":\"COMPLETED\",\"cursor\":\"1:6\",\"complete\":true}\n\n"

func follow(t *testing.T, body string, raw bool, term bool) (stdout, stderr string, err error) {
	t.Helper()
	srv := streamServer(t, body)
	var out, errW bytes.Buffer
	old := writerIsTerminal
	writerIsTerminal = func(io.Writer) bool { return term }
	t.Cleanup(func() { writerIsTerminal = old })
	err = followRunOutput(context.Background(), &out, &errW, sdk.New(srv.URL, "tok"), uuid.New(), raw)
	return out.String(), errW.String(), err
}

func TestRunOutputFollow_EscapesOnTerminal(t *testing.T) {
	body := "id: 1:6\nevent: output\ndata: {\"offset\":0,\"text\":\"a\\u001b[31m\\n\"}\n\n" + streamEndComplete
	piped, _, err := follow(t, body, false, false)
	if err != nil || piped != "a\x1b[31m\n" {
		t.Fatalf("piped = %q, err %v, want the bytes as they are", piped, err)
	}
	tty, _, _ := follow(t, body, false, true)
	if tty != "a\\x1b[31m\n" {
		t.Fatalf("terminal = %q, want the escape written as \\x1b", tty)
	}
	rawTTY, _, _ := follow(t, body, true, true)
	if rawTTY != "a\x1b[31m\n" {
		t.Fatalf("terminal with --raw = %q, want the bytes unfiltered", rawTTY)
	}
}

func TestRunOutputFollow_GapNotes(t *testing.T) {
	body := "event: gap\ndata: {\"from\":0,\"to\":10,\"reason\":\"trimmed\"}\n\n" +
		"event: gap\ndata: {\"from\":20,\"to\":30,\"reason\":\"dropped\"}\n\n" +
		"event: gap\ndata: {\"from\":5,\"to\":5,\"reason\":\"restarted\"}\n\n" + streamEndComplete
	_, stderr, err := follow(t, body, false, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"output skipped: bytes 0-10 are no longer kept",
		"output lost: bytes 20-30 were not kept",
		"output restarted: the run's output was captured again (another server took it over, or it was revived)",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr %q lacks %q", stderr, want)
		}
	}
}

func TestRunOutputFollow_IncompleteEndNote(t *testing.T) {
	end := "id: 0:0\nevent: end\ndata: {\"state\":\"COMPLETED\",\"cursor\":\"0:0\",\"complete\":false}\n\n"
	_, stderr, err := follow(t, end, false, false)
	if err != nil || !strings.Contains(stderr, "the stream did not hold the run's whole final output; read it with: wardyn run output ") {
		t.Fatalf("stderr = %q, err %v, want the read-/output note", stderr, err)
	}
	_, stderr, _ = follow(t, streamEndComplete, false, false)
	if stderr != "" {
		t.Fatalf("a complete end wrote %q to stderr", stderr)
	}
}

func TestRunOutputFollow_RejectsTailAndJSON(t *testing.T) {
	srv := streamServer(t, streamEndComplete)
	for _, flag := range []string{"--tail=5", "--json"} {
		_, err := runOutputCLI(t, srv, io.Discard, "--follow", flag)
		if err == nil || !strings.Contains(err.Error(), "--follow takes neither --tail nor --json") {
			t.Errorf("--follow %s: err = %v, want the refusal", flag, err)
		}
	}
	if _, err := runOutputCLI(t, srv, io.Discard, "-f"); err != nil {
		t.Errorf("-f alone: %v", err)
	}
}
