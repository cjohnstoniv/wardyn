// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The in-guest kernel sensor's route. The sensor (Tetragon and wardyn-tetragon-ingest in a Linux VM guest) posts
// its events here with the guest-sensor token; the proxy re-sends four fields of each to wardynd with the run
// token and its own proxy key, and watches for the sensor going quiet from outside the guest.
const (
	routeGuestSensor       = "/wardyn/v1/guest-sensor"
	ruleSourceGuestSensor  = "brokered:guest-sensor"
	maxGuestSensorBody     = 8 << 20 // the host sensor's batch ceiling (internal/api maxGroundtruthBatchBytes)
	maxGuestSensorEvents   = 1000
	guestSensorPingEvery   = 5 * time.Minute
	guestSensorSilentAfter = 90 * time.Second // three of the guest's 30 s heartbeats
	guestSensorStartGrace  = 5 * time.Minute  // the default VM boot timeout, the 20 s probe, and margin
	guestSensorWatchEvery  = 15 * time.Second
	guestSensorHoldEvery   = time.Minute // how often a proxy in hold mode asks whether the run is still paused
	headerGuestSensorProxy = "X-Wardyn-Guest-Sensor-Proxy"

	guestSensorEventsPath  = "/api/v1/internal/guest-sensor"
	guestSensorSilencePath = "/api/v1/internal/guest-sensor/silence"
	maxGuestSensorAnswer   = 4 << 10
	minGuestSensorKeyLen   = 32
)

// validateGuestSensor refuses one of the two guest-sensor secrets without the other, and either one that is short.
func (c *Config) validateGuestSensor() error {
	if (c.GuestSensorToken == "") != (c.GuestSensorProxyKey == "") {
		return errors.New("config: guest_sensor_token and guest_sensor_proxy_key go together")
	}
	for _, k := range []struct{ name, v string }{{"guest_sensor_token", c.GuestSensorToken}, {"guest_sensor_proxy_key", c.GuestSensorProxyKey}} {
		if k.v != "" && len(k.v) < minGuestSensorKeyLen {
			return fmt.Errorf("config: %s is shorter than %d bytes", k.name, minGuestSensorKeyLen)
		}
	}
	return nil
}

// guestSensorEventIn is one event as it is re-sent to wardynd: four fields, whatever else the guest sent.
type guestSensorEventIn struct {
	Action  string          `json:"action"`
	Outcome string          `json:"outcome"`
	Target  string          `json:"target"`
	Data    json.RawMessage `json:"data"`
}

type guestSensorForward struct {
	Events []guestSensorEventIn `json:"events"`
	Probe  bool                 `json:"probe,omitempty"`
}

type guestSensorSilenceIn struct {
	Since  time.Time `json:"since"`
	Reason string    `json:"reason"`
	Hold   bool      `json:"hold,omitempty"`
}

type guestSensorSilenceOut struct {
	Recorded bool   `json:"recorded"`
	State    string `json:"state,omitempty"`
}

type guestWatch int

const (
	watchStarting guestWatch = iota // nothing heard yet: the start grace applies
	watchRunning                    // a probe or ping was accepted: the heartbeat deadline applies
)

type guestSensorState int

const (
	gsWatching guestSensorState = iota
	gsHold                      // the run is paused: ask once a minute, never write
	gsSent                      // a notice was recorded; a ping clears it
	gsOver                      // the run ended cleanly: the watch is done
)

type guestNotice struct {
	since  time.Time
	reason string
}

// guestSensor is a Linux VM run's in-guest sensor, as the proxy sees it: the token it accepts, the key it presents
// to wardynd, and what it has heard. Nil on a proxy whose config carries no token.
type guestSensor struct {
	p        *Proxy
	tokenSum [sha256.Size]byte
	proxyKey string
	probe    string
	now      func() time.Time

	mu           sync.Mutex
	phase        guestWatch
	state        guestSensorState
	lastHeard    time.Time
	notice       *guestNotice
	gen          int // bumped when a ping clears a notice, so an answer to an older post is ignored
	lastHoldAsk  time.Time
	pingSent     bool
	lastPingSent time.Time
	pingAfter    bool // the next ping is the first after a notice: forward it at once
	probeMarked  bool
	pingPending  bool // a batch holding the first or a due ping is in flight: no other batch claims it
	probePending bool // a batch holding the probe is in flight
}

// newGuestSensor is the proxy's guest sensor, or nil when the config names none. Its clock starts now.
func newGuestSensor(p *Proxy, cfg *Config, maskKey uuid.UUID) *guestSensor {
	if cfg.GuestSensorToken == "" {
		return nil
	}
	// Both secrets are masked wherever the proxy writes a decision or a log line.
	procMaskFor(maskKey, []byte(cfg.GuestSensorToken))
	procMaskFor(maskKey, []byte(cfg.GuestSensorProxyKey))
	g := &guestSensor{
		p:        p,
		tokenSum: sha256.Sum256([]byte(cfg.GuestSensorToken)),
		proxyKey: cfg.GuestSensorProxyKey,
		probe:    groundtruth.GuestProbe(cfg.GuestSensorToken),
		now:      time.Now,
	}
	g.lastHeard = g.now()
	return g
}

// tokenOK compares the bearer's SHA-256 with the token's, in constant time.
func (g *guestSensor) tokenOK(r *http.Request) bool {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return false
	}
	sum := sha256.Sum256([]byte(tok))
	return subtle.ConstantTimeCompare(sum[:], g.tokenSum[:]) == 1
}

// header is a forward's headers: built fresh, so nothing the guest sent reaches wardynd.
func (g *guestSensor) header() http.Header {
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set(headerGuestSensorProxy, g.proxyKey)
	return h
}

// heardLocked counts a probe or ping as the sensor being alive: it moves the watch to running and clears any
// notice, in hold or sent, so a later silence is reported afresh.
func (g *guestSensor) heardLocked(now time.Time) {
	g.lastHeard, g.phase = now, watchRunning
	if g.notice != nil {
		g.pingAfter = true
		g.notice = nil
		g.gen++
	}
	if g.state != gsOver {
		g.state = gsWatching
	}
}

// handleGuestSensor takes one batch from the in-guest sensor.
func (p *Proxy) handleGuestSensor(w http.ResponseWriter, r *http.Request) {
	g := p.guest
	if g == nil {
		http.Error(w, "unknown brokered route", http.StatusNotFound)
		return
	}
	refuse := func(status int, msg string) {
		p.emitLocalDecision(r, egress.Deny, ruleSourceGuestSensor, nil)
		http.Error(w, msg, status)
	}
	switch {
	case r.Method != http.MethodPost:
		refuse(http.StatusMethodNotAllowed, "method not allowed")
		return
	case !g.tokenOK(r):
		refuse(http.StatusForbidden, "wardyn: not this run's guest sensor")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxGuestSensorBody+1))
	switch {
	case err != nil:
		refuse(http.StatusBadRequest, "read guest sensor body")
		return
	case len(body) > maxGuestSensorBody:
		refuse(http.StatusRequestEntityTooLarge, "guest sensor batch too large")
		return
	}
	var in struct {
		Events []guestSensorEventIn `json:"events"`
	}
	var tooMany *types.TooManyJSONRowsError
	switch err := types.DecodeOneJSONRows(bytes.NewReader(body), &in, false, "events", maxGuestSensorEvents); {
	case errors.As(err, &tooMany):
		refuse(http.StatusRequestEntityTooLarge, "guest sensor batch too large")
		return
	case err != nil:
		refuse(http.StatusBadRequest, "guest sensor batch invalid")
		return
	}
	// A batch wardynd would refuse for its actions is refused here, before anything counts it as heard.
	for _, e := range in.Events {
		if _, ok := groundtruth.GuestActionFor(e.Action); !ok {
			refuse(http.StatusBadRequest, "guest sensor batch invalid")
			return
		}
	}
	g.forwardBatch(w, r, in.Events)
}

// admit picks what to forward from a batch: every event but the pings, and a ping only when the first, five
// minutes after the last forwarded, or the first after a notice. A beat marks the sensor as heard when it arrives,
// forwarded or not: it was seen. The first or due ping and the probe are reserved while their batch is in flight,
// so two overlapping batches never both claim one; the reservation ends in accepted or released.
func (g *guestSensor) admit(events []guestSensorEventIn) (out []guestSensorEventIn, probe, ping, heldProbe bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	out = make([]guestSensorEventIn, 0, len(events))
	for _, e := range events {
		if e.Action == groundtruth.ActionSensorHeartbeat {
			g.heardLocked(now)
			// Chosen after heardLocked: it may have cleared a silence notice, and the first beat after one is due.
			if g.pingPending || !(!g.pingSent || g.pingAfter || now.Sub(g.lastPingSent) >= guestSensorPingEvery) {
				continue
			}
			ping, g.pingPending = true, true
		} else if !g.probeMarked && groundtruth.IsGuestProbe(e.Action, e.Data, g.probe) {
			if !probe && !g.probePending {
				probe, g.probePending = true, true
			} else if !probe {
				heldProbe = true // another batch holds the probe: this one's answer waits for that result
			}
		}
		out = append(out, e)
	}
	return out, probe, ping, heldProbe
}

// forwardBatch re-sends the admitted events to wardynd and passes its status and body back. An accepted batch
// emits no decision: the kernel rows are the record.
func (g *guestSensor) forwardBatch(w http.ResponseWriter, r *http.Request, events []guestSensorEventIn) {
	out, probe, ping, heldProbe := g.admit(events)
	if len(out) == 0 {
		writeGuestSensorAnswer(w, http.StatusAccepted, []byte(`{"accepted":0}`))
		return
	}
	b, err := json.Marshal(guestSensorForward{Events: out, Probe: probe})
	if err != nil {
		g.release(probe, ping)
		g.p.emitLocalDecision(r, egress.Deny, ruleSourceGuestSensor, nil)
		http.Error(w, "guest sensor forward failed", http.StatusBadGateway)
		return
	}
	resp, err := g.p.forwardToControlPlaneWith(r.Context(), http.MethodPost, guestSensorEventsPath, b, g.header())
	if err != nil {
		g.release(probe, ping)
		g.p.emitLocalDecision(r, egress.Deny, ruleSourceGuestSensor, nil)
		http.Error(w, "guest sensor forward failed", http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := readWholeAnswer(resp.Body)
	// Only a committed batch, 202 with every event counted, is a delivery. Any other 2xx is not one: the guest is
	// told the forward failed, so its probe is not marked delivered and the batch is sent again.
	committed := GuestBatchCommitted(resp.StatusCode, answer, len(out))
	if err != nil || (resp.StatusCode >= 300 && resp.StatusCode < 400) || (resp.StatusCode/100 == 2 && !committed) {
		g.release(probe, ping)
		g.p.emitLocalDecision(r, egress.Deny, ruleSourceGuestSensor, nil)
		http.Error(w, "guest sensor forward failed", http.StatusBadGateway)
		return
	}
	if !committed {
		g.release(probe, ping)
		g.p.emitLocalDecision(r, egress.Deny, ruleSourceGuestSensor, nil)
	} else if g.accepted(probe, ping); heldProbe && !g.awaitProbeResult(r.Context()) {
		// This batch carried a probe exec but not the probe flag: wardynd wrote its exec row, not the probe row. The
		// guest hears a delivery only when the batch that did carry the flag was committed.
		g.p.emitLocalDecision(r, egress.Deny, ruleSourceGuestSensor, nil)
		http.Error(w, "guest sensor forward failed", http.StatusBadGateway)
		return
	}
	writeGuestSensorAnswer(w, resp.StatusCode, answer)
}

// GuestBatchCommitted (exported so the conformance fake control plane is pinned to it) is whether wardynd's answer to a forward of sent events says all of them were written: 202
// with an accepted count equal to sent.
func GuestBatchCommitted(status int, body []byte, sent int) bool {
	var a struct {
		Accepted *int `json:"accepted"`
	}
	return status == http.StatusAccepted && json.Unmarshal(body, &a) == nil && a.Accepted != nil && *a.Accepted == sent
}

// accepted records a committed forward: the probe is marked once, and counts as heard.
func (g *guestSensor) accepted(probe, ping bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	g.pingPending = g.pingPending && !ping
	g.probePending = g.probePending && !probe
	if ping {
		g.pingSent, g.lastPingSent, g.pingAfter = true, now, false
	}
	if probe && !g.probeMarked {
		g.probeMarked = true
		g.heardLocked(now)
	}
}

// awaitProbeResult waits until no batch holds the probe, then reports whether the probe was committed. It gives up
// with false when ctx ends.
func (g *guestSensor) awaitProbeResult(ctx context.Context) bool {
	for {
		g.mu.Lock()
		pending, marked := g.probePending, g.probeMarked
		g.mu.Unlock()
		if !pending {
			return marked
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// release gives back what a forward that was not committed had reserved, so a later batch can claim it.
func (g *guestSensor) release(probe, ping bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pingPending = g.pingPending && !ping
	g.probePending = g.probePending && !probe
}

// writeGuestSensorAnswer passes wardynd's status and body, and nothing of its headers.
func writeGuestSensorAnswer(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// startWatch runs the silence watch until stop is called. It is armed from the proxy's own start, not from the
// first beat, so a sensor killed before it ever spoke is reported too.
func (g *guestSensor) startWatch(engine bool) (stop func()) {
	if g == nil || engine {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(guestSensorWatchEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				g.tick(ctx)
			}
		}
	}()
	return func() { cancel(); <-done }
}

// tick runs one watch step: at most one post to wardynd's silence door. Only a recorded notice latches.
func (g *guestSensor) tick(ctx context.Context) {
	g.mu.Lock()
	now := g.now()
	var post guestSensorSilenceIn
	switch g.state {
	case gsSent, gsOver:
		g.mu.Unlock()
		return
	case gsHold:
		if now.Sub(g.lastHoldAsk) < guestSensorHoldEvery {
			g.mu.Unlock()
			return
		}
		g.lastHoldAsk = now
		post = guestSensorSilenceIn{Since: g.notice.since, Reason: g.notice.reason, Hold: true}
	default:
		deadline, reason := guestSensorSilentAfter, "no_heartbeat"
		if g.phase == watchStarting {
			deadline, reason = guestSensorStartGrace, "never_heard"
		}
		if now.Sub(g.lastHeard) < deadline {
			g.mu.Unlock()
			return
		}
		if g.notice == nil {
			g.notice = &guestNotice{since: g.lastHeard, reason: reason}
		}
		post = guestSensorSilenceIn{Since: g.notice.since, Reason: g.notice.reason}
	}
	gen := g.gen
	g.mu.Unlock()

	out, ok := g.postSilence(ctx, post)
	g.mu.Lock()
	defer g.mu.Unlock()
	if !ok || g.gen != gen {
		return // nothing latches on a failed post, or on an answer to a notice a ping has cleared
	}
	switch {
	case out.Recorded:
		g.state = gsSent
	case out.State == "paused":
		g.state, g.lastHoldAsk = gsHold, g.now()
	case out.State == "over":
		g.state = gsOver
	case out.State == "live" && g.state == gsHold:
		// The run resumed: the heartbeat clock starts again now, and the notice keeps its first since.
		g.state, g.phase, g.lastHeard = gsWatching, watchRunning, g.now()
	}
}

// postSilence sends one notice and reads the answer. ok is false for anything that is not a well-formed 200 or 201.
func (g *guestSensor) postSilence(ctx context.Context, in guestSensorSilenceIn) (out guestSensorSilenceOut, ok bool) {
	b, err := json.Marshal(in)
	if err != nil {
		return out, false
	}
	resp, err := g.p.forwardToControlPlaneWith(ctx, http.MethodPost, guestSensorSilencePath, b, g.header())
	if err != nil {
		slog.Warn("wardyn-proxy: guest sensor silence notice not sent", "err", err)
		return out, false
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxGuestSensorAnswer))
	if err != nil || json.Unmarshal(raw, &out) != nil {
		return guestSensorSilenceOut{}, false
	}
	switch {
	case resp.StatusCode == http.StatusCreated && out.Recorded:
		return out, true
	case resp.StatusCode == http.StatusOK && !out.Recorded:
		return out, true
	}
	return guestSensorSilenceOut{}, false
}
