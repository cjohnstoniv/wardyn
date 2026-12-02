// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package macvm

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/macvm/admission"
)

// VMTimesFile is the run directory file in which the helper records how long its VM has run.
const VMTimesFile = "vmtimes.json"

// vmTimesEvery is how often a running VM's held time is written.
const vmTimesEvery = 15 * time.Second

// VMTimes is the helper's record of how long its VM has run, written only by the live helper from its own process.
// HeldNS is the held time, from Go's monotonic clock: a change of the wall clock never moves it. StartedAt and
// WrittenAt are wall times in microseconds since the epoch, for display and log matching only, never to compute an
// amount. BootSession is the Mac's kern.bootsessionuuid; Stopped is true in the final write only.
type VMTimes struct {
	HeldNS      int64  `json:"held_ns"`
	BootSession string `json:"boot_session,omitempty"`
	StartedAt   int64  `json:"started_at"`
	WrittenAt   int64  `json:"written_at"`
	Stopped     bool   `json:"stopped,omitempty"`
}

// ReadVMTimes reads a run directory's vmtimes.json. A missing file, one that does not decode, or a negative held
// time is an error.
func ReadVMTimes(runDir string) (VMTimes, error) {
	var t VMTimes
	b, err := os.ReadFile(filepath.Join(runDir, VMTimesFile))
	if err != nil {
		return t, err
	}
	if err := json.Unmarshal(b, &t); err != nil {
		return VMTimes{}, err
	}
	if t.HeldNS < 0 {
		return VMTimes{}, errors.New("macvm: vmtimes.json holds a negative held time")
	}
	return t, nil
}

// VMTimesOptions replaces the helper's clocks, its heartbeat and its boot session read (tests). The zero value is
// the real ones.
type VMTimesOptions struct {
	// Every is the heartbeat; zero is 15 s.
	Every time.Duration
	// Mono is read for the held time and only ever subtracted from itself, so its monotonic reading counts; zero is
	// time.Now.
	Mono func() time.Time
	// Wall is the wall clock for started_at and written_at; zero is time.Now.
	Wall func() time.Time
	// Boot is the boot session; zero reads kern.bootsessionuuid.
	Boot func() string
}

// vmTimesWriter keeps a run's vmtimes.json current while its VM runs.
type vmTimesWriter struct {
	path      string
	log       *slog.Logger
	mono      func() time.Time
	wall      func() time.Time
	boot      string
	start     time.Time
	startedAt int64

	mu   sync.Mutex
	done bool
	stop chan struct{}
	gone chan struct{}
}

// startVMTimes records the VM's start and begins the heartbeat. It runs once Start has succeeded.
func startVMTimes(o RunOptions) *vmTimesWriter {
	vo := VMTimesOptions{}
	if o.VMTimes != nil {
		vo = *o.VMTimes
	}
	if vo.Every <= 0 {
		vo.Every = vmTimesEvery
	}
	if vo.Mono == nil {
		vo.Mono = time.Now
	}
	if vo.Wall == nil {
		vo.Wall = time.Now
	}
	boot := ""
	if vo.Boot != nil {
		boot = vo.Boot()
	} else if h, ok := admission.SystemHost().(interface{ BootSession() (string, error) }); ok {
		boot, _ = h.BootSession()
	}
	w := &vmTimesWriter{path: filepath.Join(o.RunDir, VMTimesFile), log: o.Log, mono: vo.Mono, wall: vo.Wall, boot: boot,
		start: vo.Mono(), stop: make(chan struct{}), gone: make(chan struct{})}
	w.startedAt = w.wall().UnixMicro()
	w.write(false)
	go func() {
		defer close(w.gone)
		tick := time.NewTicker(vo.Every)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				w.write(false)
			case <-w.stop:
				return
			}
		}
	}()
	return w
}

// write replaces the file with the held time as of now. Nothing is written after the final write.
func (w *vmTimesWriter) write(final bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.done {
		return
	}
	w.done = final
	t := VMTimes{HeldNS: int64(w.mono().Sub(w.start)), BootSession: w.boot, StartedAt: w.startedAt,
		WrittenAt: w.wall().UnixMicro(), Stopped: final}
	if err := writeJSONAtomic(w.path, t, 0o600); err != nil {
		w.log.Warn("macvm: writing the held time failed", "path", w.path, "err", err.Error())
	}
}

// finish ends the heartbeat and writes the final record.
func (w *vmTimesWriter) finish() {
	close(w.stop)
	<-w.gone
	w.write(true)
}
