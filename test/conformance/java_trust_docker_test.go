// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package conformance_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	_ "embed"
	"encoding/hex"
	"encoding/pem"
	"io"
	"math/big"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	dockerclient "github.com/moby/moby/client"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

//go:embed testdata/Issuers.java
var issuersJava string

// javaTrustImages are the JDK images the Java trust store is built and read on, each pinned by its index digest.
var javaTrustImages = []struct{ name, ref string }{
	{"8u302", "eclipse-temurin@sha256:ba207c700b801d4e6118a594f16f7fec0fe346cf66da10e58769cde92843a48d"},
	{"11.0.12", "eclipse-temurin@sha256:08c608c75bd1874015929a2813680793fe55c8a611e70387ca1466ecd59c656f"},
	{"8", "eclipse-temurin@sha256:dafe6ad218800adf864e5e1f8cac3d98853dba6c3aa4bf7895db49f0a61826c3"},
	{"11", "eclipse-temurin@sha256:09063c388f8fd8d18fa3d2f1f3652a46ff97334d059759c84f2eb2e9d22bcfb7"},
	{"17", "eclipse-temurin@sha256:b5af7f7691bff3fca9ec46c92bfaf500d60a45247d22d6aee42720fbe8377568"},
	{"21", "eclipse-temurin@sha256:73dd209efe96942232140009bcd46ed51ce706dee0e42f6107656c25a0eab7ba"},
	{"25", "eclipse-temurin@sha256:ce2ef9d2d67a68de5e196d4de9d743327c44a10b57fe02ec39f572c652cacfd3"},
}

func javaConformanceCA(t *testing.T, cn string) (*x509.Certificate, string) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return c, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func javaFingerprint(c *x509.Certificate) string {
	sum := sha256.Sum256(c.Raw)
	return hex.EncodeToString(sum[:])
}

var javaFingerprintLine = regexp.MustCompile(`^[0-9a-f]{64}$`)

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

// fingerprintLines is the sorted, distinct fingerprints in an exec's output.
func fingerprintLines(out string) []string {
	var got []string
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		if javaFingerprintLine.MatchString(l) {
			got = append(got, l)
		}
	}
	slices.Sort(got)
	return slices.Compact(got)
}

// TestJavaTrustJDKMatrix runs the idle script's build, and then a JVM's default trust, on each JDK image as an
// unprivileged user: the store is the sandbox user's, and the JVM's accepted issuers are the image's own roots plus the
// run's certificates; a command-line trust store is the image's own, untouched by Wardyn.
func TestJavaTrustJDKMatrix(t *testing.T) {
	if os.Getenv("WARDYN_TEST_DOCKER") != "1" {
		t.Skip("WARDYN_TEST_DOCKER=1 not set; skipping the Java trust matrix")
	}
	cli, err := dockerclient.New(dockerclient.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	c1, pem1 := javaConformanceCA(t, "Wardyn Java conformance CA 1")
	c2, pem2 := javaConformanceCA(t, "Wardyn Java conformance CA 2")
	env := map[string]string{"WARDYN_MITM_CA_PEM": pem1 + pem2}
	runner.SetSandboxJavaTrust(env)
	if env[runner.JavaTrustEnv] == "" {
		t.Fatal("no store was encoded for the test CAs")
	}
	for _, img := range javaTrustImages {
		t.Run(img.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			pull, err := cli.ImagePull(ctx, img.ref, dockerclient.ImagePullOptions{})
			if err != nil {
				t.Fatalf("pull %s: %v", img.ref, err)
			}
			_, _ = io.Copy(io.Discard, pull)
			_ = pull.Close()
			runID := uuid.NewString()
			cenv := []string{"WARDYN_RUN_ID=" + runID}
			for _, k := range []string{"WARDYN_MITM_CA_PEM", runner.JavaTrustEnv, runner.JavaTrustSumsEnv} {
				cenv = append(cenv, k+"="+env[k])
			}
			created, err := cli.ContainerCreate(ctx, dockerclient.ContainerCreateOptions{
				Config:     &container.Config{Image: img.ref, User: "1000:1000", Env: cenv, Cmd: []string{"sh", "-c", runner.AgentIdleScript}},
				HostConfig: &container.HostConfig{Tmpfs: map[string]string{"/tmp": "rw,mode=1777"}},
			})
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			t.Cleanup(func() {
				_, _ = cli.ContainerRemove(context.Background(), created.ID, dockerclient.ContainerRemoveOptions{Force: true})
			})
			if _, err := cli.ContainerStart(ctx, created.ID, dockerclient.ContainerStartOptions{}); err != nil {
				t.Fatalf("start: %v", err)
			}
			var state string
			for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
				_, state = javaExec(t, cli, created.ID, nil, "cat /tmp/wardyn-java/state 2>/dev/null")
				if strings.Contains(state, "ok ") || strings.Contains(state, "failed ") || strings.Contains(state, "none ") {
					break
				}
			}
			if !strings.Contains(state, "ok "+runID+".c ") {
				t.Fatalf("the idle script's state = %q, want ok for run %s", state, runID)
			}
			if code, out := javaExec(t, cli, created.ID, nil, `stat -c '%u %a' /tmp/wardyn-java/truststore.p12`); code != 0 || !strings.Contains(out, "1000 644") {
				t.Errorf("the store's owner and mode = %q (exit %d), want 1000 644", out, code)
			}
			const locate = `h=$(dirname $(dirname $(readlink -f $(command -v keytool)))); if [ -d "$h/jre/lib/security" ]; then h="$h/jre"; fi; cacerts="$h/lib/security/cacerts"; `
			_, rfc := javaExec(t, cli, created.ID, nil, locate+`keytool -list -rfc -keystore "$cacerts" -storepass changeit 2>/dev/null`)
			want := map[string]bool{javaFingerprint(c1): true, javaFingerprint(c2): true}
			rest := []byte(rfc)
			for {
				var blk *pem.Block
				blk, rest = pem.Decode(rest)
				if blk == nil {
					break
				}
				if c, err := x509.ParseCertificate(blk.Bytes); err == nil {
					want[javaFingerprint(c)] = true
				}
			}
			var wantList []string
			for f := range want {
				wantList = append(wantList, f)
			}
			slices.Sort(wantList)
			prepare := `mkdir -p /tmp/jt && printf '%s' "$ISSUERS_JAVA" > /tmp/jt/Issuers.java && javac -d /tmp/jt /tmp/jt/Issuers.java && `
			code, out := javaExec(t, cli, created.ID, []string{"ISSUERS_JAVA=" + issuersJava}, runner.ExecCAWait+runner.ExecJavaTrust+prepare+`java -cp /tmp/jt Issuers`)
			if got := fingerprintLines(out); code != 0 || !slices.Equal(got, wantList) {
				t.Errorf("accepted issuers: exit %d, %d fingerprints, want %d (the image's roots plus the run's two)\n%s", code, len(got), len(wantList), out)
			}
			// A trust store on the command line is the JDK's own, with no Wardyn type or password paired with it.
			code, out = javaExec(t, cli, created.ID, nil, runner.ExecCAWait+runner.ExecJavaTrust+locate+`java -Djavax.net.ssl.trustStore="$cacerts" -cp /tmp/jt Issuers`)
			var image []string
			for _, f := range wantList {
				if f != javaFingerprint(c1) && f != javaFingerprint(c2) {
					image = append(image, f)
				}
			}
			if got := fingerprintLines(out); code != 0 || !slices.Equal(got, image) {
				t.Errorf("a command-line trust store: exit %d, %d fingerprints, want the image's %d\n%s", code, len(got), len(image), out)
			}
		})
	}
}
