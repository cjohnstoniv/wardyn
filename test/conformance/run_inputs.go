// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package conformance

// The run inputs fixtures the Docker and Kubernetes legs share: a control plane that serves one input's manifest and
// bytes the way internal/api's internal run-inputs routes do, and the script that checks the staged files from inside
// the task's own sandbox. The sandbox's real proxy fetches from this fixture, so the staging script runs unchanged.

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// RunInputSize is the one input's size: the 1 MiB transfer docs/operations/run-inputs.md promises.
const RunInputSize = 1 << 20

// RunInputsControlPlane serves one run's one input to its proxy on the control plane's internal routes, for the
// run token it was made with, and counts what was fetched.
type RunInputsControlPlane struct {
	RunID   uuid.UUID
	InputID uuid.UUID
	Token   string
	Data    []byte
	SHA256  string

	manifests, fetches atomic.Int64
	port               int
}

// NewRunInputsControlPlane starts the fixture on every interface of this host, so a container's proxy reaches it by the
// host's address; the test names that address to URL. It stops with the test.
func NewRunInputsControlPlane(t testing.TB, runID uuid.UUID) *RunInputsControlPlane {
	t.Helper()
	data := make([]byte, RunInputSize)
	for i := 0; i < len(data); i += sha256.Size {
		var ctr [8]byte
		binary.BigEndian.PutUint64(ctr[:], uint64(i))
		block := sha256.Sum256(append([]byte("wardyn-run-input-conformance"), ctr[:]...))
		copy(data[i:], block[:])
	}
	sum := sha256.Sum256(data)
	c := &RunInputsControlPlane{RunID: runID, InputID: uuid.New(), Token: uuid.NewString(), Data: data, SHA256: hex.EncodeToString(sum[:])}
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("run inputs control plane: %v", err)
	}
	c.port = ln.Addr().(*net.TCPAddr).Port
	prefix := "/api/v1/internal/run-inputs/" + runID.String()
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+prefix, func(w http.ResponseWriter, r *http.Request) {
		if !c.authorised(w, r) {
			return
		}
		c.manifests.Add(1)
		w.Header().Set("Content-Type", "text/tab-separated-values")
		fmt.Fprintf(w, "%s\t%d\t%s\t%s\n", c.InputID, len(c.Data), c.SHA256, "history.json")
	})
	mux.HandleFunc("GET "+prefix+"/"+c.InputID.String(), func(w http.ResponseWriter, r *http.Request) {
		if !c.authorised(w, r) {
			return
		}
		c.fetches.Add(1)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(c.Data)))
		_, _ = w.Write(c.Data)
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return c
}

func (c *RunInputsControlPlane) authorised(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Authorization") != "Bearer "+c.Token {
		http.Error(w, "unauthorised", http.StatusUnauthorized)
		return false
	}
	return true
}

// URL is the control plane's address as host reaches it from a container.
func (c *RunInputsControlPlane) URL(host string) string {
	return "http://" + net.JoinHostPort(host, strconv.Itoa(c.port))
}

// Served is how many manifests and input bodies the proxy fetched.
func (c *RunInputsControlPlane) Served() (manifests, bodies int64) {
	return c.manifests.Load(), c.fetches.Load()
}

// The exit codes of RunInputsVerifyScript, one per check, so a failure names its own cause.
const (
	VerifyDirMode  = 21
	VerifyFileMode = 22
	VerifySize     = 23
	VerifyDigest   = 24
	VerifyTmpfs    = 25
	VerifyManifest = 26
	VerifyListing  = 27
)

// RunInputsVerifyScript is what the task runs, as its own exec after staging: the run's folder is mode 0700 and holds
// exactly the input (mode 0400, its size and sha256) and the manifest, in a tmpfs mounted at /run/wardyn-inputs. It
// uses only what a busybox has (stat, sha256sum, wc, grep, ls).
func RunInputsVerifyScript(c *RunInputsControlPlane) string {
	dir := runner.InputsMount + "/" + c.RunID.String()
	file := dir + "/" + c.InputID.String()
	return fmt.Sprintf(`set -u
[ "$(stat -c %%a %[1]s)" = 700 ] || exit %[3]d
[ "$(stat -c %%a %[2]s)" = 400 ] || exit %[4]d
[ "$(wc -c < %[2]s)" -eq %[5]d ] || exit %[6]d
[ "$(sha256sum < %[2]s | cut -c1-64)" = %[7]s ] || exit %[8]d
grep -q '^[^ ]* %[9]s tmpfs ' /proc/mounts || exit %[10]d
[ "$(stat -c %%a %[1]s/inputs.tsv)" = 400 ] || exit %[11]d
[ "$(ls -A %[1]s | sort | tr '\n' ' ')" = "%[12]s inputs.tsv " ] || exit %[13]d
`, dir, file, VerifyDirMode, VerifyFileMode, len(c.Data), VerifySize, c.SHA256, VerifyDigest,
		runner.InputsMount, VerifyTmpfs, VerifyManifest, c.InputID, VerifyListing)
}
