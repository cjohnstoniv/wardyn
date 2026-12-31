// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/atomicfile"
	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The guest source runs inside a Linux VM guest, under the guest agent, beside a stock Tetragon. Every event it
// reads is the run's own, so it has no correlator and posts to the run's proxy, which relays to wardynd. The
// docker and k8s sources do not change.

const (
	// guestSource is the -source value for an in-guest sensor.
	guestSource = "guest"
	// guestEndpointPath is the only path the guest posts to: the run's proxy route.
	guestEndpointPath = "/wardyn/v1/guest-sensor"
	// guestOwnBinaries is where the guest image keeps the sensor's own binaries (guestagent.SensorDir). The agent
	// cannot run them, so an event from one run as root is the sensor's own noise, not the run's. A path alone is
	// not proof: a process in a mount namespace of its own can show one under it.
	guestOwnBinaries = "/usr/local/lib/wardyn-sensor/"
)

// checkGuestFlags refuses a guest start that carries a host setting: the endpoint must be the proxy's plain-http
// route, and no host-sensor token, blind-run list or namespace list may be set. Only the token file is read.
func checkGuestFlags(endpoint, token, blindRuns, k8sNamespaces string) error {
	if err := checkGuestEndpoint(endpoint); err != nil {
		return err
	}
	for _, f := range []struct{ name, v string }{
		{"-token / WARDYN_GROUNDTRUTH_TOKEN", token},
		{"WARDYN_GROUNDTRUTH_BLIND_RUNS", blindRuns},
		{"WARDYN_GROUNDTRUTH_K8S_NAMESPACES", k8sNamespaces},
	} {
		if strings.TrimSpace(f.v) != "" {
			return fmt.Errorf("%s is a host setting and is refused with -source guest", f.name)
		}
	}
	if strings.TrimSpace(os.Getenv("WARDYN_GROUNDTRUTH_TOKEN_FILE")) == "" {
		return errors.New("-source guest reads its token from WARDYN_GROUNDTRUTH_TOKEN_FILE, which is not set")
	}
	return nil
}

// checkGuestEndpoint accepts only http://<host>:<port>/wardyn/v1/guest-sensor, with no user info, query or fragment.
func checkGuestEndpoint(raw string) error {
	name := "-guest-endpoint / WARDYN_GROUNDTRUTH_GUEST_ENDPOINT"
	if raw == "" {
		return fmt.Errorf("%s is required with -source guest", name)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Hostname() == "" || u.Port() == "" ||
		u.Path != guestEndpointPath || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return fmt.Errorf("%s must be http://<host>:<port>%s with no user info, query or fragment", name, guestEndpointPath)
	}
	return nil
}

// guestClient posts to the run's proxy over plain http, with no proxy of its own, and never follows a redirect: a
// 3xx is a failed post, so the bearer never goes to another address.
func guestClient() *http.Client {
	return &http.Client{
		Timeout:       10 * time.Second,
		Transport:     &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// guestMapper drops the events of the sensor's own binaries run as root, uncounted, and maps the rest through inner.
type guestMapper struct{ inner mapLiner }

// guestEventUID is the uid Tetragon reports for an exec or kprobe event's process, nil when it reports none.
type guestEventUID struct {
	ProcessExec *struct {
		Process *struct {
			UID *uint32 `json:"uid"`
		} `json:"process"`
	} `json:"process_exec"`
	ProcessKprobe *struct {
		Process *struct {
			UID *uint32 `json:"uid"`
		} `json:"process"`
	} `json:"process_kprobe"`
}

// rootProcess is whether line's exec or kprobe process is reported as uid 0.
func rootProcess(line []byte) bool {
	var ev guestEventUID
	if json.Unmarshal(line, &ev) != nil {
		return false
	}
	var uid *uint32
	switch {
	case ev.ProcessExec != nil && ev.ProcessExec.Process != nil:
		uid = ev.ProcessExec.Process.UID
	case ev.ProcessKprobe != nil && ev.ProcessKprobe.Process != nil:
		uid = ev.ProcessKprobe.Process.UID
	}
	return uid != nil && *uid == 0
}

func (g guestMapper) MapLine(line []byte) (types.AuditEvent, bool) {
	var ev groundtruth.TetragonEvent
	if json.Unmarshal(line, &ev) == nil {
		var p *groundtruth.TetragonProcess
		switch {
		case ev.ProcessExec != nil:
			p = ev.ProcessExec.Process
		case ev.ProcessKprobe != nil:
			p = ev.ProcessKprobe.Process
		}
		if p != nil && strings.HasPrefix(p.Binary, guestOwnBinaries) && rootProcess(line) {
			return types.AuditEvent{}, false
		}
	}
	return g.inner.MapLine(line)
}

// guestReady writes the ready file once, when the control plane has answered 202 for a batch that held the start
// probe. A 202 for any other batch counts for nothing.
type guestReady struct {
	path, probe string
	mu          sync.Mutex
	seen        bool
}

// guestReadyRetry is the wait before a failed ready-file write is tried again.
const guestReadyRetry = time.Second

func (r *guestReady) accepted(batch []types.AuditEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen || !slices.ContainsFunc(batch, func(ev types.AuditEvent) bool {
		return groundtruth.IsGuestProbe(ev.Action, ev.Data, r.probe)
	}) {
		return
	}
	r.seen = true
	r.write()
}

// write retries by itself: the probe is not run again once the export holds it, so no later batch would.
func (r *guestReady) write() {
	if err := atomicfile.Write(r.path, nil, 0o600); err != nil {
		slog.Error("wardyn-tetragon-ingest: cannot write the ready file", slog.Any("err", err))
		time.AfterFunc(guestReadyRetry, r.write)
	}
}

// runGuest is run's guest source: it reads the token file once for the probe, posts to the run's proxy, maps every
// event as unmapped-allowed (wardynd sets the run), and tails the export from its start.
func runGuest(exportPath, endpoint, readyFile string, heartbeat, stats time.Duration, buffer, batch int, node string) error {
	tok, err := tokenFromEnv("")
	if err != nil {
		return fmt.Errorf("refusing to start: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	sink := newEventSinkWithSource(endpoint, func() (string, error) { return tokenFromEnv("") }, buffer, batch, 2*time.Second, guestClient())
	if readyFile != "" {
		sink.onAccepted = (&guestReady{path: readyFile, probe: groundtruth.GuestProbe(tok)}).accepted
	}
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), shutdownBudget)
		defer cancel()
		sink.close(shutCtx)
	}()
	mapper := &gatedMapper{inner: groundtruth.NewMapper(nil).WithNode(node), allowUnmapped: true}
	go func() {
		beat := func() {
			sink.emit(heartbeatFor(node, sink, mapper.droppedUnmappedCount()))
		}
		beat()
		every(ctx, heartbeat, beat)
	}()
	go every(ctx, stats, func() {
		slog.InfoContext(ctx, "wardyn-tetragon-ingest: stats", slog.Uint64("posted", sink.postedCount()), slog.Uint64("dropped", sink.droppedCount()))
	})
	slog.InfoContext(ctx, "wardyn-tetragon-ingest: tailing the guest export to the run's proxy", slog.String("export_path", exportPath), slog.String("endpoint", endpoint))
	tailExportFrom(ctx, exportPath, guestMapper{inner: mapper}, sink, true)
	return nil
}
