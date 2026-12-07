// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/jsonstream"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
)

// fakeNotFound is a Docker-shaped not-found error: the driver's isNotFound now
// classifies via containerd errdefs.IsNotFound, which recognizes any error
// implementing the NotFound() marker method (the same shape the moby v29 client
// returns for a 404).
type fakeNotFound struct{ msg string }

func (e fakeNotFound) Error() string { return e.msg }
func (e fakeNotFound) NotFound()     {}

// fakePullResponse adapts an io.ReadCloser to client.ImagePullResponse (the v29
// ImagePull return type). Wait reads the JSON progress stream and returns an error message in it, as
// the real client does; the progress iterator is an inert no-op.
type fakePullResponse struct{ io.ReadCloser }

func (fakePullResponse) JSONMessages(context.Context) iter.Seq2[jsonstream.Message, error] {
	return nil
}
func (r fakePullResponse) Wait(context.Context) error {
	dec := json.NewDecoder(r)
	for {
		var m jsonstream.Message
		if err := dec.Decode(&m); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if m.Error != nil {
			return errors.New(m.Error.Message)
		}
	}
}

// fakeJoinedNetIP is the address ContainerInspect reports on a network a
// container joined through NetworkConnect.
const fakeJoinedNetIP = "172.30.0.9"

// fakeMCPHost is the host program a fake MCP proxy's image carries at mcpHostImagePath.
const fakeMCPHost = "\x7fELF fake wardyn-mcp-host"

// fakeExec records one ExecCreate.
type fakeExec struct {
	cmd     []string
	user    string
	env     []string
	running bool
}

// createdContainer records a ContainerCreate call for assertions.
type createdContainer struct {
	name string
	cfg  *container.Config
	host *container.HostConfig
	net  *network.NetworkingConfig
	// connectedTo lists networks NetworkConnect attached this container to,
	// in order.
	connectedTo []string
	// cut lists networks NetworkDisconnect took the container off: an endpoint that is gone stays gone.
	cut map[string]bool
	// connectedIPs is the address a NetworkConnect pinned on each network it named one for.
	connectedIPs map[string]netip.Addr
	// id, when set, is the id inspect reports for the container (the name's other face, as a daemon has two).
	id      string
	state   *container.State
	removed bool
	// forceRemoved records whether the removal asked for Force, which a
	// container that may be running needs.
	forceRemoved bool
	// removedVolumes records whether the removal asked for the container's anonymous volumes to go.
	removedVolumes bool
}

// fakeDocker is an in-memory dockerAPI for unit tests. It is concurrency-safe
// because the Runner contract requires concurrent safety.
type fakeDocker struct {
	mu sync.Mutex

	// inspectFailures is how many more ContainerInspect calls fail outright.
	inspectFailures int
	// stopFailures is how many more ContainerStop calls on a container fail with a cancelled context.
	stopFailures map[string]int

	info      system.Info
	infoCalls int // Info calls made
	// pingErr is what Ping answers; pingBlock makes it wait for ctx instead.
	pingErr   error
	pingBlock bool

	images map[string]bool // ref -> present
	// imageArch is the architecture ImageInspect reports per ref; absent = "" (unknown).
	imageArch map[string]string
	// imageMeta overlays RepoDigests, Os, Variant and Descriptor on the ImageInspect result per ref.
	imageMeta map[string]image.InspectResponse
	// imageIDs is the image ID ImageInspect reports per ref; absent = the ref itself.
	imageIDs map[string]string

	networks map[string]client.NetworkCreateOptions // name -> opts (id == name here)
	// subnets is each network's IPv4 subnet: the one its create asked for, or
	// else the first free 10.N.0.0/16 from N=88, as the daemon picks one. A
	// create asking for a subnet another network holds fails on the overlap.
	subnets map[string]netip.Prefix
	// netCreated is when each network was created (NetworkList's Created), so a
	// sweep test can backdate one; networkLists counts NetworkList calls.
	netCreated   map[string]time.Time
	networkLists int
	// onNetworkCreate, when set, runs INSIDE NetworkCreate before the network
	// is recorded, so a test can have another network take a subnet first.
	// Called without f.mu held.
	onNetworkCreate func(name string, opts client.NetworkCreateOptions)
	// onNetworkRemove, when set, runs INSIDE NetworkRemove with the caller's context, before the network is
	// removed, and a non-nil error it returns is the removal's answer: a test can hold a removal until its
	// context ends, as a daemon that never answers does. Called without f.mu held.
	onNetworkRemove func(ctx context.Context, networkID string) error

	containers map[string]*createdContainer // id (== name) -> record

	// disconnects records every NetworkDisconnect as network/container; failDisconnect names the networks
	// whose disconnect fails outright.
	disconnects    []string
	failDisconnect map[string]bool

	// stats is the canned ContainerStats body per container id; statsCalls records every read's options.
	stats      map[string]container.StatsResponse
	statsCalls []client.ContainerStatsOptions

	// stdin is what was written to each container's stdin through
	// ContainerAttach (the proxy's config, #1176), by container id; attached
	// lists every attach in order, with started showing whether the container
	// had already been started when it was made.
	stdin    map[string][]byte
	attached []fakeAttach

	// startedNames records every ContainerStart in order, and SURVIVES rollback
	// (unlike containers, which a rollback removes). Lets a test prove a container
	// was never started, not merely started-then-reaped.
	startedNames []string
	// copies records every CopyToContainer, in order and interleaved with
	// startedNames by way of copiedBeforeStart: the managed-file contract is
	// not "the archive was sent" but "the archive was sent BEFORE the agent
	// could run", and only the ordering proves that.
	copies []fakeCopy
	// failCopyToContainer makes every CopyToContainer fail, so a test can prove
	// the sandbox is torn down rather than started without its ceiling.
	failCopyToContainer bool
	// existingPaths are the in-container paths ContainerStatPath reports as
	// present; every other path is not-found, as a fresh image's is.
	existingPaths map[string]bool
	// imageUsers is each image's USER, merged into a created container's
	// config when the create leaves User empty, as the daemon does.
	imageUsers map[string]string
	// etcDir is the /etc entry CopyFromContainer reports (nil: a root-owned
	// 0755 directory), and passwd is /etc/passwd's content ("" : absent).
	etcDir *tar.Header
	passwd string
	// runDir is the /run entry CopyFromContainer reports (nil: absent, as in
	// an image that ships no /run).
	runDir *tar.Header
	// teamSeedVolume is what CopyFromContainer reports at teamDriveSeedTarget
	// (nil: one empty directory, as a fresh volume reads).
	teamSeedVolume []*tar.Header
	// onCopyFrom, when set, runs at the start of every CopyFromContainer
	// (outside the lock), so a test can hold concurrent readers at a barrier.
	onCopyFrom func(id, path string)
	// imageVolumes is each image's VOLUME declarations: merged into a created
	// container's Config.Volumes and reported in its Mounts, as the daemon
	// does when it backs each with an anonymous volume.
	imageVolumes map[string][]string
	// imageEnv is each image's ENV, merged ahead of a created container's own
	// env, as the daemon does.
	imageEnv map[string][]string

	// failpoints
	failCreateContainer string   // name prefix that should fail on create
	failStartContainer  string   // name prefix that should fail on start (after a good create)
	failStartMsg        string   // that failure's text; "" is "boom: start <name>"
	failImagePull       bool     // ImagePull returns an error (image absent + unpullable)
	createWarnings      []string // Warnings the ContainerCreate response carries (e.g. a discarded resource limit)
	// createIDOverride, when set, is returned as ContainerCreate's ID instead of
	// echoing Name — a real daemon's ID is an opaque hash unrelated to the name
	// (this fake's default "id == name" is a simplification real Docker does not
	// share). The container stays looked-up-able under BOTH keys, matching a
	// real daemon accepting either as the "{id}" path param.
	createIDOverride string
	// onCreate, when set, runs INSIDE ContainerCreate (before the container is
	// recorded) so a test can interleave another driver call with an in-flight
	// create. Called without f.mu held.
	onCreate func(name string)
	// onPull, when set, runs INSIDE ImagePull so a test can prove the "this is
	// downloading" report reached the caller BEFORE the call that blocks rather
	// than after it, which is the whole value of the report. Called without
	// f.mu held.
	onPull func(ref string)
	// execInspectErrs / waitErrs make the next N ExecInspectRaw / ContainerWait
	// probes fail with a transient (non-not-found) error, modelling a daemon blip.
	execInspectErrs int
	waitErrs        int
	// execExitCode is reported once execInspectErrs is exhausted; when
	// execExited is true ExecInspectRaw reports the process as finished.
	execExitCode int
	execExited   bool
	// inspectHonorsCtx makes ExecInspectRaw fail on an ended context, as the real
	// client does.
	inspectHonorsCtx bool
	// execUnstarted makes the next N ExecInspectRaw probes report an exec the
	// daemon has created but not started: not running, a null exit code, no pid.
	execUnstarted int
	// execStartRefused reports a start the daemon refused (binary missing, not
	// executable): finished with execExitCode and no pid.
	execStartRefused bool
	// execPIDZeroedOnExit models Podman's Docker-compatible API, which zeroes
	// an exec's pid when it exits (and always sends an exit code).
	execPIDZeroedOnExit bool
	// execInspects counts the exec inspects served.
	execInspects int
	// networkCreateErr fails every NetworkCreate.
	networkCreateErr error
	// execGone is an exec id ExecInspectRaw reports as not-found (the authoritative
	// "it is really gone", as opposed to the transient execInspectErrs blip).
	execGone string

	lastExecCmd []string // argv of the most recent exec
	// execLog records every exec created, in order, with whether its container was running then.
	execLog []fakeExec
	// execCreateErr, when set, is every ExecCreate's answer for a container that exists.
	execCreateErr error
	// lastExecOpts records the full ExecCreateOptions of the most recent exec
	// (lastExecCmd predates this and stays as the narrow, common-case reader),
	// so a test can also assert TTY/Env were passed through correctly.
	lastExecOpts client.ExecCreateOptions
	// lastResize records the most recent ExecResize options so attach
	// tests can assert the PTY was resized.
	lastResize *client.ExecResizeOptions
	// execAttachConn, when non-nil, is returned as the hijacked connection's
	// Conn by ExecAttach INSTEAD of the default fakeConn{} — lets a test
	// script real bytes through the hijack (e.g. a stdcopy-multiplexed
	// stream, or a conn that records CloseWrite) rather than the default
	// instant-EOF stub. nil (the default) preserves every existing test's
	// behavior unchanged.
	execAttachConn net.Conn

	// volumes are the named volumes the daemon holds (name -> the create
	// options it was made with, so a test can assert the driver and labels a
	// user drive's volume carries). Pre-seed an entry to model a volume that
	// already exists.
	volumes map[string]client.VolumeCreateOptions
	// mountMakesVolumes, when set, makes a volume mount of a name this fake does not hold create that
	// volume with the mount's labels, as a real daemon does; off, a test sees only what VolumeCreate made.
	mountMakesVolumes bool
	// volumeCreates counts VolumeCreate calls, so a test can prove the SECOND
	// run against one drive creates nothing (idempotence is the contract, not
	// merely the observable end state).
	volumeCreates int
	// createConflicts names containers whose create the daemon refuses as a name already in use, for a name
	// taken between a driver's inspect and its create.
	createConflicts map[string]bool
	// apiVersion/apiVersionSet: see ClientVersion.
	apiVersion    string
	apiVersionSet bool
	// failVolumeInspect makes VolumeInspect return a NON-not-found error — the
	// "the daemon cannot say whether it exists" arm, which must fail closed
	// rather than create over the top of it.
	failVolumeInspect bool
	// volumeInspectMissesExisting makes VolumeInspect answer NOT-FOUND for a
	// volume this fake actually holds — the FIRST-RUN RACE, and the only way to
	// reach ensureDriveVolume's create-then-verify arm: two colliding drives
	// both probe before either creates, so the loser's inspect legitimately saw
	// nothing and its VolumeCreate is then handed the winner's volume.
	volumeInspectMissesExisting bool
	// failVolumeCreate makes VolumeCreate fail (quota, driver refusal).
	failVolumeCreate bool
	// volumeRemoves records every VolumeRemove call, so a test can prove a
	// REFUSED reclaim issued none at all — the assertion that matters most,
	// since the call it is refusing is irreversible.
	volumeRemoves []string
	// lastVolumeRemoveForce pins that the driver never sets Force: a forced
	// remove would pull a member's storage out from under a live agent.
	lastVolumeRemoveForce bool
	// volumeInUse names the one volume whose removal answers CONFLICT, the way
	// a real daemon refuses a volume a container still mounts.
	volumeInUse string

	// listItems is what ContainerList answers — a test seeds it to model the
	// daemon's view for SweepOrphanedSandboxes. lastListFilters/lastListAll
	// record the call, so the label-filtered All:true scan is pinnable.
	listItems       []container.Summary
	lastListFilters client.Filters
	lastListAll     bool

	// failRemove makes ContainerRemove of a name fail that many times first; inspectCalls counts
	// ContainerInspect calls per name.
	failRemove   map[string]int
	inspectCalls map[string]int
	// inspectStall makes ContainerInspect of a name wait for its context to end, that many times first.
	inspectStall map[string]int

	// probeExitCode is the exit code ContainerWait reports for a container
	// whose name carries the drive-probe prefix ("wardyn-drive-probe-") —
	// there is no real command interpreter here to run `test -r/-x` against a
	// bind mount, so a ProbeDrive test scripts the answer this way instead.
	// Zero (readable) unless a test overrides it.
	probeExitCode int64
	// archProbeExit and archProbeLog script the arch probe container's exit code and log;
	// archProbeRunning leaves it running, so its wait never returns.
	archProbeExit    int64
	archProbeLog     string
	archProbeRunning bool
	// diskProbeExit and diskProbeOut script the disk probe container's exit code and stdout.
	diskProbeExit int64
	diskProbeOut  string
	// failLogs makes ContainerLogs fail, as a log driver that keeps no logs does.
	failLogs bool

	// waitHangs makes ContainerWait answer nothing until the caller's ctx ends, and
	// pullKeepsNothing makes ImagePull succeed without storing the image (the daemon
	// dropping an in-stream pull error); both script ProbeRelay's failure shapes.
	waitHangs        bool
	pullKeepsNothing bool

	// exitAfterInspects, keyed by container name, makes ContainerInspect report
	// Running for that many calls and then flip the container to exited(1) on
	// every call after — the shape of a real wardyn-proxy that Docker already
	// reports Running (the daemon flips State.Running the INSTANT
	// ContainerStart returns) but which dies a beat later refusing its own
	// config: against a real daemon, a watch that trusted the FIRST Running
	// sighting caught that failure only ~2/10 times (F1). 0 means "already
	// exited by the first inspect". inspectCounts is this field's own
	// per-container call counter. logs pairs the same container names to what
	// ContainerLogs answers, so startProxy's exit-watch log tail is
	// exercisable.
	exitAfterInspects map[string]int
	inspectCounts     map[string]int
	logs              map[string][]byte
	// olderProxyRefuses, when set, is a config key a proxy image older than the runner does not know: a
	// proxy whose stdin carries it is exited(1) from its next inspect, logging the strict decode's refusal.
	olderProxyRefuses string
	logOpts           []client.ContainerLogsOptions // every ContainerLogs call's options, in order

	// proxyReadyDelay holds back the ready marker a started proxy prints on its attach stream, and
	// proxyNeverReady withholds it (the proxy stays up and silent). proxyReadyAt is when the marker was
	// delivered and createdAt when each container was created, so a test can order the two.
	proxyReadyDelay time.Duration
	proxyNeverReady bool
	// legacyProxyImages are proxy images from before the ready marker: they carry no label and
	// their proxy prints no marker. A tag the fake has not seen is a current image.
	legacyProxyImages map[string]bool
	// noGuestSensorImages are proxy images from before the guest sensor: ready marker only, no sensor label.
	noGuestSensorImages map[string]bool
	proxyReadyAt        time.Time
	createdAt           map[string]time.Time

	// startedAtOverride, keyed by container name, overrides ContainerStart's default (real, current-time)
	// StartedAt for that container: it simulates a daemon whose clock lags the host's, to prove
	// watchProxyExit measures its settle window from the watch's own start, never from a skewed StartedAt.
	startedAtOverride map[string]time.Time

	// exportTar is what ContainerExport streams (a VM image's filesystem); exports counts the calls.
	exportTar []byte
	exports   int
	// onStart, when set, runs as a container starts (outside the lock): a VM test's fake QEMU and
	// prep steps act on the run directory the container's mounts name.
	onStart func(c *createdContainer)
}

func (f *fakeDocker) ContainerExport(_ context.Context, id string, _ client.ContainerExportOptions) (client.ContainerExportResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.containers[id] == nil {
		return nil, fakeNotFound{msg: "no such container: " + id}
	}
	f.exports++
	return io.NopCloser(bytes.NewReader(f.exportTar)), nil
}

// ContainerList makes this fake a containerListerAPI, the narrow seam
// SweepOrphanedSandboxes type-asserts for. The label filter is RECORDED rather
// than applied: the sweep's own skips (unparseable run id, age, live run) are
// what the tests drive, and pre-filtering here would hide them.
func (f *fakeDocker) ContainerList(_ context.Context, opts client.ContainerListOptions) (client.ContainerListResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastListFilters = opts.Filters
	f.lastListAll = opts.All
	return client.ContainerListResult{Items: f.listItems}, nil
}

var _ containerListerAPI = (*fakeDocker)(nil)

func newFakeDocker() *fakeDocker {
	return &fakeDocker{
		info:       infoWithRuntimes(),
		images:     map[string]bool{},
		imageArch:  map[string]string{},
		imageMeta:  map[string]image.InspectResponse{},
		networks:   map[string]client.NetworkCreateOptions{},
		subnets:    map[string]netip.Prefix{},
		netCreated: map[string]time.Time{},
		containers: map[string]*createdContainer{},
		volumes:    map[string]client.VolumeCreateOptions{},
		stdin:      map[string][]byte{},
	}
}

// fakeAttach records one ContainerAttach.
type fakeAttach struct {
	id      string
	started bool
}

// ContainerAttach hands back a connection whose writes land in f.stdin[id] and whose reads are the
// container's stdout: for a wardyn-proxy, the ready marker (see fakeStdinConn.Read).
func (f *fakeDocker) ContainerAttach(_ context.Context, id string, opts client.ContainerAttachOptions) (client.ContainerAttachResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.containers[id]
	if c == nil || c.removed {
		return client.ContainerAttachResult{}, fakeNotFound{msg: "no such container: " + id}
	}
	f.attached = append(f.attached, fakeAttach{id: id, started: c.state != nil && c.state.Running})
	// The stream's behaviour is fixed here, under the lock, so a test changing the knobs between calls
	// cannot race a stream still being read.
	conn := &fakeStdinConn{f: f, id: id, closed: make(chan struct{}), delay: f.proxyReadyDelay, never: f.proxyNeverReady,
		legacy: c.cfg != nil && f.legacyProxyImages[c.cfg.Image]}
	return client.ContainerAttachResult{
		HijackedResponse: client.NewHijackedResponse(conn, "application/vnd.docker.raw-stream"),
	}, nil
}

// fakeStdinConn is an attach connection that records what is written to it.
type fakeStdinConn struct {
	fakeConn
	f      *fakeDocker
	id     string
	closed chan struct{}
	once   sync.Once
	sent   bool
	// delay, never and legacy are the proxy's output script, taken at attach.
	delay         time.Duration
	never, legacy bool
}

func (c *fakeStdinConn) Write(b []byte) (int, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.stdin[c.id] = append(c.f.stdin[c.id], b...)
	return len(b), nil
}

// Read is the proxy's stdout. After the config was written a proxy that stays up prints the ready
// marker (late when proxyReadyDelay is set, never when proxyNeverReady is), then the stream stays
// open until Close, as a live container's does. A proxy scripted to exit (exitAfterInspects,
// olderProxyRefuses) prints nothing and its stream ends. Any other container's stream ends at once.
func (c *fakeStdinConn) Read(p []byte) (int, error) {
	if c.sent { // the marker went out: the stream only waits for Close, and reads nothing of the fake's
		<-c.closed
		return 0, io.EOF
	}
	c.f.mu.Lock()
	ct := c.f.containers[c.id]
	_, exits := c.f.exitAfterInspects[c.id]
	refuses := c.f.olderProxyRefuses != "" && bytes.Contains(c.f.stdin[c.id], []byte(`"`+c.f.olderProxyRefuses+`"`))
	c.f.mu.Unlock()
	delay, never := c.delay, c.never
	isProxy := ct != nil && (strings.HasPrefix(ct.name, "wardyn-proxy-") || strings.HasPrefix(ct.name, "wardyn-mcp-proxy-"))
	if !isProxy || exits || refuses || c.legacy {
		return 0, io.EOF
	}
	if !c.sent && !never {
		select {
		case <-time.After(delay):
		case <-c.closed:
			return 0, io.EOF
		}
		c.sent = true
		c.f.mu.Lock()
		c.f.proxyReadyAt = time.Now()
		c.f.mu.Unlock()
		return copy(p, muxFrame(1, proxy.ReadyMarker+"\n")), nil
	}
	<-c.closed
	return 0, io.EOF
}

func (c *fakeStdinConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

func (c *fakeStdinConn) CloseWrite() error { return nil }

// stdinOf is what was written to container id's stdin.
func (f *fakeDocker) stdinOf(id string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stdin[id]
}

func (f *fakeDocker) Info(ctx context.Context, _ client.InfoOptions) (client.SystemInfoResult, error) {
	f.mu.Lock()
	f.infoCalls++
	f.mu.Unlock()
	return client.SystemInfoResult{Info: f.info}, nil
}

// Ping answers pingErr: a test sets it to make the daemon refuse, or hang until
// its ctx ends when pingBlock is set.
func (f *fakeDocker) Ping(ctx context.Context, _ client.PingOptions) (client.PingResult, error) {
	if f.pingBlock {
		<-ctx.Done()
		return client.PingResult{}, ctx.Err()
	}
	return client.PingResult{}, f.pingErr
}

func (f *fakeDocker) ImageList(ctx context.Context, opts client.ImageListOptions) (client.ImageListResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Honour the reference filter as the daemon does: one image per asked ref that
	// is present, so a ref the host lacks reads absent whatever else it holds. With
	// no reference filter every present image is listed.
	var items []image.Summary
	wanted := opts.Filters["reference"]
	for ref, present := range f.images {
		if present && (len(wanted) == 0 || wanted[ref]) {
			items = append(items, image.Summary{ID: ref})
		}
	}
	return client.ImageListResult{Items: items}, nil
}

func (f *fakeDocker) ImagePull(ctx context.Context, ref string, _ client.ImagePullOptions) (client.ImagePullResponse, error) {
	if f.onPull != nil {
		f.onPull(ref)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failImagePull {
		return nil, fmt.Errorf("registry: denied")
	}
	if !f.pullKeepsNothing {
		f.images[ref] = true
	}
	return fakePullResponse{io.NopCloser(strings.NewReader(`{"status":"pulled"}`))}, nil
}

func (f *fakeDocker) ImageInspect(ctx context.Context, imageID string, _ ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.images[imageID] {
		m := f.imageMeta[imageID]
		resp := image.InspectResponse{ID: f.imageIDFor(imageID), Architecture: f.imageArch[imageID],
			RepoDigests: m.RepoDigests, Os: m.Os, Variant: m.Variant, Descriptor: m.Descriptor}
		if !f.legacyProxyImages[imageID] {
			resp.Config = &dockerspec.DockerOCIImageConfig{}
			resp.Config.Labels = map[string]string{proxyReadyLabel: "1"}
			if !f.noGuestSensorImages[imageID] {
				resp.Config.Labels[proxyGuestSensorLabel] = "1"
			}
		}
		if vols := f.imageVolumes[imageID]; len(vols) > 0 {
			if resp.Config == nil {
				resp.Config = &dockerspec.DockerOCIImageConfig{}
			}
			resp.Config.Volumes = map[string]struct{}{}
			for _, v := range vols {
				resp.Config.Volumes[v] = struct{}{}
			}
		}
		return client.ImageInspectResult{InspectResponse: resp}, nil
	}
	return client.ImageInspectResult{}, fakeNotFound{msg: "no such image: " + imageID}
}

// imageIDFor is the image ID ref names now (f.mu held).
func (f *fakeDocker) imageIDFor(ref string) string {
	if id := f.imageIDs[ref]; id != "" {
		return id
	}
	return ref
}

func (f *fakeDocker) ImageRemove(ctx context.Context, imageID string, _ client.ImageRemoveOptions) (client.ImageRemoveResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.images[imageID] {
		return client.ImageRemoveResult{}, fakeNotFound{msg: "no such image: " + imageID}
	}
	delete(f.images, imageID)
	return client.ImageRemoveResult{}, nil
}

func (f *fakeDocker) NetworkCreate(ctx context.Context, name string, opts client.NetworkCreateOptions) (client.NetworkCreateResult, error) {
	f.mu.Lock()
	hook := f.onNetworkCreate
	f.mu.Unlock()
	if hook != nil {
		hook(name, opts)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.networkCreateErr != nil {
		return client.NetworkCreateResult{}, f.networkCreateErr
	}
	var subnet netip.Prefix
	if opts.IPAM != nil && len(opts.IPAM.Config) > 0 {
		subnet = opts.IPAM.Config[0].Subnet
		for other, held := range f.subnets {
			if held == subnet {
				return client.NetworkCreateResult{}, fmt.Errorf("invalid pool request: Pool overlaps with other one on this address space (%s)", other)
			}
		}
	} else {
		for n := 88; !subnet.IsValid() || slices.Contains(slices.Collect(maps.Values(f.subnets)), subnet); n++ {
			subnet = netip.PrefixFrom(netip.AddrFrom4([4]byte{10, byte(n), 0, 0}), 16)
		}
	}
	f.networks[name] = opts
	f.subnets[name] = subnet
	f.netCreated[name] = time.Now()
	return client.NetworkCreateResult{ID: name}, nil
}

// NetworkList answers every network, its labels, creation time and subnet. Like
// ContainerList, the filter is not applied: the sweep's own label checks are
// what the tests drive.
func (f *fakeDocker) NetworkList(_ context.Context, _ client.NetworkListOptions) (client.NetworkListResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.networkLists++
	var res client.NetworkListResult
	for name, opts := range f.networks {
		var n network.Summary
		n.Name, n.ID, n.Labels, n.Created = name, name, opts.Labels, f.netCreated[name]
		n.IPAM.Config = []network.IPAMConfig{{Subnet: f.subnets[name]}}
		res.Items = append(res.Items, n)
	}
	return res, nil
}

func (f *fakeDocker) NetworkInspect(ctx context.Context, networkID string, _ client.NetworkInspectOptions) (client.NetworkInspectResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.networks[networkID]; !ok {
		return client.NetworkInspectResult{}, fakeNotFound{msg: "no such network: " + networkID}
	}
	opts := f.networks[networkID]
	var res client.NetworkInspectResult
	res.Network.Name = networkID
	res.Network.Labels = opts.Labels
	res.Network.IPAM.Config = []network.IPAMConfig{{Subnet: f.subnets[networkID]}}
	// What the create asked for, as a daemon reports it back.
	res.Network.Internal, res.Network.Options = opts.Internal, opts.Options
	res.Network.EnableIPv6 = opts.EnableIPv6 != nil && *opts.EnableIPv6
	return res, nil
}

// refusePinWithoutSubnet reproduces Docker Engine 28's create-time rule
// (moby daemon/container_operations.go validateEndpointIPAddress): an endpoint
// pinned to an IPv4 address is refused on a network whose create named no
// subnet. Engine 29 accepts it, which is why a real Docker Desktop cannot show it.
func (f *fakeDocker) refusePinWithoutSubnet(nc *network.NetworkingConfig) error {
	if nc == nil {
		return nil
	}
	for name, ep := range nc.EndpointsConfig {
		opts, known := f.networks[name]
		if !known || ep == nil || ep.IPAMConfig == nil || !ep.IPAMConfig.IPv4Address.IsValid() {
			continue
		}
		if opts.IPAM == nil || len(opts.IPAM.Config) == 0 {
			return errors.New("invalid endpoint settings:\nuser specified IP address is supported only when connecting to networks with user configured subnets")
		}
	}
	return nil
}

func (f *fakeDocker) NetworkConnect(ctx context.Context, networkID string, opts client.NetworkConnectOptions) (client.NetworkConnectResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.containers[opts.Container]
	if c == nil {
		return client.NetworkConnectResult{}, fakeNotFound{msg: "no such container: " + opts.Container}
	}
	c.connectedTo = append(c.connectedTo, networkID)
	if ep := opts.EndpointConfig; ep != nil && ep.IPAMConfig != nil && ep.IPAMConfig.IPv4Address.IsValid() {
		if c.connectedIPs == nil {
			c.connectedIPs = map[string]netip.Addr{}
		}
		c.connectedIPs[networkID] = ep.IPAMConfig.IPv4Address
	}
	return client.NetworkConnectResult{}, nil
}

// endpoint is the container's create-time endpoint settings on the network, nil when it has none.
func (c *createdContainer) endpoint(name string) *network.EndpointSettings {
	if c.net == nil {
		return nil
	}
	return c.net.EndpointsConfig[name]
}

// onNet says whether the container has an endpoint on the network now: its primary NetworkMode, an
// explicit endpoint, or one NetworkConnect added, less what NetworkDisconnect took away.
func (c *createdContainer) onNet(name string) bool {
	if c.cut[name] {
		return false
	}
	if c.host != nil && string(c.host.NetworkMode) == name {
		return true
	}
	if c.net != nil {
		if _, ok := c.net.EndpointsConfig[name]; ok {
			return true
		}
	}
	return slices.Contains(c.connectedTo, name)
}

// NetworkDisconnect takes the container off the network, and answers the daemon's "is not connected" for one
// it is not on. A cut endpoint is not brought back by a start.
func (f *fakeDocker) NetworkDisconnect(ctx context.Context, networkID string, opts client.NetworkDisconnectOptions) (client.NetworkDisconnectResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.disconnects = append(f.disconnects, networkID+"/"+opts.Container)
	if f.failDisconnect[networkID] {
		return client.NetworkDisconnectResult{}, errors.New("fake: disconnect: daemon busy")
	}
	c := f.containers[opts.Container]
	if c == nil || c.removed {
		return client.NetworkDisconnectResult{}, fakeNotFound{msg: "No such container: " + opts.Container}
	}
	if !c.onNet(networkID) {
		return client.NetworkDisconnectResult{}, fmt.Errorf("container %s is not connected to network %s", opts.Container, networkID)
	}
	if c.cut == nil {
		c.cut = map[string]bool{}
	}
	c.cut[networkID] = true
	return client.NetworkDisconnectResult{}, nil
}

func (f *fakeDocker) NetworkRemove(ctx context.Context, networkID string, _ client.NetworkRemoveOptions) (client.NetworkRemoveResult, error) {
	f.mu.Lock()
	hook := f.onNetworkRemove
	f.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, networkID); err != nil {
			return client.NetworkRemoveResult{}, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.networks[networkID]; !ok {
		return client.NetworkRemoveResult{}, fakeNotFound{msg: "no such network: " + networkID}
	}
	delete(f.networks, networkID)
	delete(f.subnets, networkID)
	delete(f.netCreated, networkID)
	return client.NetworkRemoveResult{}, nil
}

// refuseUnsupportedRRO reproduces the ONE create-time rule a fake daemon has to
// carry for the drive's read-only bind to be testable at all: moby refuses a
// create whose mount asks for BindOptions.ReadOnlyForceRecursive when the
// container's RUNTIME does not declare the OCI `rro` mount option.
//
// Upstream (daemon/container_operations.go, verbatim in shape):
//
//	if rroErr := supportsRecursivelyReadOnly(daemonCfg, c.HostConfig.Runtime); rroErr != nil {
//	        rro = false
//	        if m.ReadOnlyForceRecursive { return rroErr }
//	}
//
// Without this the fake accepts every create and the gVisor case — every
// read-only share drive on this product's own default confinement floor —
// grades green here while failing on any real host that has runsc.
func (f *fakeDocker) refuseUnsupportedRRO(host *container.HostConfig) error {
	if host == nil {
		return nil
	}
	for _, m := range host.Mounts {
		if m.BindOptions == nil || !m.BindOptions.ReadOnlyForceRecursive {
			continue
		}
		if !runtimeSupportsRecursiveReadOnly(f.info, host.Runtime) {
			rt := host.Runtime
			if rt == "" {
				rt = f.info.DefaultRuntime
			}
			return fmt.Errorf("rro is not supported by runtime %q", rt)
		}
	}
	return nil
}

func (f *fakeDocker) ContainerCreate(ctx context.Context, opts client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	f.mu.Lock()
	hook := f.onCreate
	f.mu.Unlock()
	if hook != nil {
		hook(opts.Name)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	name := opts.Name
	delete(f.stdin, name) // a new container under the name has an empty stdin
	if f.failCreateContainer != "" && strings.HasPrefix(name, f.failCreateContainer) {
		return client.ContainerCreateResult{}, fmt.Errorf("boom: create %s", name)
	}
	if f.createConflicts[name] {
		return client.ContainerCreateResult{}, fakeConflict{msg: "Conflict. The container name \"/" + name + "\" is already in use"}
	}
	if err := f.refuseUnsupportedRRO(opts.HostConfig); err != nil {
		return client.ContainerCreateResult{}, err
	}
	if err := f.refusePinWithoutSubnet(opts.NetworkingConfig); err != nil {
		return client.ContainerCreateResult{}, err
	}
	cfg := opts.Config
	if u := f.imageUsers[cfg.Image]; u != "" && cfg.User == "" {
		merged := *cfg
		merged.User = u
		cfg = &merged
	}
	if env := f.imageEnv[cfg.Image]; len(env) > 0 {
		merged := *cfg
		merged.Env = append(slices.Clone(env), cfg.Env...)
		cfg = &merged
	}
	if vols := f.imageVolumes[cfg.Image]; len(vols) > 0 {
		merged := *cfg
		merged.Volumes = maps.Clone(cfg.Volumes)
		if merged.Volumes == nil {
			merged.Volumes = map[string]struct{}{}
		}
		for _, v := range vols {
			merged.Volumes[v] = struct{}{}
		}
		cfg = &merged
	}
	if f.mountMakesVolumes && opts.HostConfig != nil {
		for _, m := range opts.HostConfig.Mounts {
			if _, held := f.volumes[m.Source]; m.Type == mount.TypeVolume && !held {
				v := client.VolumeCreateOptions{Name: m.Source, Driver: driveVolumeDriver}
				if m.VolumeOptions != nil {
					v.Labels = m.VolumeOptions.Labels
				}
				f.volumes[m.Source] = v
			}
		}
	}
	c := &createdContainer{
		name:  name,
		cfg:   cfg,
		host:  opts.HostConfig,
		net:   opts.NetworkingConfig,
		state: &container.State{Status: "created"},
	}
	f.containers[name] = c
	if f.createdAt == nil {
		f.createdAt = map[string]time.Time{}
	}
	f.createdAt[name] = time.Now()
	id := name
	if f.createIDOverride != "" {
		id = f.createIDOverride
		f.containers[id] = c // alias: a real daemon accepts either as the "{id}" path param
	}
	// createWarnings simulates a daemon that discarded a requested limit (e.g. a
	// cgroup-v1-rootless host) — surfaced in the create response like real Moby.
	return client.ContainerCreateResult{ID: id, Warnings: f.createWarnings}, nil
}

// managedCopies is the CopyToContainer calls that are not a DNS seed's: the managed-file and secret deliveries
// into an agent, which a test of those counts without the run's resolver seed (driver_dns.go).
func (f *fakeDocker) managedCopies() []fakeCopy {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeCopy
	for _, c := range f.copies {
		if !strings.HasPrefix(c.id, dnsSeedPrefix) {
			out = append(out, c)
		}
	}
	return out
}

// fakeCopy records one CopyToContainer: which container, where, the raw
// archive bytes, and whether that container had already been started.
type fakeCopy struct {
	id         string
	dest       string
	archive    []byte
	copyUIDGID bool
	afterStart bool
}

func (f *fakeDocker) CopyToContainer(ctx context.Context, id string, opts client.CopyToContainerOptions) (client.CopyToContainerResult, error) {
	if err := ctx.Err(); err != nil {
		return client.CopyToContainerResult{}, err
	}
	body, err := io.ReadAll(opts.Content)
	if err != nil {
		return client.CopyToContainerResult{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failCopyToContainer {
		return client.CopyToContainerResult{}, fmt.Errorf("boom: copy to %s", id)
	}
	if f.containers[id] == nil {
		return client.CopyToContainerResult{}, fakeNotFound{msg: "no such container: " + id}
	}
	started := slices.Contains(f.startedNames, id)
	f.copies = append(f.copies, fakeCopy{id: id, dest: opts.DestinationPath, archive: body, copyUIDGID: opts.CopyUIDGID, afterStart: started})
	return client.CopyToContainerResult{}, nil
}

func (f *fakeDocker) ContainerStatPath(ctx context.Context, id string, opts client.ContainerStatPathOptions) (client.ContainerStatPathResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.containers[id] == nil {
		return client.ContainerStatPathResult{}, fakeNotFound{msg: "no such container: " + id}
	}
	if !f.existingPaths[opts.Path] {
		return client.ContainerStatPathResult{}, fakeNotFound{msg: "no such path: " + opts.Path}
	}
	return client.ContainerStatPathResult{}, nil
}

func (f *fakeDocker) CopyFromContainer(ctx context.Context, id string, opts client.CopyFromContainerOptions) (client.CopyFromContainerResult, error) {
	f.mu.Lock()
	hook := f.onCopyFrom
	f.mu.Unlock()
	if hook != nil {
		hook(id, opts.SourcePath)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.containers[id] == nil {
		return client.CopyFromContainerResult{}, fakeNotFound{msg: "no such container: " + id}
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	switch {
	case opts.SourcePath == "/etc":
		hdr := &tar.Header{Name: "etc/", Typeflag: tar.TypeDir, Mode: 0o755}
		if f.etcDir != nil {
			hdr = f.etcDir
		}
		_ = tw.WriteHeader(hdr)
	case opts.SourcePath == "/run" && f.runDir != nil:
		_ = tw.WriteHeader(f.runDir)
	case opts.SourcePath == teamDriveSeedTarget:
		hdrs := f.teamSeedVolume
		if hdrs == nil {
			hdrs = []*tar.Header{{Name: "wardyn-drive-seed/", Typeflag: tar.TypeDir, Mode: 0o755}}
		}
		for _, h := range hdrs {
			_ = tw.WriteHeader(h)
		}
	case opts.SourcePath == mcpHostImagePath && strings.HasPrefix(f.containers[id].name, "wardyn-mcp-proxy-"):
		_ = tw.WriteHeader(&tar.Header{Name: "wardyn-mcp-host", Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(fakeMCPHost))})
		_, _ = tw.Write([]byte(fakeMCPHost))
	case opts.SourcePath == "/etc/passwd" && f.passwd != "":
		_ = tw.WriteHeader(&tar.Header{Name: "passwd", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(f.passwd))})
		_, _ = tw.Write([]byte(f.passwd))
	default:
		return client.CopyFromContainerResult{}, fakeNotFound{msg: "no such path: " + opts.SourcePath}
	}
	_ = tw.Close()
	return client.CopyFromContainerResult{Content: io.NopCloser(&buf)}, nil
}

func (f *fakeDocker) ContainerStart(_ context.Context, id string, _ client.ContainerStartOptions) (client.ContainerStartResult, error) {
	res, err := f.containerStart(id)
	f.mu.Lock()
	c, hook := f.containers[id], f.onStart
	f.mu.Unlock()
	if err == nil && hook != nil {
		hook(c)
	}
	return res, err
}

func (f *fakeDocker) containerStart(id string) (client.ContainerStartResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.containers[id]
	if c == nil {
		return client.ContainerStartResult{}, fakeNotFound{msg: "no such container: " + id}
	}
	if f.failStartContainer != "" && strings.HasPrefix(c.name, f.failStartContainer) {
		if f.failStartMsg != "" {
			return client.ContainerStartResult{}, errors.New(f.failStartMsg)
		}
		return client.ContainerStartResult{}, fmt.Errorf("boom: start %s", c.name)
	}
	if strings.HasPrefix(c.name, archProbeNamePrefix) {
		// The arch probe starts the image's own entrypoint: model it as still running, or as
		// exited with the scripted code and log (a real exec-format failure is 255).
		if f.archProbeRunning {
			c.state = &container.State{Status: "running", Running: true}
		} else {
			c.state = &container.State{Status: "exited", ExitCode: int(f.archProbeExit)}
			if f.logs == nil {
				f.logs = map[string][]byte{}
			}
			f.logs[id] = muxFrame(2, f.archProbeLog)
		}
	} else if strings.HasPrefix(c.name, diskProbeNamePrefix) {
		// The disk probe exits with the scripted code and prints the scripted stdout.
		c.state = &container.State{Status: "exited", ExitCode: int(f.diskProbeExit)}
		if f.logs == nil {
			f.logs = map[string][]byte{}
		}
		f.logs[id] = muxFrame(1, f.diskProbeOut)
	} else if strings.HasPrefix(c.name, "wardyn-drive-probe-") || strings.HasPrefix(c.name, "wardyn-relay-probe-") {
		// No real command interpreter here to run the probe's `test -r/-x`
		// against a bind mount — model it as already exited with the
		// scripted code, the same "immediate" shape a real one-shot process
		// this fast would leave ContainerWait to observe.
		c.state = &container.State{Status: "exited", ExitCode: int(f.probeExitCode)}
	} else {
		// StartedAt defaults to real, current time; a Driver's proxySettle defaults to 0 for every
		// fake-backed test driver (newWithClient), so the settle check is trivially satisfied
		// unless a test sets proxySettle to a real duration.
		startedAt := time.Now()
		if t, ok := f.startedAtOverride[id]; ok {
			startedAt = t
		}
		c.state = &container.State{Status: "running", Running: true, StartedAt: startedAt.Format(time.RFC3339Nano)}
	}
	f.startedNames = append(f.startedNames, id)
	return client.ContainerStartResult{}, nil
}

func (f *fakeDocker) ContainerInspect(ctx context.Context, id string, _ client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	f.mu.Lock()
	stall := f.inspectStall[id] > 0
	if stall {
		f.inspectStall[id]--
	}
	f.mu.Unlock()
	if stall { // an engine connection that never answers: only the caller's context ends the call
		<-ctx.Done()
		return client.ContainerInspectResult{}, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inspectCalls == nil {
		f.inspectCalls = map[string]int{}
	}
	f.inspectCalls[id]++
	if f.inspectFailures > 0 {
		f.inspectFailures--
		return client.ContainerInspectResult{}, errors.New("fake: inspect: daemon busy")
	}
	c := f.containers[id]
	if c == nil || c.removed {
		return client.ContainerInspectResult{}, fakeNotFound{msg: "no such container: " + id}
	}
	if n, ok := f.exitAfterInspects[id]; ok {
		if f.inspectCounts == nil {
			f.inspectCounts = map[string]int{}
		}
		count := f.inspectCounts[id]
		f.inspectCounts[id] = count + 1
		if count >= n {
			c.state = &container.State{Status: "exited", ExitCode: 1}
		}
	}
	if k := f.olderProxyRefuses; k != "" && strings.HasPrefix(c.name, "wardyn-proxy-") && bytes.Contains(f.stdin[id], []byte(`"`+k+`"`)) {
		c.state = &container.State{Status: "exited", ExitCode: 1}
		if f.logs == nil {
			f.logs = map[string][]byte{}
		}
		f.logs[id] = muxFrame(2, `ERROR wardyn-proxy: load config failed err="parse config: json: unknown field \"`+k+`\""`)
	}
	// Synthesize NetworkSettings from the container's known networks (primary
	// NetworkMode + explicit endpoints + NetworkConnect'd nets) with a
	// deterministic placeholder IP, so the driver can read the proxy's IP (used
	// to pin it in the agent's /etc/hosts). Gateway is left empty; the real
	// gatewayless-L0 assertion runs against a real docker client (network_test).
	nets := map[string]*network.EndpointSettings{}
	// A network joined later (the proxy's control-plane-facing one) gets an
	// address of its own, so a test can tell the two endpoints apart.
	addNet := func(name, ip string) {
		if name == "" || name == "none" || name == "host" || name == "bridge" || name == "default" {
			return
		}
		if c.cut[name] {
			return
		}
		if _, ok := nets[name]; !ok {
			// An endpoint pinned to an address, at create or at a connect, gets it, as a daemon gives it.
			if pin, ok := c.connectedIPs[name]; ok {
				ip = pin.String()
			} else if ep := c.endpoint(name); ep != nil && ep.IPAMConfig != nil && ep.IPAMConfig.IPv4Address.IsValid() {
				ip = ep.IPAMConfig.IPv4Address.String()
			}
			nets[name] = &network.EndpointSettings{IPAddress: netip.MustParseAddr(ip), NetworkID: name}
		}
	}
	if c.host != nil {
		addNet(string(c.host.NetworkMode), "10.88.0.2")
	}
	if c.net != nil {
		for name := range c.net.EndpointsConfig {
			addNet(name, "10.88.0.2")
		}
	}
	for _, n := range c.connectedTo {
		addNet(n, fakeJoinedNetIP)
	}
	// Mounts: an anonymous volume per declared volume, then the run's own
	// mounts, as the daemon reports them.
	var mounts []container.MountPoint
	if c.cfg != nil {
		for _, v := range slices.Sorted(maps.Keys(c.cfg.Volumes)) {
			mounts = append(mounts, container.MountPoint{Type: mount.TypeVolume, Destination: v})
		}
	}
	if c.host != nil {
		for _, m := range c.host.Mounts {
			mounts = append(mounts, container.MountPoint{Type: m.Type, Source: m.Source, Destination: m.Target})
		}
	}
	return client.ContainerInspectResult{Container: container.InspectResponse{
		// Real Docker reports the name with a leading slash; mirror that so
		// name-based run-id recovery is exercised faithfully. (v29 inlined the
		// old ContainerJSONBase fields onto InspectResponse.)
		ID:              cmp.Or(c.id, id),
		Name:            "/" + c.name,
		State:           c.state,
		Config:          c.cfg,
		HostConfig:      c.host,
		Mounts:          mounts,
		NetworkSettings: &container.NetworkSettings{Networks: nets},
	}}, nil
}

// ContainerLogs answers f.logs[id] verbatim (a test scripts it pre-framed with
// muxFrame when the reader under test demuxes it, as startProxy's exit watch
// does). Options are ignored: no fake here models Tail/Follow/Since filtering.
func (f *fakeDocker) ContainerLogs(ctx context.Context, id string, opts client.ContainerLogsOptions) (client.ContainerLogsResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logOpts = append(f.logOpts, opts)
	if f.failLogs {
		return nil, errors.New("configured logging driver does not support reading")
	}
	if f.containers[id] == nil {
		return nil, fakeNotFound{msg: "no such container: " + id}
	}
	return io.NopCloser(bytes.NewReader(f.logs[id])), nil
}

func (f *fakeDocker) ContainerStop(ctx context.Context, id string, _ client.ContainerStopOptions) (client.ContainerStopResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stopFailures[id] > 0 {
		f.stopFailures[id]--
		return client.ContainerStopResult{}, context.Canceled
	}
	c := f.containers[id]
	if c == nil || c.removed {
		return client.ContainerStopResult{}, fakeNotFound{msg: "no such container: " + id}
	}
	c.state = &container.State{Status: "exited", ExitCode: 0}
	return client.ContainerStopResult{}, nil
}

func (f *fakeDocker) ContainerKill(ctx context.Context, id string, _ client.ContainerKillOptions) (client.ContainerKillResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.containers[id]
	if c == nil || c.removed {
		return client.ContainerKillResult{}, fakeNotFound{msg: "no such container: " + id}
	}
	c.state = &container.State{Status: "exited", ExitCode: 137}
	return client.ContainerKillResult{}, nil
}

// ContainerStats serves a canned reading from f.stats (by id); a container the fake does not hold is a
// 404, one with no entry is a daemon error. statsCalls counts the reads.
func (f *fakeDocker) ContainerStats(_ context.Context, id string, opts client.ContainerStatsOptions) (client.ContainerStatsResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statsCalls = append(f.statsCalls, opts)
	c := f.containers[id]
	if c == nil || c.removed {
		return client.ContainerStatsResult{}, fakeNotFound{msg: "no such container: " + id}
	}
	st, ok := f.stats[id]
	if !ok {
		return client.ContainerStatsResult{}, errors.New("stats unavailable")
	}
	b, _ := json.Marshal(st)
	return client.ContainerStatsResult{Body: io.NopCloser(bytes.NewReader(b))}, nil
}

// ContainerPause / ContainerUnpause mirror the real daemon's redundant-state
// conflicts (a real "already paused"/"is not paused" 409) so the driver's
// isAlreadyPaused/isNotPaused idempotency handling is actually exercised by a
// repeated Freeze/Thaw, not merely assumed. A paused container reports what a
// real daemon does — Status "paused" with Running=true and Paused=true — and
// statusFromInspect must keep reporting RUNNING while frozen (the design's
// "paused → Running=true → RUNNING" contract).
func (f *fakeDocker) ContainerPause(ctx context.Context, id string, _ client.ContainerPauseOptions) (client.ContainerPauseResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.containers[id]
	if c == nil || c.removed {
		return client.ContainerPauseResult{}, fakeNotFound{msg: "no such container: " + id}
	}
	if c.state != nil && c.state.Paused {
		return client.ContainerPauseResult{}, fmt.Errorf("Error response from daemon: Container %s is already paused", id)
	}
	c.state = &container.State{Status: "paused", Running: true, Paused: true}
	return client.ContainerPauseResult{}, nil
}

func (f *fakeDocker) ContainerUnpause(ctx context.Context, id string, _ client.ContainerUnpauseOptions) (client.ContainerUnpauseResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.containers[id]
	if c == nil || c.removed {
		return client.ContainerUnpauseResult{}, fakeNotFound{msg: "no such container: " + id}
	}
	if c.state == nil || !c.state.Paused {
		return client.ContainerUnpauseResult{}, fmt.Errorf("Error response from daemon: Container %s is not paused", id)
	}
	c.state = &container.State{Status: "running", Running: true, Paused: false}
	return client.ContainerUnpauseResult{}, nil
}

func (f *fakeDocker) ContainerRemove(ctx context.Context, id string, opts client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failRemove[id] > 0 {
		f.failRemove[id]--
		return client.ContainerRemoveResult{}, errors.New("fake: remove: daemon busy")
	}
	c := f.containers[id]
	if c == nil {
		return client.ContainerRemoveResult{}, fakeNotFound{msg: "no such container: " + id}
	}
	c.removed = true
	c.forceRemoved = opts.Force
	c.removedVolumes = opts.RemoveVolumes
	return client.ContainerRemoveResult{}, nil
}

// ContainerWait yields the container's exit code (from its recorded state, or 0
// if it never exited), mirroring dockerd's WaitConditionNotRunning behaviour of
// returning immediately for an already-exited container. Used by the exec-less
// (main-process) Wait path. v29 returns both channels wrapped in a
// ContainerWaitResult.
func (f *fakeDocker) ContainerWait(ctx context.Context, id string, _ client.ContainerWaitOptions) client.ContainerWaitResult {
	statusCh := make(chan container.WaitResponse, 1)
	errCh := make(chan error, 1)
	f.mu.Lock()
	if f.waitHangs {
		f.mu.Unlock()
		return client.ContainerWaitResult{Result: statusCh, Error: errCh}
	}
	if f.waitErrs > 0 {
		f.waitErrs--
		f.mu.Unlock()
		// A daemon blip: NOT a not-found (the container still exists).
		errCh <- fmt.Errorf("Cannot connect to the Docker daemon: EOF")
		return client.ContainerWaitResult{Result: statusCh, Error: errCh}
	}
	c, ok := f.containers[id]
	f.mu.Unlock()
	if !ok || c == nil || c.removed {
		errCh <- fakeNotFound{msg: "no such container: " + id}
		return client.ContainerWaitResult{Result: statusCh, Error: errCh}
	}
	if c.state != nil && c.state.Running && strings.HasPrefix(c.name, archProbeNamePrefix) {
		return client.ContainerWaitResult{Result: statusCh, Error: errCh}
	}
	var code int64
	if c.state != nil {
		code = int64(c.state.ExitCode)
	}
	statusCh <- container.WaitResponse{StatusCode: code}
	return client.ContainerWaitResult{Result: statusCh, Error: errCh}
}

func (f *fakeDocker) ExecCreate(ctx context.Context, id string, opts client.ExecCreateOptions) (client.ExecCreateResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.containers[id]
	if c == nil || c.removed {
		return client.ExecCreateResult{}, fakeNotFound{msg: "no such container: " + id}
	}
	if f.execCreateErr != nil {
		return client.ExecCreateResult{}, f.execCreateErr
	}
	f.execLog = append(f.execLog, fakeExec{cmd: opts.Cmd, user: opts.User, env: opts.Env, running: c.state != nil && c.state.Running})
	execID := "exec-" + id
	// stash last exec opts for assertion
	f.lastExecCmd = opts.Cmd
	f.lastExecOpts = opts
	return client.ExecCreateResult{ID: execID}, nil
}

func (f *fakeDocker) ExecAttach(ctx context.Context, execID string, opts client.ExecAttachOptions) (client.ExecAttachResult, error) {
	f.mu.Lock()
	conn := f.execAttachConn
	f.mu.Unlock()
	if conn == nil {
		conn = fakeConn{}
	}
	return client.ExecAttachResult{
		HijackedResponse: client.NewHijackedResponse(conn, "application/vnd.docker.raw-stream"),
	}, nil
}

func (f *fakeDocker) ExecStart(ctx context.Context, execID string, opts client.ExecStartOptions) (client.ExecStartResult, error) {
	return client.ExecStartResult{}, nil
}

func (f *fakeDocker) ExecInspectRaw(ctx context.Context, execID string) (execInspect, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.execInspects++
	if f.inspectHonorsCtx && ctx.Err() != nil {
		return execInspect{}, ctx.Err()
	}
	if f.execGone != "" && execID == f.execGone {
		return execInspect{}, fakeNotFound{msg: "no such exec: " + execID}
	}
	if f.execInspectErrs > 0 {
		f.execInspectErrs--
		// A daemon blip: NOT a not-found (the exec still exists).
		return execInspect{}, fmt.Errorf("Cannot connect to the Docker daemon: EOF")
	}
	if f.execUnstarted > 0 {
		f.execUnstarted--
		return execInspect{}, nil
	}
	code := f.execExitCode
	if f.execStartRefused {
		return execInspect{ExitCode: &code}, nil
	}
	if !f.execExited {
		return execInspect{Running: true, Pid: 4242}, nil
	}
	if f.execPIDZeroedOnExit {
		return execInspect{ExitCode: &code}, nil
	}
	// Docker keeps a started exec's pid after it exits.
	return execInspect{ExitCode: &code, Pid: 4242}, nil
}

func (f *fakeDocker) ExecResize(ctx context.Context, execID string, opts client.ExecResizeOptions) (client.ExecResizeResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o := opts
	f.lastResize = &o
	return client.ExecResizeResult{}, nil
}

// VolumeInspect answers the driver's existence probe for a MANAGED user drive's
// named volume: a not-found error (the Docker-shaped one isNotFound classifies)
// for a volume this fake does not hold, and the create options it was made with
// for one it does.
func (f *fakeDocker) VolumeInspect(ctx context.Context, volumeID string, _ client.VolumeInspectOptions) (client.VolumeInspectResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failVolumeInspect {
		return client.VolumeInspectResult{}, fmt.Errorf("daemon: connection reset")
	}
	opts, ok := f.volumes[volumeID]
	if !ok || f.volumeInspectMissesExisting {
		return client.VolumeInspectResult{}, fakeNotFound{msg: "no such volume: " + volumeID}
	}
	return client.VolumeInspectResult{Volume: volume.Volume{
		Name:   opts.Name,
		Driver: opts.Driver,
		Labels: opts.Labels,
		// DriverOpts is what a `docker volume create --opt type=cifs …` volume
		// carries, and it is how a test seeds one the driver must REFUSE to
		// adopt (ensureDriveVolume's inspect-hit arm) — so the fake has to
		// echo it back the way a real daemon does.
		Options: opts.DriverOpts,
	}}, nil
}

// VolumeCreate records the full options the driver asked for — name, driver,
// labels and (the one that must always be empty) DriverOpts.
//
// A create against a name this fake ALREADY HOLDS succeeds and returns the
// EXISTING volume, applying none of the options it was handed — which is what a
// real daemon does, and is the whole reason ensureDriveVolume verifies the
// create's result rather than trusting it. Without this the loser of a first-run
// race would look here exactly like the winner.
func (f *fakeDocker) VolumeCreate(ctx context.Context, opts client.VolumeCreateOptions) (client.VolumeCreateResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.volumeCreates++
	if f.failVolumeCreate {
		return client.VolumeCreateResult{}, fmt.Errorf("daemon: create volume: quota exceeded")
	}
	if existing, ok := f.volumes[opts.Name]; ok {
		return client.VolumeCreateResult{Volume: volume.Volume{
			Name: existing.Name, Driver: existing.Driver, Labels: existing.Labels, Options: existing.DriverOpts,
		}}, nil
	}
	f.volumes[opts.Name] = opts
	return client.VolumeCreateResult{Volume: volume.Volume{Name: opts.Name, Driver: opts.Driver, Labels: opts.Labels}}, nil
}

// VolumeRemove is the destroy call of its two callers: ReclaimDrive, and removeDNSVolume for a run's own
// DNS volume. It answers
// the two errors the real daemon answers and that the driver branches on: a
// not-found for a name this fake does not hold, and a CONFLICT (the errdefs
// shape a live daemon returns for "volume is in use") when volumeInUse names
// it — the refusal that becomes runner.ErrDriveInUse.
func (f *fakeDocker) VolumeRemove(_ context.Context, volumeID string, opts client.VolumeRemoveOptions) (client.VolumeRemoveResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.volumeRemoves = append(f.volumeRemoves, volumeID)
	f.lastVolumeRemoveForce = opts.Force
	if _, ok := f.volumes[volumeID]; !ok {
		return client.VolumeRemoveResult{}, fakeNotFound{msg: "no such volume: " + volumeID}
	}
	if f.volumeInUse == volumeID {
		return client.VolumeRemoveResult{}, fakeConflict{msg: "remove " + volumeID + ": volume is in use"}
	}
	delete(f.volumes, volumeID)
	return client.VolumeRemoveResult{}, nil
}

// fakeConflict is the errdefs-shaped 409 a real daemon answers when a volume
// is still mounted by a container — the one error ReclaimDrive must NOT read
// as a failure to remove, but as "a run still holds this".
type fakeConflict struct{ msg string }

func (e fakeConflict) Error() string { return e.msg }
func (e fakeConflict) Conflict()     {}

// fakeConn is a net.Conn whose reads return EOF immediately, so the Exec
// drain goroutine completes promptly.
type fakeConn struct{}

func (fakeConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (fakeConn) Write(b []byte) (int, error)      { return len(b), nil }
func (fakeConn) Close() error                     { return nil }
func (fakeConn) LocalAddr() net.Addr              { return fakeAddr{} }
func (fakeConn) RemoteAddr() net.Addr             { return fakeAddr{} }
func (fakeConn) SetDeadline(time.Time) error      { return nil }
func (fakeConn) SetReadDeadline(time.Time) error  { return nil }
func (fakeConn) SetWriteDeadline(time.Time) error { return nil }

type fakeAddr struct{}

func (fakeAddr) Network() string { return "fake" }
func (fakeAddr) String() string  { return "fake" }

// apiVersion is what ClientVersion answers when apiVersionSet: "" is then the client before its first request.
// Otherwise the answer is a current API.
func (f *fakeDocker) ClientVersion() string {
	if f.apiVersionSet {
		return f.apiVersion
	}
	return "1.56"
}

// volumeOf is the volume a daemon holds for a create request, as an inspect reports it.
func volumeOf(o client.VolumeCreateOptions) volume.Volume {
	return volume.Volume{Name: o.Name, Driver: o.Driver, Labels: o.Labels, Options: o.DriverOpts}
}
