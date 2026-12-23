// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"errors"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// createsThenErrors is a daemon that makes the proxy container and then answers the create with an error, for the next
// times creates, and refuses a create whose name is held, as a daemon does.
type createsThenErrors struct {
	*fakeDocker
	name  string
	times int
}

func (c *createsThenErrors) ContainerCreate(ctx context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	if o.Name != c.name {
		return c.fakeDocker.ContainerCreate(ctx, o)
	}
	c.mu.Lock()
	held := c.containers[o.Name]
	conflict := held != nil && !held.removed
	c.mu.Unlock()
	if conflict {
		return client.ContainerCreateResult{}, fakeConflict{msg: "Conflict. The container name \"/" + o.Name + "\" is already in use"}
	}
	if c.times > 0 {
		c.times--
		_, _ = c.fakeDocker.ContainerCreate(ctx, o)
		return client.ContainerCreateResult{}, errors.New("daemon: the create did not answer")
	}
	return c.fakeDocker.ContainerCreate(ctx, o)
}

// A revive whose proxy create errors after the daemon made the container has removed the old proxy, so a failure
// is runner.ErrProxyReplaceFailed (no proxy serves) and never the newer-generation refusal a kept proxy gets. The
// unstarted container it made does not block the retry: its own retry within the call, or a later revive at the same
// generation, starts the proxy.
func TestReplaceProxyHashedAt_ACreateThatErrorsAfterMakingTheProxy(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	w := &createsThenErrors{fakeDocker: f, name: proxyContainerName(testSpec().RunID)}
	d := newWithClient(w, Config{ProxyImage: "wardyn-proxy:dev"})
	ctx := context.Background()
	sb, err := d.CreateSandbox(ctx, testSpec())
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	live := func() *createdContainer {
		f.mu.Lock()
		defer f.mu.Unlock()
		if c := f.containers[w.name]; c != nil && !c.removed {
			return c
		}
		return nil
	}

	// Every create errors after making the container: the revive fails with the old proxy gone, and leaves none behind.
	w.times = 100
	_, err = d.ReplaceProxyHashedAt(ctx, sb.Ref, renderedTestConfig(t, "fresh"), 2)
	if !errors.Is(err, runner.ErrProxyReplaceFailed) || errors.Is(err, runner.ErrProxyGenerationNewer) || runner.RefusedForNewerGeneration(err) {
		t.Fatalf("a revive whose create errored after making the proxy = %v; want runner.ErrProxyReplaceFailed, not the kept proxy's refusal", err)
	}
	if c := live(); c != nil {
		t.Fatalf("the failed revive left the unstarted proxy %q (generation %q) behind", c.name, c.cfg.Labels[labelProxyGeneration])
	}

	// A later revive at the same generation starts the proxy.
	w.times = 0
	if _, err := d.ReplaceProxyHashedAt(ctx, sb.Ref, renderedTestConfig(t, "fresh"), 2); err != nil {
		t.Fatalf("the retry at the same generation = %v; want it to start the proxy", err)
	}
	if c := live(); c == nil || c.cfg.Labels[labelProxyGeneration] != "2" {
		t.Fatalf("after the retry the proxy is %+v; want a running proxy for generation 2", c)
	}

	// One errored create, then the daemon answers: the call removes its own leftover and starts the proxy itself.
	w.times = 1
	if _, err := d.ReplaceProxyHashedAt(ctx, sb.Ref, renderedTestConfig(t, "fresh"), 3); err != nil {
		t.Fatalf("a revive whose first create errored after making the proxy = %v; want its retry to start it", err)
	}
	if c := live(); c == nil || c.cfg.Labels[labelProxyGeneration] != "3" {
		t.Fatalf("the proxy is %+v; want one for generation 3", c)
	}
}

// A proxy another attempt made under the name, not started, is not the one a failed create removes.
func TestRemoveOwnUnstartedProxy_LeavesAnotherAttemptsProxy(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newTestDriver(f)
	sb, err := d.CreateSandbox(context.Background(), testSpec())
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	name := proxyContainerName(testSpec().RunID)
	f.mu.Lock()
	c := f.containers[name]
	c.cfg.Labels[labelProxyAttempt] = "another"
	c.state.Status = "created"
	f.mu.Unlock()
	if err := d.removeOwnUnstartedProxy(testSpec().RunID, "mine"); err != nil {
		t.Fatalf("removeOwnUnstartedProxy = %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if c.removed {
		t.Fatalf("a proxy another attempt made was removed (agent %s)", sb.Ref)
	}
}

// A proxy this attempt made that started and then exited is kept for its logs: only one that never started is removed.
func TestRemoveOwnUnstartedProxy_KeepsAStartedProxyOfItsOwn(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newTestDriver(f)
	if _, err := d.CreateSandbox(context.Background(), testSpec()); err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	f.mu.Lock()
	c := f.containers[proxyContainerName(testSpec().RunID)]
	c.cfg.Labels[labelProxyAttempt] = "mine"
	c.state = &container.State{Status: "exited", ExitCode: 1}
	f.mu.Unlock()
	if err := d.removeOwnUnstartedProxy(testSpec().RunID, "mine"); err != nil {
		t.Fatalf("removeOwnUnstartedProxy = %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if c.removed {
		t.Fatal("a proxy of this attempt that started and exited was removed; want it kept for its logs")
	}
}

// takenThenUnreadable is takenNameDocker whose proxy inspect fails once the name is taken: the failed create's own
// cleanup reads the name, and the retry's look again cannot.
type takenThenUnreadable struct {
	*takenNameDocker
	seen int // proxy inspects since the name was taken; -1 until then
}

func (s *takenThenUnreadable) ContainerCreate(ctx context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	res, err := s.takenNameDocker.ContainerCreate(ctx, o)
	if isNameConflict(err) {
		s.seen = 0
	}
	return res, err
}

func (s *takenThenUnreadable) ContainerInspect(ctx context.Context, id string, o client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	if id == s.name && s.seen >= 0 {
		if s.seen++; s.seen == 2 {
			return client.ContainerInspectResult{}, errors.New("fake: inspect: daemon busy")
		}
	}
	return s.takenNameDocker.ContainerInspect(ctx, id, o)
}

// A revive that removed the old proxy, lost the name and then cannot inspect what holds it has no proxy known to
// serve: the failure is runner.ErrProxyReplaceFailed, not a plain error that reads as the old proxy kept.
func TestReplaceProxyHashedAt_AnUnreadableNameAfterTheRemoveIsAFailedReplace(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	w := &takenThenUnreadable{takenNameDocker: &takenNameDocker{fakeDocker: f, name: proxyContainerName(testSpec().RunID)}, seen: -1}
	d := newWithClient(w, Config{ProxyImage: "wardyn-proxy:dev"})
	ctx := context.Background()
	sb, err := d.CreateSandbox(ctx, testSpec())
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	w.taker = &createdContainer{name: w.name, id: "other-proxy", cfg: &container.Config{Labels: map[string]string{}},
		host:  &container.HostConfig{NetworkMode: container.NetworkMode(internalNetName(testSpec().RunID))},
		state: &container.State{Status: "running", Running: true}}
	_, err = d.ReplaceProxyHashedAt(ctx, sb.Ref, renderedTestConfig(t, "fresh"), 2)
	if !errors.Is(err, runner.ErrProxyReplaceFailed) || errors.Is(err, runner.ErrProxyGenerationNewer) {
		t.Fatalf("a revive whose retry could not inspect the name = %v; want runner.ErrProxyReplaceFailed", err)
	}
}

// The unstarted proxy a failed replace made and could not remove is that attempt's to remove at the run's next
// replace, which then starts at the same generation. A proxy another attempt made is not removed for it.
func TestReplaceProxyHashedAt_RemovesTheUnstartedProxyItsFailedAttemptLeft(t *testing.T) {
	for _, own := range []bool{true, false} {
		f := newFakeDocker()
		f.images["busybox:latest"] = true
		d := newTestDriver(f)
		ctx := context.Background()
		sb, err := d.CreateSandbox(ctx, testSpec())
		if err != nil {
			t.Fatalf("CreateSandbox: %v", err)
		}
		name := proxyContainerName(testSpec().RunID)
		f.mu.Lock()
		c := f.containers[name]
		c.cfg.Labels[labelProxyAttempt] = "left"
		c.cfg.Labels[labelProxyGeneration] = "2"
		c.state = &container.State{Status: "created"}
		f.mu.Unlock()
		if own {
			d.noteStrandedProxy(testSpec().RunID, "left")
		} else {
			d.noteStrandedProxy(testSpec().RunID, "another")
		}
		_, err = d.ReplaceProxyHashedAt(ctx, sb.Ref, renderedTestConfig(t, "fresh"), 2)
		f.mu.Lock()
		removed := c.removed
		f.mu.Unlock()
		if own && (err != nil || !removed) {
			t.Fatalf("the replace after its attempt's leftover = %v, leftover removed %v; want the leftover removed and the proxy started", err, removed)
		}
		if !own && (!errors.Is(err, runner.ErrProxyGenerationNewer) || removed) {
			t.Fatalf("the replace beside another attempt's proxy = %v, removed %v; want the newer-generation refusal and nothing removed", err, removed)
		}
	}
}
