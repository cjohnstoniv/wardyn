// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/containerd/errdefs"
	"github.com/google/uuid"
	"github.com/moby/moby/client"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// labelProxyGeneration is the policy generation a replacement proxy was started for (ReplaceProxyHashedAt).
// A proxy without it, or with one that is not a number, is generation 0: none.
const labelProxyGeneration = "wardyn.proxy.generation"

// labelProxyAttempt names the one ReplaceProxyHashedAt call that created a replacement proxy. A create that errors
// may still have made the container, and this tells that leftover from a proxy another revive started under the
// name (removeOwnUnstartedProxy).
const labelProxyAttempt = "wardyn.proxy.attempt"

var (
	_ runner.ProxyFencer            = (*Driver)(nil)
	_ runner.FencedStarter          = (*Driver)(nil)
	_ runner.ProxyGenerationStopper = (*Driver)(nil)
	_ runner.ProxyReviverAt         = (*Driver)(nil)
)

// FenceProxy cuts the agent ref off every network (runner.ProxyFencer): the contained run's agent can
// reach nothing, whether it runs or not. A container the engine does not hold is already cut. It answers nil
// only once a second inspect shows no endpoint left. The proxy is stopped after that, best effort: the
// agent no longer reaches it, so its stop is tidiness and never decides the answer.
//
// A stopped agent is cut too, and a later start of it brings no endpoint back: Docker does not reconnect
// a container it was disconnected from (TestFenceProxy_StartAfterFenceStaysCut).
func (d *Driver) FenceProxy(ctx context.Context, ref string) error {
	if v, err := d.vmLookup(ctx, ref); err != nil {
		return err
	} else if v != nil {
		return fmt.Errorf("%w: %w", runner.ErrEndUnsupported, errVMUnsupported)
	}
	nets, found, err := d.agentEndpoints(ctx, ref)
	if err != nil || !found {
		return err
	}
	var errs []error
	for _, name := range nets {
		_, err := d.cli.NetworkDisconnect(ctx, name, client.NetworkDisconnectOptions{Container: ref, Force: true})
		// A daemon that says the container is not on the network, or that the network or the container is
		// gone, has said the endpoint is not there.
		if err != nil && !isNotFound(err) && !isNotConnected(err) {
			errs = append(errs, fmt.Errorf("docker: fence: disconnect %s from %s: %w", ref, name, err))
		}
	}
	left, found, err := d.agentEndpoints(ctx, ref)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	if found && len(left) > 0 {
		return errors.Join(append(errs, fmt.Errorf("docker: fence: agent %s is still on %s", ref, strings.Join(left, ", ")))...)
	}
	if err := d.stopProxy(ctx, ref); err != nil {
		slog.Warn("docker: fence: the proxy of a fenced agent did not stop", "ref", ref, "err", err)
	}
	return nil
}

// agentEndpoints lists the networks the container ref has an endpoint on, sorted. found is false for a
// container the engine does not hold. The "none" network is no endpoint: it carries no traffic.
func (d *Driver) agentEndpoints(ctx context.Context, ref string) (nets []string, found bool, err error) {
	res, err := d.cli.ContainerInspect(ctx, ref, client.ContainerInspectOptions{})
	if isNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("docker: fence: inspect %s: %w", ref, err)
	}
	if ns := res.Container.NetworkSettings; ns != nil {
		for name := range ns.Networks {
			if name != "none" {
				nets = append(nets, name)
			}
		}
	}
	slices.Sort(nets)
	return nets, true, nil
}

// taskIdleCmd is a task run's main process: the idle script, which holds the container open for the agent's exec.
func taskIdleCmd() []string { return []string{"sh", "-c", runner.AgentIdleScript} }

// isTaskIdleCmd reports whether cmd is a task run's main process as this release or an earlier one made it: the idle
// script, or one of its two frozen earlier texts (runner.PriorAgentIdleScript, runner.PriorAgentIdleScript011), so a
// container stopped before an upgrade still gets its fenced start. All three are Wardyn's own scripts.
func isTaskIdleCmd(cmd []string) bool {
	for _, script := range []string{runner.AgentIdleScript, runner.PriorAgentIdleScript, runner.PriorAgentIdleScript011} {
		if slices.Equal(cmd, []string{"sh", "-c", script}) {
			return true
		}
	}
	return false
}

// StartFenced starts a stopped agent container again with no network (runner.FencedStarter), for a pass back over the
// files a lease end kept. It starts only a container whose main process is the task idle script (isTaskIdleCmd) with no
// entrypoint, so the start runs no agent and no image code; an interactive run's `agent-run --idle` re-runs its
// workspace prep and is refused. It cuts the container off every network first (FenceProxy), and Docker does not reconnect a
// container on start (TestFenceProxy_StartAfterFenceStaysCut); an endpoint seen after the start stops the container
// again and is an error. A running container is refused untouched: only a stopped one is asked for. A virtual machine
// answers runner.ErrEndUnsupported.
func (d *Driver) StartFenced(ctx context.Context, ref string) error {
	if v, err := d.vmLookup(ctx, ref); err != nil {
		return err
	} else if v != nil {
		return fmt.Errorf("%w: %w", runner.ErrEndUnsupported, errVMUnsupported)
	}
	res, err := d.cli.ContainerInspect(ctx, ref, client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("docker: start fenced: inspect %s: %w", ref, err)
	}
	c := res.Container
	if c.State != nil && c.State.Running {
		return fmt.Errorf("docker: start fenced: %s is running", ref)
	}
	if c.Config == nil || len(c.Config.Entrypoint) > 0 || !isTaskIdleCmd(c.Config.Cmd) {
		return fmt.Errorf("docker: start fenced: %s's main process is not the task idle script", ref)
	}
	if err := d.FenceProxy(ctx, ref); err != nil {
		return err
	}
	if err := checkAgentBindSources(c); err != nil {
		return err
	}
	if _, err := d.cli.ContainerStart(ctx, ref, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("docker: start fenced: start %s: %w", ref, err)
	}
	nets, _, err := d.agentEndpoints(ctx, ref)
	if err == nil && len(nets) == 0 {
		return nil
	}
	timeout := int(stopTimeout.Seconds())
	if _, serr := d.cli.ContainerStop(ctx, ref, client.ContainerStopOptions{Timeout: &timeout}); serr != nil && !isNotFound(serr) {
		slog.Warn("docker: start fenced: the container did not stop again", "ref", ref, "err", serr)
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("docker: start fenced: %s came back on %s", ref, strings.Join(nets, ", "))
}

// isNotConnected detects the daemon's "container is not connected to the network" refusal of a disconnect.
func isNotConnected(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "is not connected")
}

// isNameConflict detects a create refused because its name is taken.
func isNameConflict(err error) bool {
	return err != nil && !errors.Is(err, errKeyUnsettled) && (errdefs.IsConflict(err) || strings.Contains(err.Error(), "is already in use"))
}

// errKeyUnsettled marks a failed proxy create whose decision sink key could not be settled. No retry can hand the
// run a key of its own while that one is the run's producer, so the failure is never a name conflict to retry.
var errKeyUnsettled = errors.New("docker: the sink key of a proxy whose create failed is not settled")

// errProducerUnread marks a proxy with no labelSinkKey whose run record cannot be read: its producer is not known.
var errProducerUnread = errors.New("docker: the sink key of the run's proxy cannot be read")

// proxyAt inspects the run's proxy by its name and answers the container id it found ("" for none), the
// policy generation its label names (0 for none, or one that is not a non-negative number) and, on a runner,
// its producer in the decision sink: the key hash its labelSinkKey names. A proxy started before that label
// (by an older runnerd) answers the key the run's record held before the inspect: a revive saves its own key
// only once it has removed the proxy it found, so that key is this proxy's. No proxy, or no key either way,
// answers noProducer. Every removal and settlement that follows names the id and the producer it answered, so
// a proxy started under the same name in between is never the one removed, drained or settled (#4656).
// errProducerUnread comes with the id, the generation and noProducer, all a stop needs.
func (d *Driver) proxyAt(ctx context.Context, id uuid.UUID) (containerID string, gen int, producer string, err error) {
	var kept string
	var keptErr error
	if d.runnerMode() && d.cfg.Evidence != nil {
		kept, keptErr = d.sinkKeyHash(id)
	}
	res, err := d.cli.ContainerInspect(ctx, proxyContainerName(id), client.ContainerInspectOptions{})
	if isNotFound(err) {
		return "", 0, noProducer, nil
	}
	if err != nil {
		return "", 0, "", fmt.Errorf("docker: inspect proxy: %w", err)
	}
	if res.Container.Config != nil {
		if n, perr := strconv.Atoi(res.Container.Config.Labels[labelProxyGeneration]); perr == nil && n > 0 {
			gen = n
		}
		producer = res.Container.Config.Labels[labelSinkKey]
	}
	if producer == "" {
		if keptErr != nil {
			return res.Container.ID, gen, noProducer, fmt.Errorf("%w: %w", errProducerUnread, keptErr)
		}
		producer = cmp.Or(kept, noProducer)
	}
	return res.Container.ID, gen, producer, nil
}

// removeProxyAt is removeProxy by the container id and the producer proxyAt answered. cid "" is no proxy:
// nothing to remove, the run's relay admission ends only once its own proxy is gone too, and the producer is
// settled. A start may open the admission between the close and the remove, so a removed proxy's is ended again.
func (d *Driver) removeProxyAt(ctx context.Context, runID uuid.UUID, cid, producer string) error {
	if cid == "" {
		d.closeGoneLocalModels(ctx, runID)
	} else {
		d.closeLocalModels(runID, cid) // before the remove frees the proxy's addresses
		if err := d.removeProxyContainer(ctx, cid); err != nil && !isNotFound(err) {
			return fmt.Errorf("docker: remove proxy: %w", err)
		}
		d.closeLocalModels(runID, cid)
	}
	return d.proxyGone(ctx, runID, producer)
}

// stopProxyAt is stopProxy by the container id and the producer proxyAt answered: the graceful stop, the
// kill when that fails, then the removal, all of that container and no other, and the settlement of its
// producer and no other.
func (d *Driver) stopProxyAt(ctx context.Context, runID uuid.UUID, cid, producer string) error {
	if cid == "" {
		return d.removeProxyAt(ctx, runID, "", producer)
	}
	d.drainSink(ctx, runID, producer)
	timeout := int(stopTimeout.Seconds())
	_, err := d.cli.ContainerStop(ctx, cid, client.ContainerStopOptions{Timeout: &timeout})
	if err != nil && !isNotFound(err) {
		if _, kerr := d.cli.ContainerKill(ctx, cid, client.ContainerKillOptions{Signal: "KILL"}); kerr != nil && !isNotFound(kerr) && !isNotRunning(kerr) {
			return fmt.Errorf("docker: stop proxy: %w; kill proxy: %w", err, kerr)
		}
	}
	return d.removeProxyAt(ctx, runID, cid, producer)
}

// checkStopGeneration resolves the run's proxy for a stop or an end that acts for gen, with its producer
// (proxyAt). A proxy started for a newer generation refuses it with runner.ErrProxyGenerationNewer and
// nothing is touched; the same generation is the caller's own proxy and goes. A producer that cannot be read
// never holds up the stop: it is noProducer, and the run's next revive or its teardown settles the key.
func (d *Driver) checkStopGeneration(ctx context.Context, ref string, gen int) (runID uuid.UUID, cid, producer string, err error) {
	runID, err = d.proxyRunID(ctx, ref)
	if err != nil {
		return uuid.Nil, "", "", err
	}
	cid, have, producer, err := d.proxyAt(ctx, runID)
	if err != nil && !errors.Is(err, errProducerUnread) {
		return uuid.Nil, "", "", err
	}
	if have > gen {
		return uuid.Nil, "", "", fmt.Errorf("%w: it is for generation %d, this call is for %d", runner.ErrProxyGenerationNewer, have, gen)
	}
	if err != nil {
		slog.WarnContext(ctx, "docker: the stop drains and settles no decision sink key",
			slog.String("run_id", runID.String()), slog.Any("err", err))
	}
	return runID, cid, producer, nil
}

// StopProxyAt is StopProxy that acts for policy generation gen (runner.ProxyGenerationStopper): gen 0 is
// StopProxy. Otherwise a proxy started for a newer generation is left running, and the proxy it stops is
// the one it inspected.
func (d *Driver) StopProxyAt(ctx context.Context, ref string, gen int) error {
	if gen == 0 {
		return d.StopProxy(ctx, ref)
	}
	runID, cid, producer, err := d.checkStopGeneration(ctx, ref, gen)
	if err != nil {
		return err
	}
	err = d.stopProxyAt(ctx, runID, cid, producer)
	if err == nil {
		return nil
	}
	// Fail closed as StopProxy does: a proxy that would not go costs the agent its run.
	timeout := int(stopTimeout.Seconds())
	if _, aerr := d.cli.ContainerStop(ctx, ref, client.ContainerStopOptions{Timeout: &timeout}); aerr != nil && !isNotFound(aerr) {
		return errors.Join(err, fmt.Errorf("docker: stop agent: %w", aerr))
	}
	return err
}

// EndSandboxAt is EndSandbox that acts for policy generation gen (runner.ProxyGenerationStopper): gen 0 is
// EndSandbox. Otherwise a proxy started for a newer generation refuses the end and nothing is touched; the
// proxy it removes is the one it inspected.
func (d *Driver) EndSandboxAt(ctx context.Context, ref string, gen int) (endErr error) {
	if gen == 0 {
		return d.EndSandbox(ctx, ref)
	}
	runID, cid, producer, err := d.checkStopGeneration(ctx, ref, gen)
	if err != nil {
		return err
	}
	wipeErr := d.wipeAWSCaches(ctx, ref)
	left := d.endVMGuest(ctx, ref)
	defer func() { endErr = endAnswer(endErr, left()) }()
	timeout := int(stopTimeout.Seconds())
	if _, err := d.cli.ContainerStop(ctx, ref, client.ContainerStopOptions{Timeout: &timeout}); err != nil && !isNotFound(err) {
		return fmt.Errorf("docker: stop agent: %w", err)
	}
	if err := d.stopProxyAt(ctx, runID, cid, producer); err != nil {
		return err
	}
	return wipeErr
}

// endVMGuest is a VM's part of a lease end: it asks the guest to power down and answers what to run once the
// QEMU container and the proxy have had their stop. That removes the VM's sidecars and reports what is left (a
// sidecar that would not go, a macOS VM not known to have stopped), so the end is retried until it converges.
// A Linux VM this runner can no longer reach loses its sidecars all the same, by the run's id. A ref the engine
// could not say is a VM or not is asked again then; still not known, the end is not answered as done.
func (d *Driver) endVMGuest(ctx context.Context, ref string) (left func() error) {
	v, err := d.vmLookup(ctx, ref)
	if v != nil {
		d.vmPowerdown(ctx, v, ref)
	}
	return func() error {
		runID, idErr := d.proxyRunID(ctx, ref)
		if idErr != nil {
			return nil // the end itself fails on it (stopProxy)
		}
		if v == nil && err != nil && !errors.Is(err, errVMUnreachable) {
			v, err = d.vmLookup(ctx, ref)
		}
		if v == nil && !errors.Is(err, errVMUnreachable) {
			return errors.Join(err, d.macVMStopUnconfirmed(runID))
		}
		return errors.Join(d.removeVMSidecars(ctx, runID), d.macVMStopUnconfirmed(runID))
	}
}

// removeProxyForReplace removes the run's proxy ahead of a replacement that acts for policy generation gen.
// With gen > 0, a proxy whose label is gen or newer refuses it with runner.ErrProxyGenerationNewer before
// anything is touched, the drain included. What it removes, and the producer it settles, is the container
// it inspected: a proxy started under the same name since is not it. A failed remove is
// runner.ErrProxyReplaceFailed, as a failed removeProxy was; the inspect and the refusal are not, for
// nothing was removed.
func (d *Driver) removeProxyForReplace(ctx context.Context, id uuid.UUID, gen int) error {
	cid, have, producer, err := d.proxyAt(ctx, id)
	if err != nil {
		return fmt.Errorf("docker: replace proxy: %w", err)
	}
	if gen > 0 && have >= gen {
		return fmt.Errorf("%w: it is for generation %d, this replace is for %d", runner.ErrProxyGenerationNewer, have, gen)
	}
	d.drainSink(ctx, id, producer)
	if cid == "" {
		// No proxy runs under a key the run's record may still hold (a start that failed after it was handed
		// over), and the sink hands the run to this revive's key only once that one is settled.
		producer = ""
	}
	// The run's local model admission goes whatever proxy it was opened for: this revive starts the run's only
	// proxy, so that one is the proxy it removes or one already gone, whose addresses another container can get.
	d.closeLocalModels(id, "")
	// A failed remove may still have removed it.
	if err := d.removeProxyAt(ctx, id, cid, producer); err != nil {
		return fmt.Errorf("%w: %w", runner.ErrProxyReplaceFailed, err)
	}
	return nil
}

// noteStrandedProxy keeps attempt as the unstarted proxy runID's failed replace made and removeOwnUnstartedProxy
// could not remove, so the run's next replace removes that container, and only it, before it judges the name.
func (d *Driver) noteStrandedProxy(runID uuid.UUID, attempt string) {
	d.reviveMu.Lock()
	defer d.reviveMu.Unlock()
	if d.strandedProxies == nil {
		d.strandedProxies = map[uuid.UUID]string{}
	}
	d.strandedProxies[runID] = attempt
}

// removeStrandedProxy removes the proxy noteStrandedProxy kept for runID while it is still that attempt's and never
// started (removeOwnUnstartedProxy), and forgets the attempt once that is settled. Any other proxy under the name is
// left alone. A failure keeps the attempt for the next replace, and this one goes on: a leftover that still holds
// the name is refused as any proxy at the replace's generation is.
func (d *Driver) removeStrandedProxy(runID uuid.UUID) {
	d.reviveMu.Lock()
	attempt, ok := d.strandedProxies[runID]
	d.reviveMu.Unlock()
	if !ok || d.removeOwnUnstartedProxy(runID, attempt) != nil {
		return
	}
	d.reviveMu.Lock()
	delete(d.strandedProxies, runID)
	d.reviveMu.Unlock()
}

// removeOwnUnstartedProxy removes the proxy under runID's name only when attempt's own create made it and it never
// started: a create that errored after the daemon made the container. Such a container carries the attempt's
// generation, so left in place it would read as a real replacement (a retry's name conflict is refused as
// runner.ErrProxyGenerationNewer) and block every retry at that generation. A proxy that started (kept for its logs)
// or that another attempt made is left alone, and no proxy under the name is nothing to do. The create already
// settled its sink key, so none is settled here. It runs on a bound of its own, for ctx may be the very thing that
// ended the create.
func (d *Driver) removeOwnUnstartedProxy(runID uuid.UUID, attempt string) error {
	ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
	defer cancel()
	res, err := d.cli.ContainerInspect(ctx, proxyContainerName(runID), client.ContainerInspectOptions{})
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("docker: inspect the proxy a failed create may have made: %w", err)
	}
	c := res.Container
	if c.Config == nil || c.Config.Labels[labelProxyAttempt] != attempt || c.State == nil || c.State.Status != "created" {
		return nil
	}
	if _, err := d.cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true}); err != nil && !isNotFound(err) {
		return fmt.Errorf("docker: remove the proxy a failed create made: %w", err)
	}
	return nil
}
