// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recording

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// Authorizer decides whether req's caller may read the recording whose cast
// key names runIDPrefix (the run id, up to an optional "~<suffix>" session
// marker; see CastKey). It is Handler's ONLY authorization check — route auth
// middleware proves SOME authenticated human/admin, not WHICH run's
// recordings they may read. False means not served. An authorizer may write its own refusal to w; when it
// writes nothing, Handler answers the same 404 an absent recording gets: no existence oracle for "not yours"
// vs "never recorded". With true it may return served, the read's receipt: Handler calls it once the
// recording has opened and before any of it is sent, and never for a refusal or a failed open. A receipt
// that answers an error was not put on record, and Handler then sends none of the recording (receiptFailedMsg).
type Authorizer func(w http.ResponseWriter, r *http.Request, runIDPrefix string) (allowed bool, served func() error)

// receiptFailedMsg is the 503 a replay gets when its receipt could not be put on record.
const receiptFailedMsg = "Wardyn could not record this replay in the audit log, so the recording was not sent. Try again in a minute."

// castHead is the first bytes of an asciicast: its header line's opening. The store keeps no declared format, so a
// body that does not start with it is served as plain text.
const castHead = `{"version"`

// opensLikeCast says whether head, the first bytes of a recording, opens an asciicast: castHead, and, when head holds
// the whole first line (all says it holds the whole recording), a version 2 header. A plain log can open with JSON
// that has a version of its own.
func opensLikeCast(head []byte, all bool) bool {
	if !bytes.HasPrefix(head, []byte(castHead)) {
		return false
	}
	line, _, ended := bytes.Cut(head, []byte{'\n'})
	var h CastHeader
	return !(ended || all) || (json.Unmarshal(line, &h) == nil && h.Version == 2)
}

// failingReader answers every read with err.
type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }

// refusal holds an authorizer's answer so Handler can tell one that answered from one that said nothing, and
// can write it to the client under a type it chose: a refusal is never served as HTML.
type refusal struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (r *refusal) Header() http.Header { return r.header }

func (r *refusal) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
}

func (r *refusal) Write(p []byte) (int, error) {
	r.WriteHeader(http.StatusOK)
	return r.body.Write(p)
}

func (r *refusal) wrote() bool { return r.status != 0 }

// writeTo sends the held answer: JSON stays JSON, anything else is plain text, both with nosniff, and
// Retry-After passes through.
func (r *refusal) writeTo(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if mt, _, _ := mime.ParseMediaType(r.header.Get("Content-Type")); mt == "application/json" {
		w.Header().Set("Content-Type", "application/json")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if ra := r.header.Get("Retry-After"); ra != "" {
		w.Header().Set("Retry-After", ra)
	}
	w.WriteHeader(r.status)
	_, _ = w.Write(r.body.Bytes())
}

// Handler returns an http.Handler serving GET /{runID}: a stored asciicast as an asciicast
// stream (Content-Type: application/x-asciicast), anything else as text/plain; mount it under
// /api/v1/runs/{id}/recording.
//
// The {runID} param is the CAST KEY: a bare run id (a batch run's cast) or a
// "<runID>~<suffix>" composite (an interactive attach session, or a future
// SSH session; see CastKey). SECURITY: this sub-route's {runID} is NOT the
// parent mount's {id} (the run this recording is fetched THROUGH) — the two
// are enforced equal (case-insensitive, on the run-id prefix) before
// authorize runs, so a caller can't request .../runs/A/recording/B to read
// run B's cast under an authorization scoped to run A. Both checks collapse
// to the same 404 (no existence oracle). Store errors produce 500, and a store with every read slot
// held (ErrReadBusy) a 503 with Retry-After. A bare run
// id is served joined across its tail-uploaded parts (OpenJoined).
//
// A key servableKey or canonicalRunID refuses gets that same 404 before
// authorize or the store is asked anything.
func Handler(store Store, authorize Authorizer) http.Handler {
	r := chi.NewRouter()
	r.Get("/{runID}", func(w http.ResponseWriter, req *http.Request) {
		key := chi.URLParam(req, "runID")
		outerID := chi.URLParam(req, "id")
		prefix, _, _ := strings.Cut(key, castSep)
		if !servableKey(key) || !canonicalRunID(prefix) || !strings.EqualFold(prefix, outerID) {
			http.Error(w, "recording not found", http.StatusNotFound)
			return
		}
		answer := &refusal{header: http.Header{}}
		allowed, served := authorize(answer, req, prefix)
		if !allowed && !answer.wrote() {
			http.Error(w, "recording not found", http.StatusNotFound)
			return
		}
		if answer.wrote() {
			if allowed {
				slog.ErrorContext(req.Context(), "recording: authorizer wrote and allowed", "run", prefix)
			}
			answer.writeTo(w)
			return
		}
		open := store.OpenCast
		if key == prefix {
			open = func(ctx context.Context, key string) (io.ReadCloser, error) { return OpenJoined(ctx, store, key) }
		}
		rc, err := open(req.Context(), key)
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrErased) {
			http.Error(w, "recording not found", http.StatusNotFound)
			return
		}
		if errors.Is(err, ErrReadBusy) {
			w.Header().Set("Retry-After", "5")
			http.Error(w, "too many recordings are being replayed; retry shortly", http.StatusServiceUnavailable)
			return
		}
		if err != nil {
			slog.ErrorContext(req.Context(), "recording: replay open failed", "run", prefix, "error", err)
			http.Error(w, "recording store error", http.StatusInternalServerError)
			return
		}
		defer rc.Close()
		// The first read and the type come before the receipt: a recording that cannot be read is refused with no
		// read put on record. The store keeps no declared format, so only a body that opens like an asciicast is
		// served as one.
		head, n := make([]byte, 4<<10), 0
		var rerr error
		for rerr == nil && n < len(head) && !bytes.Contains(head[:n], []byte{'\n'}) {
			var k int
			k, rerr = rc.Read(head[n:])
			n += k
		}
		head = head[:n]
		body := io.MultiReader(bytes.NewReader(head), rc)
		if rerr != nil { // the end, or a failure after these bytes, which cuts the transfer short; rc is not read again
			body = io.MultiReader(bytes.NewReader(head), failingReader{rerr})
		}
		if err := rerr; n < len(castHead) && err != nil && !errors.Is(err, io.EOF) {
			slog.ErrorContext(req.Context(), "recording: replay read failed at its start", "run", prefix, "error", err)
			http.Error(w, "recording store error", http.StatusInternalServerError)
			return
		}
		contentType := "text/plain; charset=utf-8"
		if opensLikeCast(head, errors.Is(rerr, io.EOF)) {
			contentType = "application/x-asciicast"
		}
		// The receipt goes on record before any header or byte, and only for a recording that opened and could be read.
		if served != nil {
			if err := served(); err != nil {
				slog.ErrorContext(req.Context(), "recording: replay receipt not recorded; nothing sent", "run", prefix, "error", err)
				w.Header().Set("Retry-After", "30")
				http.Error(w, receiptFailedMsg, http.StatusServiceUnavailable)
				return
			}
		}

		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		// Stream: ignore the copy error — client may disconnect mid-stream. A STORE read
		// error part-way would end the body short of its tail after a 200, and a short cast is
		// still a well-formed one; log it and abort the response so the client sees a failed transfer.
		var readErr error
		// The last write's deadline also covers the final flush; the server clears it before the next request.
		_, _ = io.Copy(&deadlineWriter{w: w, rc: http.NewResponseController(w)}, readerFunc(func(p []byte) (int, error) {
			n, err := body.Read(p)
			if err != nil && !errors.Is(err, io.EOF) {
				readErr = err
			}
			return n, err
		}))
		if readErr != nil {
			slog.ErrorContext(req.Context(), "recording: replay read failed part-way", "run", prefix, "error", readErr)
			panic(http.ErrAbortHandler)
		}
	})
	return r
}

// replayWriteTimeout bounds each write of a replay to its client. The server sets no write timeout, and an
// open cast holds one of the few read slots until the reader is closed, so a client that stops reading
// (a zero TCP window) would pin the slot, and its buffered payload, indefinitely. A write that outlasts
// the bound fails, the copy ends, and the deferred Close frees the slot.
var replayWriteTimeout = 30 * time.Second

// replayMinRate is the slowest a client may take a replay, in bytes per second, once replayWriteTimeout is
// used up: a client that keeps every write just inside its bound would otherwise hold a read slot for hours.
// A 64 MiB cast is held for 17 minutes at most.
var replayMinRate = 64 << 10

// deadlineWriter arms a fresh write deadline before every write: replayWriteTimeout, or less once the client
// has fallen behind replayMinRate. Only time spent in writes counts, not the store's reads. A writer that does
// not support deadlines (a recorder) is written to without one.
type deadlineWriter struct {
	w     io.Writer
	rc    *http.ResponseController
	sent  int64
	spent time.Duration
}

func (d *deadlineWriter) Write(p []byte) (int, error) {
	start := time.Now()
	earned := time.Duration(float64(d.sent) / float64(replayMinRate) * float64(time.Second))
	_ = d.rc.SetWriteDeadline(start.Add(min(replayWriteTimeout, replayWriteTimeout+earned-d.spent)))
	n, err := d.w.Write(p)
	d.sent, d.spent = d.sent+int64(n), d.spent+time.Since(start)
	return n, err
}

// servableKey reports whether key may be asked of the store at all. Handler
// checks it itself rather than leaning on the store's validKey: a store
// refusal is not a not-found, so it would reach the caller as a 500.
func servableKey(key string) bool {
	return validKey(key) == nil
}

// canonicalRunID reports whether prefix is a run id in its one canonical
// spelling. uuid.Parse also takes upper case, braces, "urn:uuid:" and bare
// hex, and the fs store takes a lock file named after each spelling it sees.
func canonicalRunID(prefix string) bool {
	id, err := uuid.Parse(prefix)
	return err == nil && id.String() == prefix
}

// readerFunc adapts a function to io.Reader.
type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }
