// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package conformance_test

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	dockerclient "github.com/moby/moby/client"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/docker"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

//go:embed testdata/Issuers.java
var issuersJava string

//go:embed testdata/Get.java
var getJava string

// javaTrustImages are the JDK images the Java trust store is built and read on, each pinned by the digest of its
// index (read with an anonymous registry request, never the docker CLI). 8u342 (8u342-b07-jdk) is the oldest supported
// 8 update: OpenJDK 8u342 is the first 8 update whose keytool honours the PKCS12 generation properties (JDK-8076190),
// and the hosted matrix showed 8u302 declining. 11.0.12 is the oldest supported 11 update.
var javaTrustImages = []struct{ name, ref string }{
	{"8u342", "eclipse-temurin@sha256:92637815fc16d4f6db61c0accdc94cc25da7a2ed3f4ca2f6b64737f9500b0748"},
	{"11.0.12", "eclipse-temurin@sha256:08c608c75bd1874015929a2813680793fe55c8a611e70387ca1466ecd59c656f"},
	{"8", "eclipse-temurin@sha256:dafe6ad218800adf864e5e1f8cac3d98853dba6c3aa4bf7895db49f0a61826c3"},
	{"11", "eclipse-temurin@sha256:09063c388f8fd8d18fa3d2f1f3652a46ff97334d059759c84f2eb2e9d22bcfb7"},
	{"17", "eclipse-temurin@sha256:b5af7f7691bff3fca9ec46c92bfaf500d60a45247d22d6aee42720fbe8377568"},
	{"21", "eclipse-temurin@sha256:73dd209efe96942232140009bcd46ed51ce706dee0e42f6107656c25a0eab7ba"},
	{"25", "eclipse-temurin@sha256:ce2ef9d2d67a68de5e196d4de9d743327c44a10b57fe02ec39f572c652cacfd3"},
}

// javaBelowFloorImage is the JDK one 8 update below the oldest supported one: 8u332 (8u332-b09-jdk), whose keytool
// predates JDK-8076190 and so writes a store with a MAC, which the build declines.
const javaBelowFloorImage = "eclipse-temurin@sha256:42902e305feb7fb28b37ec7b4a332a1f87a1aa741c7b18de158d566b31262495"

// javaCurrentImage is the current 21 image the end-to-end and restart tests run on.
const javaCurrentImage = "eclipse-temurin@sha256:73dd209efe96942232140009bcd46ed51ce706dee0e42f6107656c25a0eab7ba"

type javaCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  string
}

func newJavaCA(t *testing.T, cn string) javaCA {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return javaCA{cert: c, key: k, pem: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
}

// serve starts an HTTPS server on every interface whose certificate for host this CA signed, and returns its port.
func (ca javaCA) serve(t *testing.T, host string) string {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca.cert, &k.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		Handler:   http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) }),
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: k}}},
	}
	go func() { _ = srv.ServeTLS(l, "", "") }()
	t.Cleanup(func() { _ = srv.Close() })
	return strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
}

func javaFingerprint(c *x509.Certificate) string {
	sum := sha256.Sum256(c.Raw)
	return hex.EncodeToString(sum[:])
}

var javaFingerprintLine = regexp.MustCompile(`^[0-9a-f]{64}$`)

// fingerprintLines is the sorted, distinct fingerprints in an exec's output.
func fingerprintLines(out string) []string {
	var got []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); javaFingerprintLine.MatchString(l) {
			got = append(got, l)
		}
	}
	slices.Sort(got)
	return slices.Compact(got)
}

func javaDockerClient(t *testing.T) *dockerclient.Client {
	t.Helper()
	if os.Getenv("WARDYN_TEST_DOCKER") != "1" {
		t.Skip("WARDYN_TEST_DOCKER=1 not set; skipping the Java trust conformance test")
	}
	cli, err := dockerclient.New(dockerclient.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return cli
}

var javaPulled sync.Map

// pullJava pulls ref once per run; a failed pull fails the test (nothing skips).
func pullJava(t *testing.T, cli *dockerclient.Client, ref string) {
	t.Helper()
	if _, done := javaPulled.Load(ref); done {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	pull, err := cli.ImagePull(ctx, ref, dockerclient.ImagePullOptions{})
	if err != nil {
		t.Fatalf("pull %s: %v", ref, err)
	}
	_, _ = io.Copy(io.Discard, pull)
	_ = pull.Close()
	javaPulled.Store(ref, true)
}

// javaExec runs script in the container as its own user, with env added, and returns its exit code and output.
func javaExec(t *testing.T, cli *dockerclient.Client, ref string, env []string, script string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ex, err := cli.ExecCreate(ctx, ref, dockerclient.ExecCreateOptions{Cmd: []string{"sh", "-c", script}, Env: env, AttachStdout: true, AttachStderr: true})
	if err != nil {
		t.Fatalf("ExecCreate: %v", err)
	}
	att, err := cli.ExecAttach(ctx, ex.ID, dockerclient.ExecAttachOptions{})
	if err != nil {
		t.Fatalf("ExecAttach: %v", err)
	}
	var out bytes.Buffer
	_, _ = stdcopy.StdCopy(&out, &out, att.Reader)
	att.Close()
	for {
		insp, err := cli.ExecInspect(ctx, ex.ID, dockerclient.ExecInspectOptions{})
		if err != nil {
			t.Fatalf("ExecInspect: %v", err)
		}
		if !insp.Running {
			return insp.ExitCode, out.String()
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// javaBoxOpts is one sandbox-shaped container: an unprivileged user, a tmpfs /tmp as the docker driver gives, and the
// files copied into the image's own file system before it starts.
type javaBoxOpts struct {
	env    []string
	cmd    []string
	binds  []string
	hosts  []string
	copies map[string][]byte // absolute path -> content, mode 0755
}

func startJavaBox(t *testing.T, cli *dockerclient.Client, ref string, o javaBoxOpts) string {
	t.Helper()
	pullJava(t, cli, ref)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	created, err := cli.ContainerCreate(ctx, dockerclient.ContainerCreateOptions{
		Config:     &container.Config{Image: ref, User: "1000:1000", Env: o.env, Cmd: o.cmd},
		HostConfig: &container.HostConfig{Tmpfs: map[string]string{"/tmp": "rw,mode=1777"}, Binds: o.binds, ExtraHosts: o.hosts},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() {
		_, _ = cli.ContainerRemove(context.Background(), created.ID, dockerclient.ContainerRemoveOptions{Force: true})
	})
	if len(o.copies) > 0 {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for p, b := range o.copies {
			if err := tw.WriteHeader(&tar.Header{Name: strings.TrimPrefix(p, "/"), Mode: 0o755, Size: int64(len(b))}); err != nil {
				t.Fatal(err)
			}
			_, _ = tw.Write(b)
		}
		_ = tw.Close()
		if _, err := cli.CopyToContainer(ctx, created.ID, dockerclient.CopyToContainerOptions{DestinationPath: "/", Content: &buf}); err != nil {
			t.Fatalf("copy files: %v", err)
		}
	}
	if _, err := cli.ContainerStart(ctx, created.ID, dockerclient.ContainerStartOptions{}); err != nil {
		t.Fatalf("start: %v", err)
	}
	return created.ID
}

// javaRunEnv is the env a run with the two certificates of ca1 and ca2 has: the bundle, and the store and fingerprints
// dispatch derives from it.
func javaRunEnv(t *testing.T, runID string, cas ...javaCA) []string {
	t.Helper()
	var pems string
	for _, ca := range cas {
		pems += ca.pem
	}
	env := map[string]string{"WARDYN_MITM_CA_PEM": pems}
	runner.SetSandboxJavaTrust(env)
	if env[runner.JavaTrustEnv] == "" {
		t.Fatal("no store was encoded for the test CAs")
	}
	out := []string{"WARDYN_RUN_ID=" + runID}
	for _, k := range []string{"WARDYN_MITM_CA_PEM", runner.JavaTrustEnv, runner.JavaTrustSumsEnv} {
		out = append(out, k+"="+env[k])
	}
	return out
}

// waitJavaState waits for the idle entrypoint's build to publish its state and returns it.
func waitJavaState(t *testing.T, cli *dockerclient.Client, id string) string {
	t.Helper()
	var state string
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
		_, state = javaExec(t, cli, id, nil, "cat /tmp/wardyn-java/state 2>/dev/null")
		for _, s := range []string{"ok ", "failed ", "none "} {
			if strings.HasPrefix(strings.TrimSpace(state), s) {
				return strings.TrimSpace(state)
			}
		}
	}
	t.Fatalf("the idle entrypoint published no state; last read %q", state)
	return ""
}

// javaLocate sets $cacerts to the image's own default trust store.
const javaLocate = `h=$(dirname $(dirname $(readlink -f $(command -v keytool)))); if [ -d "$h/jre/lib/security" ]; then h="$h/jre"; fi; cacerts="$h/lib/security/cacerts"; `

// javaPrepare writes and compiles the two test programs under /tmp/jt (javac then java -cp, so JDK 8 runs them too).
const javaPrepare = `mkdir -p /tmp/jt && printf '%s' "$ISSUERS_JAVA" > /tmp/jt/Issuers.java && printf '%s' "$GET_JAVA" > /tmp/jt/Get.java && javac -d /tmp/jt /tmp/jt/Issuers.java /tmp/jt/Get.java && `

var javaSources = []string{"ISSUERS_JAVA=" + issuersJava, "GET_JAVA=" + getJava}

// imageRoots is the fingerprints of the image's own cacerts, read with keytool before any build can matter. Each is the
// SHA-256 of the PEM block's DER, as the JVM fingerprints it, unparsed: an old cacerts can hold a root Go's x509 refuses.
func imageRoots(t *testing.T, cli *dockerclient.Client, id string) []string {
	t.Helper()
	_, rfc := javaExec(t, cli, id, nil, javaLocate+`keytool -list -rfc -keystore "$cacerts" -storepass changeit 2>/dev/null`)
	var out []string
	rest := []byte(rfc)
	for {
		var blk *pem.Block
		blk, rest = pem.Decode(rest)
		if blk == nil {
			break
		}
		if blk.Type == "CERTIFICATE" {
			sum := sha256.Sum256(blk.Bytes)
			out = append(out, hex.EncodeToString(sum[:]))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// withFingerprints is want plus each CA's fingerprint, sorted and distinct.
func withFingerprints(want []string, cas ...javaCA) []string {
	out := slices.Clone(want)
	for _, ca := range cas {
		out = append(out, javaFingerprint(ca.cert))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// issuers is the accepted issuers of the JVM's default trust, run the way a person's command runs (ExecCAWait first).
func issuers(t *testing.T, cli *dockerclient.Client, id string, javaArgs string) []string {
	t.Helper()
	code, out := javaExec(t, cli, id, javaSources, runner.ExecCAWait+javaPrepare+javaLocate+`java `+javaArgs+` -cp /tmp/jt Issuers`)
	if code != 0 {
		t.Fatalf("Issuers exited %d:\n%s", code, out)
	}
	return fingerprintLines(out)
}

// getAnswer is what Get.java printed and the exit status of the java command that printed it. A handshake that
// completed is "OK 202" with status 0; one the server's certificate failed is "UNTRUSTED ..." with status 2; any other
// failure (DNS, the proxy, a timeout) is "FAIL ..." with status 1 and counts as neither.
type getAnswer struct {
	code int
	line string
}

func parseGet(code int, out string) getAnswer {
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "OK ") || strings.HasPrefix(l, "UNTRUSTED ") || strings.HasPrefix(l, "FAIL ") {
			return getAnswer{code, l}
		}
	}
	return getAnswer{code, "NO ANSWER: " + out}
}

func (a getAnswer) trusted() bool { return a.code == 0 && a.line == "OK 202" }

// untrusted is true only for a handshake refused over the server's certificate, with the nonzero exit Get.java gives it.
func (a getAnswer) untrusted() bool { return a.code == 2 && strings.HasPrefix(a.line, "UNTRUSTED ") }

// get is one handshake to https://jt.test:<port>/, run the way a person's command runs.
func get(t *testing.T, cli *dockerclient.Client, id, port string) getAnswer {
	t.Helper()
	code, out := javaExec(t, cli, id, javaSources, runner.ExecCAWait+javaPrepare+`java -cp /tmp/jt Get https://jt.test:`+port+`/`)
	return parseGet(code, out)
}

// jssecacerts makes a JDK store holding only ca, by running the image's own keytool, and returns a host directory
// holding it (world-readable, for the container's unprivileged user) and the directory in the image it belongs in.
func jssecacerts(t *testing.T, cli *dockerclient.Client, ref string, ca javaCA) (hostFile, imageDir string) {
	t.Helper()
	id := startJavaBox(t, cli, ref, javaBoxOpts{env: []string{"CA_PEM=" + ca.pem}, cmd: []string{"sleep", "600"}})
	code, out := javaExec(t, cli, id, nil, javaLocate+`echo "$h/lib/security"`)
	if code != 0 {
		t.Fatalf("locate the JDK: exit %d\n%s", code, out)
	}
	imageDir = strings.TrimSpace(out[strings.LastIndex(strings.TrimSpace(out), "\n")+1:])
	code, out = javaExec(t, cli, id, nil, `printf '%s' "$CA_PEM" > /tmp/ca.pem && keytool -importcert -noprompt -alias ca -file /tmp/ca.pem -keystore /tmp/jss -storetype JKS -storepass changeit >/dev/null 2>&1 && base64 /tmp/jss | tr -d '\n'`)
	if code != 0 {
		t.Fatalf("make the store: exit %d\n%s", code, out)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(out))
	if err != nil || len(raw) == 0 {
		t.Fatalf("the store did not come back: %v (%d bytes)", err, len(raw))
	}
	dir, err := os.MkdirTemp("", "wardyn-jsse-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	hostFile = filepath.Join(dir, "jssecacerts")
	if err := os.WriteFile(hostFile, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return hostFile, imageDir
}

// TestJavaTrustJDKMatrix runs the idle script's build, and then a JVM's default trust, on each JDK image as an
// unprivileged user. Without a jssecacerts the JVM's accepted issuers are the image's cacerts plus the run's two
// certificates; with one beside cacerts they are exactly its certificate plus the run's, and no cacerts root. A
// handshake to a server signed by a run certificate completes, and one signed by an unknown CA does not. A trust store
// on the command line is the image's own, with no Wardyn type or password paired with it.
func TestJavaTrustJDKMatrix(t *testing.T) {
	cli := javaDockerClient(t)
	run1, run2 := newJavaCA(t, "Wardyn Java conformance run CA 1"), newJavaCA(t, "Wardyn Java conformance run CA 2")
	caA, caB := newJavaCA(t, "Wardyn Java conformance CA A"), newJavaCA(t, "Wardyn Java conformance CA B")
	portRun, portA, portB := run1.serve(t, "jt.test"), caA.serve(t, "jt.test"), caB.serve(t, "jt.test")
	for _, img := range javaTrustImages {
		for _, withJSSE := range []bool{false, true} {
			name := img.name + "/cacerts"
			if withJSSE {
				name = img.name + "/jssecacerts"
			}
			t.Run(name, func(t *testing.T) {
				pullJava(t, cli, img.ref)
				opts := javaBoxOpts{hosts: []string{"jt.test:host-gateway"}}
				if withJSSE {
					file, dir := jssecacerts(t, cli, img.ref, caA)
					opts.binds = []string{file + ":" + dir + "/jssecacerts:ro"}
				}
				runID := uuid.NewString()
				opts.env = javaRunEnv(t, runID, run1, run2)
				opts.cmd = []string{"sh", "-c", runner.AgentIdleScript}
				id := startJavaBox(t, cli, img.ref, opts)
				if state := waitJavaState(t, cli, id); !strings.HasPrefix(state, "ok "+runID+".c ") {
					t.Fatalf("the idle script's state = %q, want ok for run %s", state, runID)
				}
				if code, out := javaExec(t, cli, id, nil, `stat -c '%u %a' /tmp/wardyn-java/truststore.p12`); code != 0 || !strings.Contains(out, "1000 644") {
					t.Errorf("the store's owner and mode = %q (exit %d), want 1000 644", out, code)
				}
				roots := imageRoots(t, cli, id)
				want := withFingerprints(roots, run1, run2)
				if withJSSE {
					want = withFingerprints(nil, caA, run1, run2)
				}
				if got := issuers(t, cli, id, ""); !slices.Equal(got, want) {
					t.Errorf("accepted issuers: %d fingerprints, want %d", len(got), len(want))
				}
				// The command line's store is the image's cacerts and nothing of Wardyn's.
				if got := issuers(t, cli, id, `-Djavax.net.ssl.trustStore="$cacerts"`); !slices.Equal(got, roots) {
					t.Errorf("a command-line trust store: %d fingerprints, want the image's %d", len(got), len(roots))
				}
				if got := get(t, cli, id, portRun); !got.trusted() {
					t.Errorf("a server signed by the run's certificate: %+v, want exit 0 and OK 202", got)
				}
				if got := get(t, cli, id, portB); !got.untrusted() {
					t.Errorf("a server signed by an unknown CA: %+v, want exit 2 and an UNTRUSTED handshake failure (not a DNS, proxy or timeout error)", got)
				}
				if withJSSE {
					if got := get(t, cli, id, portA); !got.trusted() {
						t.Errorf("a server signed by the jssecacerts' CA: %+v, want exit 0 and OK 202", got)
					}
				}
			})
		}
	}
}

// TestJavaTrustJDKMatrix_BelowFloorDeclines: on the JDK below the floor the build declines, with a notice. The state is
// failed, there is no store, JAVA_TOOL_OPTIONS is left as the image set it, and a JVM trusts the image's cacerts only.
func TestJavaTrustJDKMatrix_BelowFloorDeclines(t *testing.T) {
	cli := javaDockerClient(t)
	run1, run2 := newJavaCA(t, "Wardyn Java conformance run CA 1"), newJavaCA(t, "Wardyn Java conformance run CA 2")
	runID := uuid.NewString()
	id := startJavaBox(t, cli, javaBelowFloorImage, javaBoxOpts{env: javaRunEnv(t, runID, run1, run2), cmd: []string{"sh", "-c", runner.AgentIdleScript}})
	if state := waitJavaState(t, cli, id); !strings.HasPrefix(state, "failed "+runID+".c ") {
		t.Fatalf("the idle script's state = %q, want failed for run %s", state, runID)
	}
	if code, out := javaExec(t, cli, id, nil, `test ! -e /tmp/wardyn-java/truststore.p12 && echo none`); code != 0 || !strings.Contains(out, "none") {
		t.Errorf("a store exists: exit %d %q", code, out)
	}
	if code, out := javaExec(t, cli, id, nil, runner.ExecCAWait+`printf '[%s]' "${JAVA_TOOL_OPTIONS:-}"`); code != 0 || !strings.Contains(out, "[]") {
		t.Errorf("JAVA_TOOL_OPTIONS after an exec: exit %d %q, want it unset", code, out)
	}
	if got, want := issuers(t, cli, id, ""), imageRoots(t, cli, id); !slices.Equal(got, want) {
		t.Errorf("accepted issuers: %d fingerprints, want the image's %d", len(got), len(want))
	}
}

// TestJavaTrustDocker is the end-to-end path through the docker driver on the current 21 image, with the real proxy
// image, one intercepted and one tunneled upstream, and a runner bundle that signs both upstreams. A JVM started the
// way a person's exec starts it reaches both. With a trust store of its own named in JAVA_TOOL_OPTIONS, Wardyn adds
// nothing and the intercepted host fails the handshake (the proxy's own row for that, builtin:tunnel-failed, is not
// read here: the fake control plane keeps none).
func TestJavaTrustDocker(t *testing.T) {
	cli := javaDockerClient(t)
	pullJava(t, cli, javaCurrentImage)
	ensureConformanceNetwork(t, "wardyn-internal")
	now := time.Now()
	cp, corp := mustHopCA(t, now), mustHopCA(t, now)
	id := uuid.NewString()[:8]
	cpHost := "wardyn-javatrust-cp-" + id
	mitmHost, tunnelHost := "mitm-"+id+".corp.test", "tunnel-"+id+".corp.test"
	startHopFake(t, cli, cp, cpHost, uuid.New(), "ca-run-token")
	corpNet := "wardyn-javatrust-" + id
	if _, err := cli.NetworkCreate(context.Background(), corpNet, dockerclient.NetworkCreateOptions{Driver: "bridge"}); err != nil {
		t.Fatalf("create %s: %v", corpNet, err)
	}
	t.Cleanup(func() { _, _ = cli.NetworkRemove(context.Background(), corpNet, dockerclient.NetworkRemoveOptions{}) })
	for _, host := range []string{mitmHost, tunnelHost} {
		fake := startHopFake(t, cli, corp, host, uuid.New(), "ca-run-token")
		if _, err := cli.NetworkConnect(context.Background(), corpNet, dockerclient.NetworkConnectOptions{
			Container: fake, EndpointConfig: &network.EndpointSettings{Aliases: []string{host}}}); err != nil {
			t.Fatalf("connect %s: %v", host, err)
		}
		if _, err := cli.NetworkDisconnect(context.Background(), "wardyn-internal", dockerclient.NetworkDisconnectOptions{Container: fake}); err != nil {
			t.Fatalf("disconnect %s: %v", host, err)
		}
	}
	runCert, runKey := runCAPEM(t, now)
	bundle, _, err := runner.TrustedCABundle(corp.CertPEM)
	if err != nil {
		t.Fatal(err)
	}
	proxyImage := cmp.Or(os.Getenv("WARDYN_TEST_PROXY_IMAGE"), bootEgressProxyImage)
	start := func(t *testing.T, extraEnv map[string]string) string {
		t.Helper()
		file := filepath.Join(t.TempDir(), "trusted-ca.pem")
		if err := os.WriteFile(file, []byte(bundle), 0o644); err != nil {
			t.Fatal(err)
		}
		sub, err := docker.New(docker.Config{ProxyImage: proxyImage, TrustedCAPEM: bundle, TrustedCAFile: file})
		if err != nil {
			t.Fatalf("docker.New: %v", err)
		}
		proxyURL := "http://wardyn-proxy:" + strconv.Itoa(runner.ProxyListenPort)
		env := map[string]string{"HTTPS_PROXY": proxyURL, "https_proxy": proxyURL, "WARDYN_MITM_CA_PEM": runCert}
		runner.SetSandboxCATrustVars(env, false)
		for k, v := range extraEnv {
			env[k] = v
		}
		spec := runner.SandboxSpec{
			RunID:            uuid.New(),
			Image:            javaCurrentImage,
			ConfinementClass: types.CC1,
			Labels:           map[string]string{"wardyn.conformance": "true"},
			Env:              env,
			ProxyConfig: runner.ProxyConfig{
				RunToken:          "ca-run-token",
				ControlPlaneURL:   "https://" + cpHost + ":8443",
				ControlPlaneCAPEM: string(cp.CertPEM),
				MITMCACertPEM:     runCert,
				MITMCAKeyPEM:      runKey,
				MITMHosts:         []string{mitmHost + ":8443"},
				InternalHosts:     []types.InternalHost{{HostSuffix: "corp.test"}},
				Policy:            types.RunPolicySpec{AllowedDomains: []string{mitmHost, tunnelHost}, MinConfinementClass: types.CC1},
			},
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		sb, err := sub.CreateSandbox(ctx, spec)
		if err != nil {
			t.Fatalf("CreateSandbox: %v", err)
		}
		t.Cleanup(func() { _ = sub.KillSandbox(context.Background(), sb.Ref) })
		if _, err := cli.NetworkConnect(ctx, corpNet, dockerclient.NetworkConnectOptions{
			Container: "wardyn-proxy-" + spec.RunID.String(), EndpointConfig: &network.EndpointSettings{}}); err != nil {
			t.Fatalf("connect the proxy to %s: %v", corpNet, err)
		}
		for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
			if _, out := javaExec(t, cli, sb.Ref, nil, "cat /tmp/wardyn-java/state 2>/dev/null"); strings.HasPrefix(strings.TrimSpace(out), "ok ") {
				return sb.Ref
			}
			if time.Now().After(deadline) {
				_, out := javaExec(t, cli, sb.Ref, nil, "cat /tmp/wardyn-java/state 2>&1")
				t.Fatalf("the sandbox never built its Java store; state: %q", out)
			}
		}
	}
	getVia := func(t *testing.T, ref, host string) getAnswer {
		t.Helper()
		code, out := javaExec(t, cli, ref, []string{"GET_JAVA=" + getJava}, `printf '%s' "$GET_JAVA" > /tmp/Get.java && sh -c '`+strings.ReplaceAll(runner.ExecCAWait, "'", `'\''`)+` exec "$@"' sh java /tmp/Get.java https://`+host+`:8443/`)
		return parseGet(code, out)
	}
	t.Run("both upstreams", func(t *testing.T) {
		ref := start(t, nil)
		for _, host := range []string{mitmHost, tunnelHost} {
			if got := getVia(t, ref, host); !got.trusted() {
				t.Errorf("%s: %+v, want exit 0 and OK 202", host, got)
			}
		}
	})
	t.Run("a trust store of the run's own", func(t *testing.T) {
		ref := start(t, map[string]string{"JAVA_TOOL_OPTIONS": "-Djavax.net.ssl.trustStore=/opt/java/openjdk/lib/security/cacerts"})
		if got := getVia(t, ref, mitmHost); !got.untrusted() {
			t.Errorf("the intercepted host with the image's own trust only: %+v, want exit 2 and an UNTRUSTED handshake failure", got)
		}
	})
}

// TestJavaTrustDocker_RestartStartsClean: a stopped container that starts again finds no Java state from the start
// before. Once per idle entrypoint: the non-interactive script (AgentIdleScript) and the interactive `agent-run
// --idle` (the agent-base stub and its library, copied into the image), on the current 21 image. After the first start's
// build the sandbox user writes a stale set into /tmp/wardyn and /tmp/wardyn-java with the same run id and bundle
// (certificate files, a state of ok, a garbage store, a lock and a marker file no Wardyn shell names). The container is
// stopped and started, and the first exec runs at once. Docker removed the tmpfs at the stop, so its listing of the
// state directory has no marker (PID 1 may already have written this start's own lock and state, which carry the
// stale ones' names), it never names the garbage store, and the store it names lists the run's certificate once.
// This drives the container API, not the driver's revive start.
func TestJavaTrustDocker_RestartStartsClean(t *testing.T) {
	cli := javaDockerClient(t)
	run1 := newJavaCA(t, "Wardyn Java conformance run CA 1")
	stub, err := os.ReadFile("../../deploy/images/common/agent-run-stub")
	if err != nil {
		t.Fatal(err)
	}
	lib, err := os.ReadFile("../../deploy/images/common/agent-run-lib.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		idle   string
		cmd    []string
		copies map[string][]byte
		env    []string
	}{
		{"script", "script", []string{"sh", "-c", runner.AgentIdleScript}, nil, nil},
		{"agent-run", "agent-run", []string{"agent-run", "--idle"},
			map[string][]byte{"/usr/local/bin/agent-run": stub, "/usr/local/bin/agent-run-lib.sh": lib},
			[]string{"HOME=/tmp/agent-home", "WARDYN_JAVA_BUILDER=1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID := uuid.NewString()
			env := append(javaRunEnv(t, runID, run1), runner.JavaIdleEnv+"="+tc.idle)
			env = append(env, tc.env...)
			id := startJavaBox(t, cli, javaCurrentImage, javaBoxOpts{env: env, cmd: tc.cmd, copies: tc.copies})
			if state := waitJavaState(t, cli, id); !strings.HasPrefix(state, "ok "+runID+".c ") {
				t.Fatalf("the first start's state = %q, want ok for run %s", state, runID)
			}
			const stale = `printf x > /tmp/wardyn/mitm-ca.pem; printf x > /tmp/wardyn/ca-bundle.pem; printf 'ok %s.c %s\n' "$WARDYN_RUN_ID" "$WARDYN_MITM_CA_P12" > /tmp/wardyn-java/state; ` +
				`printf garbage > /tmp/wardyn-java/truststore.p12; mkdir -p /tmp/wardyn-java/.lock."$WARDYN_RUN_ID".c; printf x > /tmp/wardyn-java/stale-marker`
			if code, out := javaExec(t, cli, id, nil, stale); code != 0 {
				t.Fatalf("write the stale set: exit %d\n%s", code, out)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			if _, err := cli.ContainerStop(ctx, id, dockerclient.ContainerStopOptions{}); err != nil {
				t.Fatalf("stop: %v", err)
			}
			if _, err := cli.ContainerStart(ctx, id, dockerclient.ContainerStartOptions{}); err != nil {
				t.Fatalf("start: %v", err)
			}
			script := `ls -A /tmp/wardyn-java 2>/dev/null; echo ---; ` + runner.ExecCAWait +
				`echo "OPT=$JAVA_TOOL_OPTIONS"; s=${JAVA_TOOL_OPTIONS##*trustStore=}; s=${s%% *}; ` +
				`[ -n "$s" ] && keytool -list -v -keystore "$s" -storetype PKCS12 -storepass wardyn-unused 2>/dev/null | grep -c '^Owner: CN=Wardyn Java conformance run CA 1'; ` +
				`echo "STATE=$(cat /tmp/wardyn-java/state 2>/dev/null | cut -d' ' -f1)"`
			code, out := javaExec(t, cli, id, nil, script)
			listing, rest, _ := strings.Cut(out, "---")
			if strings.Contains(listing, "stale-marker") {
				t.Errorf("the first exec saw the stale marker in /tmp/wardyn-java, so the directory outlived the stop (exit %d):\n%s", code, listing)
			}
			if strings.Contains(rest, "garbage") || !strings.Contains(rest, "OPT=-Djavax.net.ssl.trustStore=/tmp/wardyn-java/truststore.p12") {
				t.Errorf("the exec's store: %q", rest)
			}
			if !strings.Contains(rest, "\n1\n") || !strings.Contains(rest, "STATE=ok") {
				t.Errorf("the store does not list the run's certificate, or this start's state is not ok:\n%s", rest)
			}
		})
	}
}
