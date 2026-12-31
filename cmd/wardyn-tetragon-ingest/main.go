// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Command wardyn-tetragon-ingest is the host-scoped eBPF GROUND-TRUTH sidecar:
// the SECOND of Wardyn's three advertised audit streams. It tails Tetragon's
// line-delimited JSON export, correlates each kernel event to a Wardyn run via
// the container label wardyn.run-id (by watching `docker events` and listing
// containers labelled wardyn.managed=true — correlator.go), maps a bounded
// event subset to types.AuditEvent
// (internal/groundtruth), and POSTs batches to the control plane's
// POST /api/v1/internal/groundtruth endpoint with a host-sensor bearer token.
// The control plane records them append-only — so they land in Postgres AND fan
// to every SIEM sink with ZERO new fanout code, keyed on run_id and
// discriminated by a kernel.* action prefix + data.stream="ebpf".
//
// DEPENDENCY CHOICE (documented): this binary consumes Tetragon's JSON EXPORT
// stream rather than the Tetragon gRPC client, keeping go.mod free of
// github.com/cilium/tetragon. It correlates by shelling out to `docker ps`
// rather than importing the docker client, keeping this in the default build
// with no new module dependencies (see correlator.go).
//
// HONESTY: this is DETECTION, not prevention. It is a HOST sensor that sees ALL
// containers on the host — not just Wardyn's. The container->run correlation
// index (correlator.go) only ever admits wardyn-managed AGENT containers, but
// on its own that does NOT stop a kernel event from a container/process
// OUTSIDE that index from being observed and mapped: Tetragon still emits it.
// By DEFAULT this sidecar now DROPS such host-wide, correlation="unmapped"
// exec/connect/write events (gatedMapper, correlator.go) before they reach the
// control plane's audit log / SIEM fanout — forwarding them was a secret/PII
// leak of workloads Wardyn does not own (W24-S1-1). Set
// -forward-unmapped-host-events / WARDYN_GROUNDTRUTH_FORWARD_UNMAPPED_HOST_EVENTS=true
// to opt a deployment back into full-host coverage: such events are then sent
// with run_id NULL + correlation="unmapped", visible rather than dropped.
// Gated drops are COUNTED either way and published on the heartbeat as
// dropped_unmapped, so "the sensor saw nothing" and "the sensor saw plenty and
// correlated none" are distinguishable on /healthz rather than both reading
// observed_total:0. Events that DO correlate to a Wardyn run are NEVER gated — always
// forwarded. It emits a periodic kernel.sensor.ping (run_id NULL) so
// /healthz can report ebpf_groundtruth=healthy ONLY while events are arriving.
// Host eBPF is blind inside CC3/Kata guests; for such runs a one-time
// kernel.sensor.bypass event is emitted (data.reason=cc3-kata-host-ebpf-blind).
//
// On Kubernetes (WARDYN_GROUNDTRUTH_SOURCE=k8s) the sensor runs as a DaemonSet
// and never touches docker: each event names its own pod, and podCorrelator
// (correlator_k8s.go) maps only agent pods in the configured run namespaces.
// The heartbeat carries the node (WARDYN_NODE_NAME). The default, docker, is
// the Compose behaviour above, unchanged.
package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/cliutil"
	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func main() {
	if err := run(); err != nil {
		slog.Error("wardyn-tetragon-ingest: fatal", slog.Any("err", err))
		os.Exit(1)
	}
}

// checkTuning refuses the values that would otherwise crash the sensor after boot, a ticker interval
// that is not positive (time.NewTicker panics) and a negative buffer (make panics): exit 2 with the
// setting named, as for an unparseable one, rather than a panic that crash-loops with no named cause.
func checkTuning(heartbeat, refresh, stats time.Duration, buffer int) error {
	for _, d := range []struct {
		env string
		v   time.Duration
	}{{"WARDYN_GROUNDTRUTH_HEARTBEAT", heartbeat}, {"WARDYN_GROUNDTRUTH_REFRESH", refresh}, {"WARDYN_GROUNDTRUTH_STATS", stats}} {
		if d.v <= 0 {
			return fmt.Errorf("%s must be a positive duration, not %s", d.env, d.v)
		}
	}
	if buffer < 0 {
		return fmt.Errorf("WARDYN_GROUNDTRUTH_BUFFER must not be negative, not %d", buffer)
	}
	return nil
}

func run() error {
	var (
		exportPath      = flagEnv("export", "WARDYN_TETRAGON_EXPORT", "/var/log/tetragon/tetragon.log", "path to the Tetragon JSON export (JSONL) to tail")
		controlURL      = flagEnv("control-plane-url", "WARDYN_CONTROL_PLANE_URL", "https://wardynd:8443", "wardynd's internal TLS listener (WARDYN_INTERNAL_LISTEN); http:// is refused unless the host is loopback")
		controlCAFile   = flagEnv("control-plane-ca-file", "WARDYN_CONTROL_PLANE_CA_FILE", "", "wardynd's internal CA certificate, the only root trusted for the control plane (wardynd writes control-plane-ca.pem beside WARDYN_GROUNDTRUTH_TOKEN_FILE); required for https")
		token           = flagEnv("token", "WARDYN_GROUNDTRUTH_TOKEN", "", "host-sensor bearer token (aud=wardyn-groundtruth); REQUIRED")
		blindRuns       = flagEnv("blind-runs", "WARDYN_GROUNDTRUTH_BLIND_RUNS", "", "comma-separated run ids the host sensor is blind to (CC3/Kata); one kernel.sensor.bypass is emitted per id at boot")
		forwardUnmapped = cliutil.FlagBool("forward-unmapped-host-events", "WARDYN_GROUNDTRUTH_FORWARD_UNMAPPED_HOST_EVENTS", false, "opt-in: forward host-wide kernel events this sensor could not correlate to a Wardyn run to the audit sink/SIEM; OFF by default (gated by gatedMapper)")
		heartbeatFlag   = cliutil.FlagDuration("heartbeat", "WARDYN_GROUNDTRUTH_HEARTBEAT", 30*time.Second, "sensor heartbeat interval")
		refreshFlag     = cliutil.FlagDuration("refresh", "WARDYN_GROUNDTRUTH_REFRESH", 15*time.Second, "container->run index refresh interval")
		statsFlag       = cliutil.FlagDuration("stats", "WARDYN_GROUNDTRUTH_STATS", 60*time.Second, "how often to log throughput/drop stats")
		bufferSize      = flagIntEnv("buffer", "WARDYN_GROUNDTRUTH_BUFFER", 4096, "event buffer size before backpressure drops")
		batchSize       = flagIntEnv("batch", "WARDYN_GROUNDTRUTH_BATCH", 64, "max events per POST batch")
		source          = flagEnv("source", "WARDYN_GROUNDTRUTH_SOURCE", "docker", "where container->run correlation comes from: docker (the Compose sidecar, default), k8s (a Kubernetes DaemonSet; events carry their pod) or guest (inside a Linux VM guest, where every event is the run's own)")
		k8sNamespaces   = flagEnv("k8s-namespaces", "WARDYN_GROUNDTRUTH_K8S_NAMESPACES", "", "k8s source: comma-separated namespaces Wardyn runs agent pods in; events from any other namespace stay unmapped")
		guestEndpoint   = flagEnv("guest-endpoint", "WARDYN_GROUNDTRUTH_GUEST_ENDPOINT", "", "guest source: the run proxy's route, http://<host>:<port>/wardyn/v1/guest-sensor; REQUIRED with -source guest")
		guestReadyFile  = flagEnv("guest-ready-file", "WARDYN_GROUNDTRUTH_GUEST_READY_FILE", "", "guest source: a file written once, after the control plane accepts the start probe")
		nodeName        = flagEnv("node-name", "WARDYN_NODE_NAME", "", "k8s source: this sensor's node (downward API spec.nodeName); carried on the heartbeat and on events whose export line has no node_name")
		gvisorSocket    = flagEnv("gvisor-socket", "WARDYN_GVISOR_MONITOR_SOCKET", "", "docker source: the Unix socket runsc-trace's remote sink connects to (gVisor runtime monitoring); off when empty")
		gvisorRunscRoot = flagEnv("gvisor-runsc-root", "WARDYN_GVISOR_RUNSC_ROOT", "", "with -gvisor-socket: the runsc-trace state root to poll with runsc trace list for the sink's dropped count; off when empty")
	)
	flag.Parse()
	if err := checkTuning(*heartbeatFlag, *refreshFlag, *statsFlag, *bufferSize); err != nil {
		fmt.Fprintln(os.Stderr, "wardyn-tetragon-ingest:", err)
		os.Exit(2)
	}

	if src := strings.TrimSpace(*source); *gvisorSocket != "" && src != "" && src != "docker" {
		fmt.Fprintln(os.Stderr, "wardyn-tetragon-ingest: -gvisor-socket needs -source docker: the receiver attributes points by Docker container id")
		os.Exit(2)
	}

	guest := strings.TrimSpace(*source) == guestSource
	if guest {
		if err := checkGuestFlags(*guestEndpoint, *token, *blindRuns, *k8sNamespaces); err != nil {
			fmt.Fprintln(os.Stderr, "wardyn-tetragon-ingest:", err)
			os.Exit(2)
		}
		return runGuest(*exportPath, *guestEndpoint, *guestReadyFile, *heartbeatFlag, *statsFlag, *bufferSize, *batchSize, *nodeName)
	}
	if err := checkBootTokenSource(*token); err != nil {
		return err
	}
	// Env values were parsed strictly at flag registration (cliutil.FlagDuration:
	// an unparseable WARDYN_GROUNDTRUTH_{HEARTBEAT,REFRESH,STATS} exits 2, matching
	// docs/ENV.md's loud-read invariant; unset/empty keeps the default). A -flag
	// still overrides the env default here.
	heartbeatIval := *heartbeatFlag
	refreshIval := *refreshFlag
	statsIval := *statsFlag

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	client, err := waitForClient(ctx, func() (*http.Client, error) {
		return controlPlaneClient(*controlURL, *controlCAFile)
	}, caWaitBound, waitPause)
	if stoppedDuringWait(ctx, err) {
		slog.Info("wardyn-tetragon-ingest: shutdown before the control-plane CA appeared")
		return nil
	}
	if err != nil {
		return fmt.Errorf("refusing to start: %w", err)
	}

	sink := newEventSink(*controlURL, *token, *bufferSize, *batchSize, 2*time.Second, client)
	blind := &blindRows{}
	sink.onDropped = blind.batchDropped
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), shutdownBudget)
		defer cancel()
		sink.close(shutCtx)
	}()

	// Container->run correlator. Throttle on-miss refreshes to half the ticker.
	// In k8s mode no docker correlator exists: events carry their pod, so
	// nothing here shells out to docker.
	gtCorr, corr, err := correlatorFor(*source, splitCSV(*k8sNamespaces), nil, nil, refreshIval/2)
	if err != nil {
		fmt.Fprintln(os.Stderr, "wardyn-tetragon-ingest:", err)
		os.Exit(2)
	}
	if corr != nil {
		if err := corr.Refresh(ctx); err != nil {
			// Non-fatal: the daemon may not be reachable yet (compose ordering).
			// Everything correlates as unmapped until the first successful refresh —
			// visible blindness, not a crash.
			slog.WarnContext(ctx, "wardyn-tetragon-ingest: initial container index refresh failed (continuing; events correlate as unmapped until docker is reachable)",
				slog.Any("err", err),
			)
		}
	}
	// gatedMapper (correlator.go) drops correlation=unmapped exec/connect/write
	// events by default (W24-S1-1) — see the package doc above and the type's
	// own doc for why. *forwardUnmapped opts a deployment back into forwarding
	// them (run_id NULL, visible) instead of dropping them before the sink.
	mapper := &gatedMapper{inner: groundtruth.NewMapper(gtCorr).WithNode(*nodeName), allowUnmapped: *forwardUnmapped}

	if *gvisorSocket != "" {
		stopGvisor, gerr := startGvisorReceiver(ctx, *gvisorSocket, *gvisorRunscRoot, gtCorr, sink, &mapper.dropped)
		if gerr != nil {
			return fmt.Errorf("refusing to start: %w", gerr)
		}
		defer stopGvisor() // runs before the sink's deferred close: lost for each connection still held
	}

	// One-time blindness events for CC3/Kata runs the host sensor cannot see.
	for _, rs := range splitCSV(*blindRuns) {
		runID, perr := uuid.Parse(rs)
		if perr != nil {
			slog.WarnContext(ctx, "wardyn-tetragon-ingest: skipping invalid blind run id",
				slog.String("run_id", rs),
				slog.Any("err", perr),
			)
			continue
		}
		if ev := groundtruth.BlindEvent(runID, "cc3-kata-host-ebpf-blind"); !sink.emit(ev) {
			blind.batchDropped([]types.AuditEvent{ev})
		}
		slog.InfoContext(ctx, "wardyn-tetragon-ingest: emitted kernel.sensor.bypass",
			slog.String("run_id", runID.String()),
		)
	}

	// Background loops: heartbeat, index refresh, stats.
	go func() {
		// Emit one immediately so /healthz hears the sensor as soon as it is
		// up and reachable, then on the interval. Each beat carries
		// the current cumulative drop count so /healthz can surface the gap
		// size. Runs in its own goroutine so this initial beat never blocks
		// startup on a control-plane POST.
		beat := func() {
			sink.emit(heartbeatFor(*nodeName, sink, mapper.droppedUnmappedCount()))
		}
		beat()
		every(ctx, heartbeatIval, func() { blind.resend(sink.emit); beat() })
	}()
	if corr != nil {
		go every(ctx, refreshIval, func() {
			if err := corr.Refresh(ctx); err != nil {
				slog.WarnContext(ctx, "wardyn-tetragon-ingest: container index refresh failed", slog.Any("err", err))
			}
		})
		// Live container->run index off `docker events`: a snapshot alone cannot see
		// a container that starts and exits between two polls, and its kernel events
		// then correlate as unmapped. The watch keeps the index current.
		go corr.Watch(ctx)
	}
	go every(ctx, statsIval, func() {
		slog.InfoContext(ctx, "wardyn-tetragon-ingest: stats",
			slog.Uint64("posted", sink.postedCount()),
			slog.Uint64("dropped", sink.droppedCount()),
			slog.Uint64("dropped_unmapped", mapper.droppedUnmappedCount()),
		)
	})

	slog.InfoContext(ctx, "wardyn-tetragon-ingest: tailing export to the control plane groundtruth endpoint",
		slog.String("export_path", *exportPath),
		slog.String("endpoint", sink.endpoint),
		slog.Duration("heartbeat", heartbeatIval),
	)

	// Tail the export. Returns on ctx cancellation.
	tailExport(ctx, *exportPath, mapper, sink)
	return nil
}

// checkBootTokenSource fails closed when the sensor has NO configured token
// source: an unauthenticated sensor must not start, because every POST would 401
// and the stream would produce nothing while looking alive.
//
// "Configured" means either source the sink resolves (tokenFromEnv) — the static
// env/flag token OR WARDYN_GROUNDTRUTH_TOKEN_FILE. A configured file the rotator
// has not written YET is not a boot failure: compose starts this sidecar as soon
// as wardynd reports healthy, which can precede the rotator's first write, and
// the sink re-reads the file on every 401 refresh. Until it appears, batches are
// dropped and counted — visible blindness, the same contract as an unreachable
// control plane. Rejecting that wiring at boot would kill the sidecar outright
// for a condition that heals in seconds.
func checkBootTokenSource(flagToken string) error {
	gtFile := strings.TrimSpace(os.Getenv("WARDYN_GROUNDTRUTH_TOKEN_FILE"))
	if _, err := tokenFromEnv(flagToken); err != nil && gtFile == "" {
		return fmt.Errorf("missing host-sensor token: set -token / WARDYN_GROUNDTRUTH_TOKEN or WARDYN_GROUNDTRUTH_TOKEN_FILE (aud=wardyn-groundtruth): %w", err)
	}
	if gtFile != "" {
		slog.Info("wardyn-tetragon-ingest: token source = file (rotatable)", slog.String("path", gtFile))
	}
	return nil
}

// maxPendingExportLine caps how many unterminated bytes tailExport will hold
// in pending before dropping them (B12b-F9). Without a cap, a stretch of the
// export file with no '\n' — a corrupted write, Tetragon itself wedged
// mid-record, or simply a line far longer than any real record this sidecar
// maps — grows pending without bound: os.Open/ReadBytes never refuses to
// read, so nothing else stops it. 1 MiB is generous for any legitimate
// Tetragon JSON line (an execve event with a long argv is still low KB) while
// bounding the sidecar's own memory growth on a stream it does not control.
const maxPendingExportLine = 1 << 20 // 1 MiB

// handleReadChunk processes one reader.ReadBytes('\n') result against
// pending/resyncing: mapping a complete line, dropping an oversized one
// (B12b-F9), or discarding a resync residue (R-06) as appropriate. Extracted
// from tailExport to keep that function's own open/rotate/reopen branching
// readable — this is where the SECURITY-RELEVANT byte-accounting decisions
// live, as its own unit.
//
// Returns true when the caller should immediately continue its poll loop
// (this read is fully resolved, nothing else to do); false when err != nil
// still needs the caller's own EOF/rotation/read-error handling — a resync
// discard or a cap-trip on a still-streaming (non-'\n'-terminated) chunk both
// fall through so a rotation or read error is still caught while resyncing or
// pending.
func handleReadChunk(ctx context.Context, path string, chunk []byte, err error, mapper mapLiner, sink *eventSink, pending *[]byte, resyncing *bool) bool {
	if *resyncing {
		// Discard this chunk unconditionally — it is either more of the
		// still-streaming oversized line (err != nil: not yet '\n'-
		// terminated) or that line's final tail (err == nil), never a new
		// record.
		if err == nil {
			*resyncing = false // the oversized line has now ended; the next ReadBytes starts fresh
			return true
		}
		return false
	}
	// Reassemble lines that straddle an EOF read boundary. ReadBytes returns a
	// NON-newline-terminated partial together with io.EOF when the writer has
	// not finished the line; those bytes are already consumed from the bufio
	// buffer and can't be re-read. Processing the partial (it fails JSON parse
	// -> dropped) and later processing its remainder as a second fragment
	// silently splits and loses one kernel event on the tamper-proof stream.
	// Hold the bytes in pending; only map once ReadBytes signals a real
	// '\n'-terminated record (err == nil).
	*pending = append(*pending, chunk...)
	if len(*pending) > maxPendingExportLine {
		// Drop like any other lost ground-truth event: counted, logged, never
		// silent — the same contract dropped_unmapped and the sink's own
		// backpressure drops already carry. Reusing the sink's counter
		// (rather than a new one) keeps "an event was lost" as one signal on
		// the heartbeat; the log line is what distinguishes the reason.
		slog.WarnContext(ctx, "wardyn-tetragon-ingest: dropped an oversized/unterminated export line",
			slog.String("path", path),
			slog.Int("bytes", len(*pending)),
			slog.Int("cap_bytes", maxPendingExportLine),
		)
		sink.dropped.Add(1)
		*pending = (*pending)[:0]
		if err == nil {
			// The dropped line was already '\n'-terminated in this very
			// read — complete, nothing left streaming. No resync: the next
			// ReadBytes starts a genuinely new line.
			return true
		}
		*resyncing = true // still streaming — discard the remainder until the next real '\n'
		return false
	}
	if err == nil {
		processLine(*pending, mapper, sink)
		*pending = (*pending)[:0]
		return true
	}
	return false
}

// tailExport follows the JSONL export file, mapping each line and emitting the
// mapped events. It re-opens the file on truncation/rotation and waits for it to
// appear if it does not exist yet (Tetragon may start after this sidecar).
func tailExport(ctx context.Context, path string, mapper mapLiner, sink *eventSink) {
	tailExportFrom(ctx, path, mapper, sink, false)
}

// tailExportFrom is tailExport, with fromStart making the first open read the file from its start. The guest's
// export is a new file on a per-boot tmpfs, so there is no history to skip and its first lines must not be lost.
func tailExportFrom(ctx context.Context, path string, mapper mapLiner, sink *eventSink, fromStart bool) {
	var (
		place exportPlace
		// reopen asks for the export to be opened; resume says it is after a read error, so the same file
		// is read on from pos. Any other file is read from its start, since nothing of it has been read.
		reopen, resume = true, false
		// pending holds the bytes of a line not yet '\n'-terminated. ReadBytes
		// returns a partial line together with io.EOF when the writer has not
		// finished it; those bytes are already consumed from the bufio buffer, so
		// we accumulate them here and only map once a real newline arrives —
		// otherwise a line straddling an EOF boundary is split into two dropped
		// fragments (silent ground-truth loss on the tamper-proof stream).
		pending []byte
		// resyncing is true from the moment pending is dropped for being
		// oversized (B12b-F9's cap) UNTIL the next real newline-terminated
		// read — R-06: an oversized line that is still STREAMING (a writer
		// mid-write, so its remaining bytes arrive over one or more further
		// EOF cycles) would otherwise have its post-drop residue completed by
		// a later real '\n' and fall into the ordinary processLine path —
		// exactly the "split a line into two fragments" hazard pending itself
		// exists to prevent — and it would cost one `dropped` increment per 1
		// MiB of the line rather than one per line. While resyncing, every
		// chunk is discarded (never appended to pending, never mapped) until
		// a chunk arrives terminated by a real '\n' — that line's tail,
		// discarded too, since it belongs to the dropped line rather than
		// starting a new one — after which the NEXT ReadBytes starts a
		// genuinely fresh line. Also cleared, without waiting for a newline,
		// when the tail leaves the file or the place it was reading.
		//
		// KNOWN LIMITATION (accepted, LOW severity, matches the cost B12b-F9
		// already accepts for an ordinary torn write): tailExport cannot tell
		// "more of the SAME dropped line, still arriving" from "a completely
		// unrelated write that happens to land right after the drop and ends
		// with its own real '\n'" — both look identical at the reader level.
		// resyncing assumes the former (the common case for a line that
		// legitimately outgrew the cap while genuinely still being written),
		// so the first newline-terminated content after ANY drop is treated
		// as that line's tail and discarded, even on the rarer occasion it
		// was actually an unrelated event. TestTailExport_CapsPendingLineAt1MiB
		// pins the resulting shape: ONE post-drop write is absorbed as the
		// presumed tail; the write after THAT is read normally.
		resyncing bool
		// openFailStreak counts consecutive os.Open failures since the last
		// success. Without it a typo'd/unreadable -export path retried silently
		// forever (F158): no line anywhere named the bad path while heartbeats
		// and the stats loop kept printing as if the sensor were healthy.
		openFailStreak int
		// drained: the renamed-away file has had its last read.
		drained bool
	)
	// The first open skips to the end, so an existing large historical log is not replayed on startup. The
	// bytes it skips are counted (sink.skipped): some may have been written while no sensor was reading.
	openFile := func() bool {
		next, r, err := place.reopen(path, resume, fromStart)
		if err != nil {
			if place.f == nil && errors.Is(err, fs.ErrNotExist) {
				fromStart = true // a file made after this start holds no history to skip
			}
			openFailStreak++
			logOpenFailure(ctx, path, err, openFailStreak)
			return false
		}
		if openFailStreak > 0 {
			slog.InfoContext(ctx, "wardyn-tetragon-ingest: export file open recovered",
				slog.String("path", path),
				slog.Int("failures", openFailStreak),
			)
			openFailStreak = 0
		}
		if place.f == nil {
			sink.skipped.Add(uint64(r.at))
		} else {
			if !r.keep {
				r.unread += int64(len(pending))
				pending, resyncing = pending[:0], false
			}
			countUnread(ctx, path, r, sink)
			_ = place.f.Close()
		}
		place, drained = next, false
		slog.InfoContext(ctx, "wardyn-tetragon-ingest: opened export", slog.String("path", path), slog.Int64("offset", r.at))
		return true
	}
	defer func() {
		if place.f != nil {
			_ = place.f.Close()
		}
		if place.successor != nil {
			_ = place.successor.Close()
		}
	}()

	for ctx.Err() == nil {
		if reopen {
			if !openFile() {
				if sleepCtx(ctx, exportRetryPause) {
					return
				}
				continue
			}
			reopen = false
		}
		chunk, err := place.reader.ReadBytes('\n')
		place.advance(chunk)
		if handleReadChunk(ctx, path, chunk, err, mapper, sink, &pending, &resyncing) {
			continue
		}
		if err == io.EOF {
			// The renamed file is read to its end, and the one that took its name is open: that is next, wherever
			// the path leads by now.
			if place.successor != nil {
				reopen, resume = true, false
				continue
			}
			// Rotated or truncated: the new file is read from its start, however late it appears.
			if next, renamed, is := rotated(place.opened, place.pos, path); is {
				// Kept open from here: by the end of the read below the path can name the file after this one.
				place.successor = next
				// A renamed file may have been written to since the read above, so it is read to its end once
				// more. One truncated in place is not, even when it was filled again with the same bytes: all of
				// it is read from the start next.
				if same, herr := place.holds(place.f); renamed && !drained && same && herr == nil {
					drained = true
					continue
				}
				reopen, resume = true, false
				continue
			}
			// Not rotated: keep pending (or resyncing) across the sleep. The
			// writer finishes the line and the next ReadBytes returns its
			// remainder to append (or, mid-resync, to discard).
			if sleepCtx(ctx, 250*time.Millisecond) {
				return
			}
			var same bool
			if same, err = place.holds(place.f); err == nil {
				if !same { // truncated and filled past pos during the sleep
					reopen, resume = true, false
				}
				continue
			}
		}
		if err != nil {
			place.readFails++
			reopen, resume = true, true
			slog.WarnContext(ctx, "wardyn-tetragon-ingest: reading the export failed; reopening it",
				slog.String("path", path), slog.Int64("offset", place.pos), slog.Any("err", err))
			if sleepCtx(ctx, exportRetryPause) {
				return
			}
		}
	}
}

// logOpenFailure logs the first failure to open the export and then every 30th (~30s at the 1s retry interval), so a
// persistently bad path stays visible without spamming the log.
func logOpenFailure(ctx context.Context, path string, err error, streak int) {
	if streak == 1 || streak%30 == 0 {
		slog.WarnContext(ctx, "wardyn-tetragon-ingest: cannot open export file — sensor is blind until this clears",
			slog.String("path", path),
			slog.Any("err", err),
			slog.Int("consecutive_failures", streak),
		)
	}
}

// countUnread counts and logs what the tail left unread in the file it is leaving, if anything.
func countUnread(ctx context.Context, path string, r resumption, sink *eventSink) {
	if r.unread > 0 || r.sizeErr != nil {
		sink.skipped.Add(uint64(r.unread))
		sink.dropped.Add(1) // one loss, of an unknown number of events
		slog.WarnContext(ctx, "wardyn-tetragon-ingest: left part of the export unread; kernel events may be missing",
			slog.String("path", path), slog.Int64("bytes", r.unread), slog.Any("size_err", r.sizeErr))
	}
}

// exportRetryPause is the wait after a failed open or read, a variable so a test need not sit it out.
var exportRetryPause = time.Second

// exportReader is what the tail reads a newly opened export through, from offset at; a variable so a test can fail
// the seek or a read. At 0 there is nothing to seek, so a pipe can be read too.
var exportReader = func(f *os.File, at int64) (io.Reader, error) {
	if at == 0 {
		return f, nil
	}
	_, err := f.Seek(at, io.SeekStart)
	return f, err
}

// maxReadFails is how many read errors in a row at one offset end the retries: the tail then skips to the
// file's end, since a sensor stuck on one unreadable spot would miss everything written after it.
const maxReadFails = 5

// overlapBytes is how much of what was read is compared before reading on. It covers the end of an export line,
// which has the event's time in it.
const overlapBytes = 256

// exportPlace is where the tail stands in the export. It changes as one: reopen answers the next place only when
// the new handle is identified and stands at its offset, so after a failure the tail goes on from the old one.
type exportPlace struct {
	// f stays open until its successor is: while it is, its inode cannot be reused, and what the tail
	// leaves unread in it can be measured.
	f      *os.File
	opened os.FileInfo // f's identity, taken when it was opened, so a later failed Stat cannot lose it
	reader *bufio.Reader
	pos    int64 // the offset in f just past the last byte read
	// last holds the bytes just before pos, up to overlapBytes: a file truncated in place and filled past pos
	// again has other bytes there.
	last      []byte
	readFails int // read errors at pos since the last byte read
	// successor is the file the path led to when f was found rotated, open while f is read to its end; nil when
	// there is none or it could not be opened.
	successor *os.File
}

// resumption says where the next place starts: on from the old one (keep), or at another offset, with unread bytes
// left behind for good. sizeErr is that the old file was replaced and its size could not be read, so unread is not known.
type resumption struct {
	at      int64
	keep    bool
	unread  int64
	sizeErr error
}

// advance records chunk as read.
func (p *exportPlace) advance(chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	p.pos += int64(len(chunk))
	p.readFails = 0
	p.last = append(p.last, chunk[max(len(chunk)-overlapBytes, 0):]...)
	p.last = append(p.last[:0], p.last[max(len(p.last)-overlapBytes, 0):]...)
}

// holds reports whether f still has the last bytes read just before pos. A file that ends sooner does not.
func (p *exportPlace) holds(f *os.File) (bool, error) {
	buf := make([]byte, len(p.last))
	if _, err := f.ReadAt(buf, p.pos-int64(len(buf))); err != nil {
		if err == io.EOF {
			return false, nil
		}
		return false, err
	}
	return bytes.Equal(buf, p.last), nil
}

// reopen opens the export now at path and answers the place to read it from. resume says it is after a read error.
// With no file open yet, that is the file's end unless fromStart. A successor already open is taken before the path.
func (p *exportPlace) reopen(path string, resume, fromStart bool) (next exportPlace, r resumption, err error) {
	f := p.successor
	p.successor = nil
	if f == nil {
		if f, err = os.Open(path); err != nil {
			return next, r, err
		}
	}
	defer func() {
		if err != nil {
			_ = f.Close()
		}
	}()
	fi, err := f.Stat()
	if err != nil {
		return next, r, err
	}
	switch {
	case p.f != nil:
		same := resume
		if resume && os.SameFile(p.opened, fi) {
			var herr error
			if same, herr = p.holds(f); herr != nil {
				if p.readFails++; p.readFails < maxReadFails {
					return next, r, herr
				}
				same = true // the spot stays unreadable: reopenAt leaves it
			}
		}
		r = p.reopenAt(fi, same)
	case !fromStart:
		r.at = fi.Size()
	}
	src, err := exportReader(f, r.at)
	if err != nil {
		return next, r, err
	}
	next = exportPlace{f: f, opened: fi, reader: bufio.NewReader(src), pos: r.at}
	if r.keep {
		next.last, next.readFails = p.last, p.readFails
		return next, r, nil
	}
	next.last = make([]byte, min(r.at, overlapBytes))
	if _, rerr := f.ReadAt(next.last, r.at-int64(len(next.last))); rerr != nil {
		next.last = nil // nothing to compare with until the next read
	}
	return next, r, nil
}

// reopenAt says where to read cur, the export now at the path: on from pos when a read error is all that happened
// (same), else from a file's start or, at a spot that stays unreadable, its end.
func (p *exportPlace) reopenAt(cur os.FileInfo, same bool) resumption {
	switch {
	case !os.SameFile(p.opened, cur):
		old, err := p.f.Stat()
		if err != nil {
			return resumption{sizeErr: err}
		}
		return resumption{unread: max(old.Size()-p.pos, 0)}
	case !same || cur.Size() < p.pos: // truncated in place
		return resumption{}
	case p.readFails < maxReadFails:
		return resumption{at: p.pos, keep: true}
	default:
		return resumption{at: cur.Size(), unread: cur.Size() - p.pos}
	}
}

// processLine maps one export line and emits the result. processLine itself
// has no correlation policy of its own — whether a run-mapped event, an
// unmapped one, or neither gets to sink.emit is entirely up to mapper
// (production always passes a gatedMapper; see run()'s W24-S1-1 comment and
// correlator.go).
func processLine(line []byte, mapper mapLiner, sink *eventSink) {
	line = []byte(strings.TrimSpace(string(line)))
	if len(line) == 0 {
		return
	}
	ev, ok := mapper.MapLine(line)
	if !ok {
		// Unrecorded kind or filtered (non-sensitive) write: not an error.
		return
	}
	// Count real kernel ground-truth mapped off the tail, both in aggregate and
	// per-kind (ev.Action: kernel.process.exec / kernel.network.connect /
	// kernel.file.write). /healthz keys the ebpf_groundtruth state off this
	// (carried on the heartbeat): a live heartbeat with observed==0 means the
	// sensor is blind, not healthy — and per-kind means a sensor blind to only
	// ONE event class (e.g. a mis-scoped TracingPolicy that never sees
	// network.connect) is visible too, not folded into the aggregate.
	sink.markObserved(ev.Action)
	sink.emit(ev)
}

// rotated reports whether the file at path is a different file than the open
// one, identified by opened and read up to pos (log rotation). Two independent signals are checked because either
// alone can miss a rotation: a size shrink catches truncate-in-place, but an
// atomic rename-and-recreate (the pattern this sidecar's own doc comment
// describes) can leave the new file's size >= our offset — in that case the
// old check would keep polling the orphaned, no-longer-written old inode
// forever while new data piles up under the same path. Comparing inode
// numbers (stable across a rename) catches that case too.
// next is the file that was judged, open, so a rename right after cannot put another in its place; nil when it is
// there but could not be opened, and it is then judged by its name. renamed says it is another file than the open
// one, not that one truncated in place.
func rotated(opened os.FileInfo, pos int64, path string) (next *os.File, renamed, is bool) {
	var fi os.FileInfo
	next, err := openExport(path)
	if errors.Is(err, fs.ErrNotExist) {
		// The gap of a rename. The file may be there by now, and must be held open once it is noticed.
		next, err = openExport(path)
	}
	if err == nil {
		fi, err = next.Stat()
	} else if !errors.Is(err, fs.ErrNotExist) {
		fi, err = os.Stat(path)
	}
	// On an error the file is gone momentarily; keep our handle and retry.
	if err == nil {
		renamed = inode(fi) != inode(opened)
		if renamed || fi.Size() < pos {
			return next, renamed, true
		}
	}
	if next != nil {
		_ = next.Close()
	}
	return nil, false, false
}

// openExport is the open rotated judges the export by; a variable so a test can fail it.
var openExport = os.Open

// inode extracts the inode number from a os.Stat/os.File.Stat result. Returns
// 0 (a no-op comparison) if the platform doesn't expose *syscall.Stat_t.
func inode(fi os.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return st.Ino
	}
	return 0
}

// every calls fn on every tick of ival until ctx is cancelled.
func every(ctx context.Context, ival time.Duration, fn func()) {
	t := time.NewTicker(ival)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			fn()
		}
	}
}

// sleepCtx sleeps for d or until ctx is done; returns true if ctx was done.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return true
	case <-t.C:
		return false
	}
}

// flagEnv/flagIntEnv/splitCSV are shared with cmd/wardynd via internal/cliutil
// (previously duplicated here — this file's own comment called them "mirror
// wardynd's").
var (
	flagEnv    = cliutil.FlagEnv
	flagIntEnv = cliutil.FlagIntEnv
	splitCSV   = cliutil.SplitCSV
)

// blindRows keeps the kernel.sensor.bypass rows whose batch the sink gave up on, so each heartbeat writes them
// again: a blind run's gap reaches the audit log once the control plane answers, not only if it answered at start.
type blindRows struct {
	mu      sync.Mutex
	dropped []types.AuditEvent
}

func (b *blindRows) batchDropped(batch []types.AuditEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, ev := range batch {
		if ev.Action == groundtruth.ActionSensorBlind {
			b.dropped = append(b.dropped, ev)
		}
	}
}

func (b *blindRows) resend(emit func(types.AuditEvent) bool) {
	b.mu.Lock()
	rows := b.dropped
	b.dropped = nil
	b.mu.Unlock()
	for _, ev := range rows {
		if !emit(ev) {
			b.batchDropped([]types.AuditEvent{ev})
		}
	}
}
