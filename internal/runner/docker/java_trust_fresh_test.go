// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"log/slog"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func javaSpec(env map[string]string) runner.SandboxSpec {
	s := testSpec()
	s.Env = env
	return s
}

// TestJavaTrustFreshTmp: a mount, a drive or an image VOLUME at or under /tmp/wardyn-java would sit over the
// agent's tmpfs and outlive a stop, so the sandbox gets the off marker (and one Warn); a VOLUME at /tmp itself or at
// a sibling path leaves the env alone, an inspect error counts as a hit, and an env already off makes no inspect.
func TestJavaTrustFreshTmp(t *testing.T) {
	ctx := context.Background()
	hits := map[string]func(f *fakeDocker, s *runner.SandboxSpec){
		"mount at the directory": func(f *fakeDocker, s *runner.SandboxSpec) {
			s.Mounts = []runner.Mount{{Source: "/h", Target: "/tmp/wardyn-java"}}
		},
		"mount below it": func(f *fakeDocker, s *runner.SandboxSpec) {
			s.Mounts = []runner.Mount{{Source: "/h", Target: "/tmp/wardyn-java/x"}}
		},
		"drive below it": func(f *fakeDocker, s *runner.SandboxSpec) {
			s.Drives = []types.DriveMount{{Target: "/tmp/wardyn-java/d"}}
		},
		"image volume": func(f *fakeDocker, s *runner.SandboxSpec) {
			f.imageVolumes = map[string][]string{s.Image: {"/tmp/wardyn-java"}}
		},
		"image volume below": func(f *fakeDocker, s *runner.SandboxSpec) {
			f.imageVolumes = map[string][]string{s.Image: {"/tmp/wardyn-java/x/"}}
		},
		"image cannot be inspected": func(f *fakeDocker, s *runner.SandboxSpec) { delete(f.images, s.Image) },
	}
	for name, setup := range hits {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
			t.Cleanup(func() { slog.SetDefault(old) })
			f := newFakeDocker()
			f.images["busybox:latest"] = true
			spec := javaSpec(map[string]string{"WARDYN_MITM_CA_PEM": "pem", runner.JavaTrustEnv: "p12", runner.JavaTrustSumsEnv: "fp", "FOO": "bar"})
			setup(f, &spec)
			env := newTestDriver(f).javaTrustFreshTmp(ctx, spec)
			if env[runner.JavaTrustOffEnv] != "off" || env[runner.JavaNoStateEnv] != "1" || env[runner.JavaTrustEnv] != "" || env["FOO"] != "bar" {
				t.Errorf("env = %v, want the off marker, no store and the rest kept", env)
			}
			if _, set := spec.Env[runner.JavaTrustOffEnv]; set || spec.Env[runner.JavaTrustEnv] == "" {
				t.Errorf("the caller's map changed: %v", spec.Env)
			}
			if strings.Count(log.String(), "/tmp/wardyn-java is under a mount") != 1 {
				t.Errorf("log = %q, want one Warn", log.String())
			}
		})
	}
	for name, vols := range map[string][]string{"/tmp": {"/tmp"}, "/tmp/wardyn": {"/tmp/wardyn"}, "/tmp/cache": {"/tmp/cache"}, "a lookalike": {"/tmp/wardyn-javax"}} {
		t.Run("volume at "+name, func(t *testing.T) {
			f := newFakeDocker()
			f.images["busybox:latest"] = true
			f.imageVolumes = map[string][]string{"busybox:latest": vols}
			env := newTestDriver(f).javaTrustFreshTmp(ctx, javaSpec(map[string]string{"WARDYN_MITM_CA_PEM": "pem", runner.JavaTrustEnv: "p12"}))
			if _, set := env[runner.JavaTrustOffEnv]; set || env[runner.JavaTrustEnv] != "p12" {
				t.Errorf("env = %v, want it as it was", env)
			}
		})
	}
	t.Run("no CA at all makes no inspect and issues the no-state marker", func(t *testing.T) {
		f := newFakeDocker() // the image is absent: an inspect would fail
		spec := javaSpec(map[string]string{"FOO": "bar"})
		env := newTestDriver(f).javaTrustFreshTmp(ctx, spec)
		if len(env) != 2 || env["FOO"] != "bar" || env[runner.JavaNoStateEnv] != "1" {
			t.Errorf("env = %v, want FOO and the no-state marker only", env)
		}
		if len(spec.Env) != 1 {
			t.Errorf("the caller's map changed: %v", spec.Env)
		}
		if env := newTestDriver(f).javaTrustFreshTmp(ctx, javaSpec(nil)); env[runner.JavaNoStateEnv] != "1" {
			t.Errorf("a nil env got %v, want the no-state marker", env)
		}
	})
	t.Run("a mount there is left alone even with no CA", func(t *testing.T) {
		f := newFakeDocker()
		spec := javaSpec(map[string]string{"FOO": "bar"})
		spec.Mounts = []runner.Mount{{Source: "/h", Target: "/tmp/wardyn-java"}}
		if env := newTestDriver(f).javaTrustFreshTmp(ctx, spec); env[runner.JavaNoStateEnv] != "1" {
			t.Errorf("env = %v, want the no-state marker", env)
		}
	})
	t.Run("a runner bundle alone counts as a CA", func(t *testing.T) {
		f := newFakeDocker() // the image is absent: the inspect fails, which is a hit
		d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", TrustedCAPEM: "runner-ca-pem"})
		if env := d.javaTrustFreshTmp(ctx, javaSpec(map[string]string{"FOO": "bar"})); env[runner.JavaTrustOffEnv] != "off" || env[runner.JavaNoStateEnv] != "1" {
			t.Errorf("env = %v, want the off and no-state markers", env)
		}
	})
	for name, mut := range map[string]func(*runner.SandboxSpec){
		"nothing there": func(*runner.SandboxSpec) {},
		"a mount there": func(s *runner.SandboxSpec) { s.Mounts = []runner.Mount{{Source: "/h", Target: "/tmp/wardyn-java"}} },
		"a drive there": func(s *runner.SandboxSpec) { s.Drives = []types.DriveMount{{Target: "/tmp/wardyn-java/x"}} },
	} {
		t.Run("already off makes no inspect and issues the no-state marker, "+name, func(t *testing.T) {
			f := newFakeDocker() // the image is absent: an inspect would fail
			spec := javaSpec(map[string]string{runner.JavaTrustOffEnv: "off"})
			mut(&spec)
			env := newTestDriver(f).javaTrustFreshTmp(ctx, spec)
			if env[runner.JavaTrustOffEnv] != "off" || env[runner.JavaNoStateEnv] != "1" || len(env) != 2 {
				t.Errorf("env = %v, want the off and no-state markers", env)
			}
		})
	}
}

// TestCreateSandbox_NoStateMarkerReachesTheContainer: the marker rides the container's own env, which wins over any
// ENV the image sets, so a run with no CA or with Java trust off tells every shell to leave /tmp/wardyn-java alone
// even when the image supplies a trust variable of its own (the shell tests cover that side); a run that builds a store does not carry it.
func TestCreateSandbox_NoStateMarkerReachesTheContainer(t *testing.T) {
	for name, tc := range map[string]struct {
		env  map[string]string
		want bool
	}{
		"no CA":            {env: map[string]string{"FOO": "bar"}, want: true},
		"switched off":     {env: map[string]string{runner.JavaTrustOffEnv: "off", "WARDYN_MITM_CA_PEM": "pem"}, want: true},
		"a store is built": {env: map[string]string{"WARDYN_MITM_CA_PEM": "pem", runner.JavaTrustEnv: "p12"}, want: false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeDocker()
			f.images["busybox:latest"] = true
			spec := testSpec()
			spec.Env = tc.env
			sb, err := newTestDriver(f).CreateSandbox(context.Background(), spec)
			if err != nil {
				t.Fatal(err)
			}
			if v, has := envValue(f.containers[sb.Ref].cfg.Env, runner.JavaNoStateEnv); has != tc.want || has && v != "1" {
				t.Errorf("env %v: the no-state marker is %q, present %v, want present %v", f.containers[sb.Ref].cfg.Env, v, has, tc.want)
			}
		})
	}
}

// TestAgentHostConfig_TmpIsTmpfs pins the freshness the Java state relies on: the agent's /tmp is a tmpfs, which the
// daemon removes when the container stops, on both create paths.
func TestAgentHostConfig_TmpIsTmpfs(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	sb, err := newTestDriver(f).CreateSandbox(context.Background(), testSpec())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := f.containers[sb.Ref].host.Tmpfs["/tmp"]; !ok {
		t.Errorf("CreateSandbox: Tmpfs = %v, want /tmp", f.containers[sb.Ref].host.Tmpfs)
	}
	f2 := newImportFake()
	stream, set := importStream(t, 10)
	isb, _, err := newTestDriver(f2).ImportSandbox(context.Background(), importSpec(), set, 16<<10, stream)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := f2.containers[isb.Ref].host.Tmpfs["/tmp"]; !ok {
		t.Errorf("ImportSandbox: Tmpfs = %v, want /tmp", f2.containers[isb.Ref].host.Tmpfs)
	}
}

// TestCreateSandbox_AdvertisesJavaIdle: with a CA, the container's env names the idle entrypoint (script, or agent-run
// when interactive), never the Kubernetes volume marker; with no CA it names neither.
func TestCreateSandbox_AdvertisesJavaIdle(t *testing.T) {
	for _, interactive := range []bool{false, true} {
		for _, withCA := range []bool{true, false} {
			for _, viaImport := range []bool{false, true} {
				env := map[string]string{"FOO": "bar", runner.JavaIdleEnv: "forged", runner.JavaVolumeEnv: "1"}
				if withCA {
					env[runner.JavaTrustEnv] = "p12"
				}
				var got []string
				if viaImport {
					f := newImportFake()
					spec := importSpec()
					spec.Env, spec.Interactive = env, interactive
					stream, set := importStream(t, 10)
					sb, _, err := newTestDriver(f).ImportSandbox(context.Background(), spec, set, 16<<10, stream)
					if err != nil {
						t.Fatal(err)
					}
					got = f.containers[sb.Ref].cfg.Env
				} else {
					f := newFakeDocker()
					f.images["busybox:latest"] = true
					spec := testSpec()
					spec.Env, spec.Interactive = env, interactive
					sb, err := newTestDriver(f).CreateSandbox(context.Background(), spec)
					if err != nil {
						t.Fatal(err)
					}
					got = f.containers[sb.Ref].cfg.Env
				}
				want := map[bool]string{false: "script", true: "agent-run"}[interactive]
				has := func(e string) bool { return slices.Contains(got, e) }
				if withCA && !has(runner.JavaIdleEnv+"="+want) || !withCA && slices.ContainsFunc(got, func(e string) bool { return strings.HasPrefix(e, runner.JavaIdleEnv+"=") }) {
					t.Errorf("interactive=%v ca=%v import=%v: env %v", interactive, withCA, viaImport, got)
				}
				if slices.ContainsFunc(got, func(e string) bool { return strings.HasPrefix(e, runner.JavaVolumeEnv+"=") }) {
					t.Errorf("interactive=%v ca=%v import=%v: a volume marker reached a Docker container: %v", interactive, withCA, viaImport, got)
				}
			}
		}
	}
}

func javaTestPEM(t *testing.T, cn string) string {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: cn}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func envValue(env []string, key string) (string, bool) {
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, key+"="); ok {
			return v, true
		}
	}
	return "", false
}

// TestWithRunnerTrustedCA_JavaTrustHoldsRunnerBundle: the Java store the runner derives after appending its own
// bundle holds the run's certificate and the runner's; and with the server's off marker in the env, none.
func TestWithRunnerTrustedCA_JavaTrustHoldsRunnerBundle(t *testing.T) {
	runPEM, runnerPEM := javaTestPEM(t, "run"), javaTestPEM(t, "runner")
	d := newWithClient(newFakeDocker(), Config{ProxyImage: "wardyn-proxy:dev", TrustedCAPEM: runnerPEM})
	env := d.withRunnerTrustedCA(map[string]string{"WARDYN_MITM_CA_PEM": runPEM})
	want := map[string]string{"WARDYN_MITM_CA_PEM": runPEM + "\n" + runnerPEM}
	runner.SetSandboxJavaTrust(want)
	if env[runner.JavaTrustEnv] == "" || env[runner.JavaTrustEnv] != want[runner.JavaTrustEnv] {
		t.Fatalf("the store does not hold the run's and the runner's certificates")
	}
	if _, err := base64.StdEncoding.DecodeString(env[runner.JavaTrustEnv]); err != nil {
		t.Fatal(err)
	}
}

func TestWithRunnerTrustedCA_JavaTrustOffMarker(t *testing.T) {
	d := newWithClient(newFakeDocker(), Config{ProxyImage: "wardyn-proxy:dev", TrustedCAPEM: javaTestPEM(t, "runner")})
	off := d.withRunnerTrustedCA(map[string]string{runner.JavaTrustOffEnv: "off", runner.JavaTrustEnv: "stale"})
	if _, ok := off[runner.JavaTrustEnv]; ok {
		t.Errorf("a store survived the off marker: %v", off)
	}
	if on := d.withRunnerTrustedCA(map[string]string{}); on[runner.JavaTrustEnv] == "" {
		t.Error("no store without the marker")
	}
}

// TestMoveImport_HonoursJavaTrustOffMarker: a move import whose spec env carries the off marker creates the container
// with no store; one without it (a record from before the marker) creates it with one.
func TestMoveImport_HonoursJavaTrustOffMarker(t *testing.T) {
	for _, off := range []bool{true, false} {
		f := newImportFake()
		d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", TrustedCAPEM: javaTestPEM(t, "runner")})
		spec := importSpec()
		spec.Env = map[string]string{"WARDYN_MITM_CA_PEM": javaTestPEM(t, "run")}
		if off {
			spec.Env[runner.JavaTrustOffEnv] = "off"
		}
		stream, set := importStream(t, 10)
		sb, _, err := d.ImportSandbox(context.Background(), spec, set, 16<<10, stream)
		if err != nil {
			t.Fatal(err)
		}
		if _, has := envValue(f.containers[sb.Ref].cfg.Env, runner.JavaTrustEnv); has == off {
			t.Errorf("marker=%v: the container has a store = %v", off, has)
		}
	}
}

// TestCreateSandbox_ExecLessBuildsInline: an exec-less runtime (krun) runs the task as the container's main process
// and never the idle script, so it advertises an inline build (the task's agent-run builds before the task starts,
// and nothing waits for an idle builder); an exec runtime on the same spec still advertises the idle script. With no
// CA, neither says anything.
func TestCreateSandbox_ExecLessBuildsInline(t *testing.T) {
	for _, runtime := range []string{"krun", "exec"} {
		for _, withCA := range []bool{true, false} {
			f := newFakeDocker()
			f.images["busybox:latest"] = true
			spec := testSpec()
			if runtime == "krun" {
				f.info = infoWithRuntimes("krun") // CC3 via krun: exec-less, the agent is deferred
				spec.ConfinementClass = types.CC3
			}
			d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev"})
			spec.Env = map[string]string{"FOO": "bar"}
			if withCA {
				spec.Env[runner.JavaTrustEnv] = "p12"
			}
			sb, err := d.CreateSandbox(context.Background(), spec)
			if err != nil {
				t.Fatalf("%s: %v", runtime, err)
			}
			var env []string
			if runtime == "krun" {
				d.mu.Lock()
				p := d.pending[sb.Ref]
				d.mu.Unlock()
				if p == nil {
					t.Fatalf("krun: no deferred agent for %s", sb.Ref)
				}
				env = p.cfg.Env
			} else {
				env = f.containers[sb.Ref].cfg.Env
			}
			v, has := envValue(env, runner.JavaIdleEnv)
			want := map[string]string{"krun": runner.JavaIdleInline, "exec": "script"}[runtime]
			if withCA && (!has || v != want) || !withCA && has {
				t.Errorf("%s ca=%v: idle marker %q, present %v, want %q when there is a CA and none otherwise", runtime, withCA, v, has, want)
			}
		}
	}
}

// TestCreateMCPSandbox_CarriesNoJavaTrustVars: an MCP sandbox's platform env is a closed list, so the Java store
// variables the runner's own CA would add stay out of it, while the CA trust variables it always had remain.
func TestCreateMCPSandbox_CarriesNoJavaTrustVars(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	f.images["wardyn-proxy:dev"] = true
	d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", TrustedCAPEM: javaTestPEM(t, "runner")})
	spec := mcpTestSpec(0, types.CC1)
	spec.PlatformEnv = map[string]string{"WARDYN_MCP_LAUNCH_JSON": `{"command":"files-server"}`, "WARDYN_MITM_CA_PEM": javaTestPEM(t, "run")}
	if _, err := d.CreateMCPSandbox(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	env := f.containers[mcpContainerName(spec.ID.RunID, 0)].cfg.Env
	if _, ok := envValue(env, "WARDYN_MITM_CA_PEM"); !ok {
		t.Errorf("the CA trust variables are gone: %v", env)
	}
	for _, k := range []string{runner.JavaTrustEnv, runner.JavaTrustSumsEnv, runner.JavaIdleEnv, runner.JavaVolumeEnv, runner.JavaNoStateEnv} {
		if v, has := envValue(env, k); has {
			t.Errorf("%s=%q reached an MCP sandbox", k, v)
		}
	}
	if len(spec.PlatformEnv) != 2 {
		t.Errorf("the caller's PlatformEnv was changed: %v", spec.PlatformEnv)
	}
}
