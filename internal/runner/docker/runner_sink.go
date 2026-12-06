// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/moby/moby/client"
)

// DecisionSink is the part of wardyn-runnerd's decision sink the driver drives in runner mode: a key per
// proxy whose hash is kept in the run's record before the proxy exists, the proxy's decision_sink value,
// the drain before a stop, and the producer's settlement once the proxy container is gone. Every proxy
// sends its decisions there and runnerd alone writes the spool, so no proxy shares a directory with it.
type DecisionSink interface {
	NewKey() (key string, hash [32]byte, err error)
	// Register registers a run's kept key hash again after a restart.
	Register(runID uuid.UUID, hash [32]byte) error
	// Succeed hands the run to a new proxy under a new key, at a create and at a revive alike; it
	// refuses while the run's last proxy is not settled.
	Succeed(runID uuid.UUID, hash [32]byte) error
	ProxyConfig(key string) any
	// Drain drains the run's producer whose key hash is producer, and only while it is the run's producer: a
	// run handed to a new proxy since gets no drain, so the new proxy goes on admitting. The zero hash, as in
	// ProducerGone, is the run's producer, whatever its key.
	Drain(ctx context.Context, runID uuid.UUID, producer [32]byte) error
	// ProducerGone settles the run's producer whose key hash is producer, once its proxy is gone. A producer the
	// run has since handed to a new one is already settled, and the call leaves the new one alone. The zero hash
	// is a removal that saw no proxy's own key: it settles the run's producer, whatever its key.
	ProducerGone(ctx context.Context, runID uuid.UUID, producer [32]byte) error
}

// EvidenceStore is the runner's per-run record store: Load returns the run's last saved record (nil
// when none) and Save writes it with the offline state's atomic write and fsync.
type EvidenceStore interface {
	LoadEvidence(runID uuid.UUID) ([]byte, error)
	SaveEvidence(runID uuid.UUID, b []byte) error
}

// labelSinkKey names, on a runner's proxy container, the hex hash of the sink key it was started with: its producer
// in the sink. A completion of that container settles that producer and no later one (proxyAt, proxyGone).
const labelSinkKey = "wardyn.proxy.sink-key-hash"

// sinkEvidence is the driver's part of a run's record: the hash of its current proxy's sink key.
type sinkEvidence struct {
	SinkKeyHash string `json:"sink_key_hash,omitempty"`
}

var errDecisionSinkUnwired = errors.New("docker: a runner's proxy needs wardyn-runnerd's decision sink, which is not wired")

// runnerMode reports a Driver wardyn-runnerd built.
func (d *Driver) runnerMode() bool { return d.cfg.RunnerID != "" }

// runnerSinkConfig is the one place a proxy's config gets decision_sink, for a run's create and a
// revive's replace alike. In runner mode the proxy gets a key of its own: its hash is saved in the run's
// record, then the run is handed to it in the sink, both before the proxy exists; a failed save stops the
// create. A received decision_spool_dir never survives, on any substrate: no proxy this driver starts
// shares a directory with runnerd. producer is the new key's hex hash, for the proxy's labelSinkKey; "" off a
// runner.
func (d *Driver) runnerSinkConfig(runID uuid.UUID, b []byte) (cfg []byte, producer string, err error) {
	var data map[string]json.RawMessage
	if err := json.Unmarshal(b, &data); err != nil {
		return nil, "", err
	}
	if data == nil {
		return nil, "", errors.New("proxy config is empty")
	}
	_, received := data["decision_spool_dir"]
	delete(data, "decision_spool_dir")
	if !d.runnerMode() {
		if !received {
			return b, "", nil
		}
		cfg, err = json.Marshal(data)
		return cfg, "", err
	}
	if d.cfg.DecisionSink == nil || d.cfg.Evidence == nil {
		return nil, "", errDecisionSinkUnwired
	}
	key, hash, err := d.cfg.DecisionSink.NewKey()
	if err != nil {
		return nil, "", fmt.Errorf("docker: decision sink key: %w", err)
	}
	producer = hex.EncodeToString(hash[:])
	ev, err := json.Marshal(sinkEvidence{SinkKeyHash: producer})
	if err != nil {
		return nil, "", err
	}
	if err := d.cfg.Evidence.SaveEvidence(runID, ev); err != nil {
		return nil, "", fmt.Errorf("docker: keep the decision sink key: %w", err)
	}
	if err := d.cfg.DecisionSink.Succeed(runID, hash); err != nil {
		return nil, "", fmt.Errorf("docker: decision sink: %w", err)
	}
	if data["decision_sink"], err = json.Marshal(d.cfg.DecisionSink.ProxyConfig(key)); err != nil {
		return nil, "", err
	}
	cfg, err = json.Marshal(data)
	return cfg, producer, err
}

// sinkKeyHash is the run's kept sink key hash, "" when its proxy has none (one started outside runner
// mode, or by a runnerd from before the sink).
func (d *Driver) sinkKeyHash(runID uuid.UUID) (string, error) {
	b, err := d.cfg.Evidence.LoadEvidence(runID)
	if err != nil || len(b) == 0 {
		return "", err
	}
	var ev sinkEvidence
	if err := json.Unmarshal(b, &ev); err != nil {
		return "", fmt.Errorf("docker: run %s: unreadable sink record: %w", runID, err)
	}
	return ev.SinkKeyHash, nil
}

// drainSink asks the run's proxy, in runner mode, to stop admitting and deliver what it holds before the
// driver stops or removes it. producer is the proxy's key hash as proxyAt read it ("" for a stop that saw no
// key: the run's producer, whatever its key). Whatever it answers, the stop goes on; a failed drain is
// logged, because the records the proxy still held are then settled as an estimated loss.
func (d *Driver) drainSink(ctx context.Context, runID uuid.UUID, producer string) {
	if d.runnerMode() && d.cfg.DecisionSink != nil {
		h, err := sinkProducer(runID, producer)
		if err == nil {
			err = d.cfg.DecisionSink.Drain(ctx, runID, h)
		}
		if err != nil {
			slog.WarnContext(ctx, "docker: the proxy's decisions were not drained before the stop",
				slog.String("run_id", runID.String()), slog.Any("err", err))
		}
	}
}

// removeProxy force-removes the run's proxy container, if there is one, then settles its producer: a
// removed container's process has ended, which is completion evidence. A failed remove is an error to
// retry, and settles nothing. It removes by name, so it settles the run's producer, whatever its key.
func (d *Driver) removeProxy(ctx context.Context, runID uuid.UUID) error {
	d.closeLocalModels(runID) // before the remove frees the proxy's addresses
	if _, err := d.cli.ContainerRemove(ctx, proxyContainerName(runID), client.ContainerRemoveOptions{Force: true}); err != nil && !isNotFound(err) {
		return fmt.Errorf("docker: remove proxy: %w", err)
	}
	return d.proxyGone(ctx, runID, "")
}

// proxyGone settles a producer of the run in the sink once its proxy container is confirmed gone: what it
// left unacknowledged is written off as loss (exact after a drain), and the spool's writer is released.
// producer is the hex key hash the gone proxy was started with, as proxyAt read it from the container's
// label at the operation's start. The sink settles it only while it is the run's producer, so a completion
// that comes after a revive handed the run to a new proxy leaves that proxy alone. "" is a removal that saw
// no proxy's own key (by name, of no proxy, or of one started before the label): it settles the run's
// producer, whatever its key, when the run's record names one. When a revive has started the run's next
// proxy by then, that settles the next proxy while it serves: it is cut off from the sink, and the credit it
// holds is counted as loss (#4656).
func (d *Driver) proxyGone(ctx context.Context, runID uuid.UUID, producer string) error {
	if !d.runnerMode() || d.cfg.DecisionSink == nil || d.cfg.Evidence == nil {
		return nil
	}
	if producer == "" {
		if kept, err := d.sinkKeyHash(runID); err != nil || kept == "" {
			return err
		}
	}
	h, err := sinkProducer(runID, producer)
	if err != nil {
		return err
	}
	if err := d.cfg.DecisionSink.ProducerGone(ctx, runID, h); err != nil {
		return fmt.Errorf("docker: settle the proxy's decisions: %w", err)
	}
	return nil
}

// sinkProducer decodes a proxy's labelSinkKey value; "" is the zero hash, the run's producer whatever its key.
func sinkProducer(runID uuid.UUID, producer string) (h [32]byte, err error) {
	if producer == "" {
		return h, nil
	}
	b, err := hex.DecodeString(producer)
	if err != nil || len(b) != len(h) {
		return h, fmt.Errorf("docker: run %s: malformed sink key hash on its proxy", runID)
	}
	return [32]byte(b), nil
}

// ReregisterSinks registers each run's kept sink key hash again. wardyn-runnerd calls it at startup,
// before its startup containment and before Online, so a proxy still running reconnects and delivers
// what it holds while it is stopped.
func (d *Driver) ReregisterSinks(runIDs []uuid.UUID) error {
	if d.cfg.DecisionSink == nil || d.cfg.Evidence == nil {
		return nil
	}
	var errs []error
	for _, id := range runIDs {
		h, err := d.sinkKeyHash(id)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if h == "" {
			continue
		}
		b, err := hex.DecodeString(h)
		if err != nil || len(b) != 32 {
			errs = append(errs, fmt.Errorf("docker: run %s: malformed sink key hash", id))
			continue
		}
		if err := d.cfg.DecisionSink.Register(id, [32]byte(b)); err != nil {
			errs = append(errs, fmt.Errorf("docker: re-register run %s with the decision sink: %w", id, err))
		}
	}
	return errors.Join(errs...)
}
