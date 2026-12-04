// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"context"
	"errors"
	"io"
	"regexp"
	"strconv"
	"sync"

	"github.com/google/uuid"
)

// InputsMount is where a run with inputs gets a memory-backed volume of its own, mounted by the substrate
// (SandboxSpec.InputBytes). Staging writes a 0700 folder named for the run inside it.
const InputsMount = "/run/wardyn-inputs"

// SubstrateStagesInputs reports whether a local substrate named name mounts SandboxSpec.InputBytes and stages inputs
// into it: the Docker and Kubernetes drivers, and no other. It is an allowlist, so a substrate that does not name
// itself, or that is added later, takes no run with inputs until it is listed here.
func SubstrateStagesInputs(name string) bool { return name == "docker" || name == "k8s" }

// ReleaseVersion is a release (X.Y.Z) or a release candidate (X.Y.Z-rc.N). A development build's version carries
// +<commit>, so it never matches. It is the same pattern as releaseTagRE in internal/runner/k8s (sandbox_release.go),
// kept apart on purpose: change one and change the other. cmd/wardyn-runnerd's TestReleaseVersionTable and the same
// table in internal/runner/k8s pin the pair.
var ReleaseVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-rc\.[0-9]+)?$`)

// ReleaseProxyRepo is where release proxy images are published.
const ReleaseProxyRepo = "ghcr.io/cjohnstoniv/wardyn-proxy"

// ReleaseProxyImage is the published proxy image built from the build version v, or "" for a development build, which
// has no matching image.
func ReleaseProxyImage(v string) string {
	if ReleaseVersion.MatchString(v) {
		return ReleaseProxyRepo + ":" + v
	}
	return ""
}

// RunInputsProxyImage reports whether image is provably build v's own release proxy image (ProxyImageProven): the
// release repository at this release's tag, a copy pinned to a digest the release workflow stamped into this build, or a
// copy pinned to a digest whose image config is one it stamped (a mirror that pushed the image again).
// Only that image is known to serve run inputs; a later release, a mirror or custom repository by tag, another digest
// or a development build is not. wardyn-runnerd decides with it, and the conformance suite holds a candidate to it.
func RunInputsProxyImage(v, image string) bool {
	return ReleaseVersion.MatchString(v) && ProxyImageProven(v, image) == v
}

// StageInputsArgv is the one staging command: a POSIX sh script, the run's id and its input count. The org and a
// runner both use it, and neither takes an argv from the other side.
func StageInputsArgv(runID uuid.UUID, count int) []string {
	return []string{"/bin/sh", "-c", stageInputsScript, "wardyn-stage-inputs", runID.String(), strconv.Itoa(count)}
}

// stageInputsScript is POSIX sh with no bash feature, so it runs in any image with /bin/sh, curl and sha256sum. It
// writes each input into a new folder of the run's memory volume, named by input id and checked against its size
// and sha256 before it appears; on any failure it removes the whole folder. The caller's name is only ever the
// manifest's last column, never a path.
const stageInputsScript = `# wardyn-stage-inputs <run-id> <count>
set -eu
umask 077
run=$1 count=$2
command -v curl >/dev/null 2>&1 && command -v sha256sum >/dev/null 2>&1 || exit 10
grep -q '^[^ ]* /run/wardyn-inputs tmpfs ' /proc/mounts || exit 11
dir=/run/wardyn-inputs/$run
mkdir -m 700 "$dir" || exit 12
trap 'rm -rf "$dir"' EXIT
set -C
proxy=${WARDYN_PROXY_URL:-http://wardyn-proxy:3128}
base=${proxy%/}/wardyn/v1/run-inputs/$run
curl -fsS --noproxy '*' "$base" > "$dir/.inputs.part" || exit 13
[ "$(wc -l < "$dir/.inputs.part")" -eq "$count" ] || exit 14
tab=$(printf '\t')
while IFS=$tab read -r id size sum name; do
    case $id in '' | *[!0-9a-f-]*) exit 14 ;; esac
    curl -fsS --noproxy '*' "$base/$id" > "$dir/.$id.part" || exit 13
    [ "$(wc -c < "$dir/.$id.part")" -eq "$size" ] || exit 15
    [ "$(sha256sum < "$dir/.$id.part" | cut -c1-64)" = "$sum" ] || exit 15
    chmod 400 "$dir/.$id.part"
    mv "$dir/.$id.part" "$dir/$id"
done < "$dir/.inputs.part"
chmod 400 "$dir/.inputs.part"
mv "$dir/.inputs.part" "$dir/inputs.tsv"
trap - EXIT
`

// StageError is a staging that did not reach an exit code. Class is the only text a caller may log or send:
// "timeout", "sandbox_gone", "exec_unsupported" or "exec_failed". The cause is kept for errors.Is and is never
// formatted, since a runtime's error text can carry what the image wrote.
type StageError struct {
	Class string
	cause error
}

func (e *StageError) Error() string { return "run inputs could not be staged: " + e.Class }
func (e *StageError) Unwrap() error { return e.cause }

func stageError(ctx context.Context, err error) *StageError {
	class := "exec_failed"
	switch {
	case ctx.Err() != nil:
		class = "timeout"
	case errors.Is(err, ErrSandboxGone):
		class = "sandbox_gone"
	case errors.Is(err, ErrExecStreamUnsupported):
		class = "exec_unsupported"
	}
	return &StageError{Class: class, cause: err}
}

// StageViaExecStream runs StageInputsArgv in ref as its own exec session, apart from the agent's: no recorder wraps it
// and no output sink reads it, so nothing the image prints reaches a run's output, replay or recording. AgentDir is the
// run's folder, so a Kubernetes sandbox runs it in the main container before the agent's exists and refuses a folder
// the agent will not mount. Stdout and stderr are both drained concurrently into io.Discard, so a full pipe cannot
// stall the exec, and neither is kept, logged or returned. It answers the exec's own waited exit code, or a
// *StageError, whose Class is the only text a caller may log or send.
func StageViaExecStream(ctx context.Context, r interface {
	ExecStream(context.Context, string, ExecSpec) (*ExecSession, error)
}, ref string, runID uuid.UUID, count int) (int, error) {
	sess, err := r.ExecStream(ctx, ref, ExecSpec{Argv: StageInputsArgv(runID, count), AgentDir: InputsMount + "/" + runID.String()})
	if err != nil {
		return -1, stageError(ctx, err)
	}
	defer func() { _ = sess.Close() }() //nolint:errcheck // tears down this exec only
	if sess.Stdin != nil {
		_ = sess.Stdin.Close() //nolint:errcheck // the script reads nothing
	}
	var wg sync.WaitGroup
	for _, rd := range []io.Reader{sess.Stdout, sess.Stderr} {
		if rd == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = io.Copy(io.Discard, rd) //nolint:errcheck // discarded on purpose
		}()
	}
	code, werr := sess.Wait()
	drained := make(chan struct{})
	go func() { wg.Wait(); close(drained) }()
	select {
	case <-drained:
	case <-ctx.Done():
		_ = sess.Close() //nolint:errcheck // a cut stream ends its drains
		<-drained
	}
	if werr != nil {
		return -1, stageError(ctx, werr)
	}
	return code, nil
}
