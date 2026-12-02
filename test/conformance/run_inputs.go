// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package conformance

// The run inputs fixtures the Docker and Kubernetes legs share: a control plane that serves one input's manifest and
// bytes the way internal/api's internal run-inputs routes do, and the script that checks the staged files from inside
// the task's own sandbox. The sandbox's real proxy fetches from this fixture, so the staging script runs unchanged.

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/hoptls"
	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// RunInputSize is the one input's size: the 1 MiB transfer docs/operations/run-inputs.md promises.
const RunInputSize = 1 << 20

// RunInputsControlPlane serves one run's one input to its proxy on the control plane's internal routes, for the
// run token it was made with, and counts what was fetched. It serves TLS with a leaf from a test internal CA
// (internal/hoptls), the shape wardynd's internal listener has: a proxy takes plain http:// only to a loopback host
// (hoptls.CheckURL), so a container or a pod could not be given any other control-plane URL. The run's proxy is given
// CAPEM as its ProxyConfig.ControlPlaneCAPEM.
type RunInputsControlPlane struct {
	RunID   uuid.UUID
	InputID uuid.UUID
	Token   string
	Data    []byte
	SHA256  string
	CAPEM   string // the CA the leaf is signed by, for the proxy to pin
	host    string

	manifests, fetches atomic.Int64
	port               int
}

// NewRunInputsControlPlane starts the fixture on every interface of this host, so a container's proxy reaches it by host,
// the name or address the proxy will dial; the certificate is issued for exactly that host. It stops with the test.
func NewRunInputsControlPlane(t testing.TB, runID uuid.UUID, host string) *RunInputsControlPlane {
	t.Helper()
	data := make([]byte, RunInputSize)
	for i := 0; i < len(data); i += sha256.Size {
		var ctr [8]byte
		binary.BigEndian.PutUint64(ctr[:], uint64(i))
		block := sha256.Sum256(append([]byte("wardyn-run-input-conformance"), ctr[:]...))
		copy(data[i:], block[:])
	}
	sum := sha256.Sum256(data)
	c := &RunInputsControlPlane{RunID: runID, InputID: uuid.New(), Token: uuid.NewString(), Data: data, SHA256: hex.EncodeToString(sum[:]), host: host}
	now := time.Now()
	blob, err := hoptls.NewCA(now)
	if err != nil {
		t.Fatalf("run inputs control plane: ca: %v", err)
	}
	ca, err := hoptls.ParseCA(blob)
	if err != nil {
		t.Fatalf("run inputs control plane: ca: %v", err)
	}
	leaf, err := ca.ServingCert(host, now)
	if err != nil {
		t.Fatalf("run inputs control plane: certificate for %q: %v", host, err)
	}
	c.CAPEM = string(ca.CertPEM)
	tcp, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("run inputs control plane: %v", err)
	}
	ln := tls.NewListener(tcp, &tls.Config{Certificates: []tls.Certificate{leaf}, MinVersion: tls.VersionTLS13})
	c.port = tcp.Addr().(*net.TCPAddr).Port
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
	// What else a proxy sends its control plane (decisions, token renewal) is answered as the hop fixtures do: a renewal
	// hands back the token it was asked with, anything else is accepted.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/internal/token/renew" {
			_ = json.NewEncoder(w).Encode(map[string]string{"token": strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "),
				"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
			return
		}
		w.WriteHeader(http.StatusAccepted)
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

// URL is the control plane's address as the proxy reaches it: https, on the host the certificate was issued for.
func (c *RunInputsControlPlane) URL() string {
	return "https://" + net.JoinHostPort(c.host, strconv.Itoa(c.port))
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
