// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package guestagent

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

const sensorTestToken = "sensor-test-token-0123456789abcdef0123456"

// sensorRig is a Server whose sensor directory holds a stand-in Tetragon, whose /run is a temp directory and whose
// mount and statfs are fakes that count their calls.
type sensorRig struct {
	s      *Server
	run    string
	mounts int
	magic  int64
}

func newSensorRig(t *testing.T) *sensorRig {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "tetragon"), nil, 0o700); err != nil {
		t.Fatal(err)
	}
	run := t.TempDir()
	if err := os.Chmod(run, 0o755); err != nil {
		t.Fatal(err)
	}
	r := &sensorRig{run: run, magic: unix.TMPFS_MAGIC}
	r.s = &Server{RunDir: run, SensorDir: bin,
		MountSensorTmpfs: func(string) error { r.mounts++; return nil },
		Statfs:           func(_ string, st *unix.Statfs_t) error { st.Type = r.magic; return nil }}
	return r
}

func sensorInit(proxyURL string) Init {
	in := Init{GuestSensor: &GuestSensorInit{Token: sensorTestToken}}
	if proxyURL != "" {
		in.Env = map[string]string{"WARDYN_PROXY_URL": proxyURL}
	}
	return in
}

func TestInit_RedactsGuestSensorToken(t *testing.T) {
	in := Init{GuestSensor: &GuestSensorInit{Token: sensorTestToken}}
	var logged bytes.Buffer
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("init", "init", in)
	for name, got := range map[string]string{
		"String":   in.String(),
		"GoString": in.GoString(),
		"LogValue": logged.String(),
		"Sprintf":  fmt.Sprintf("%v %+v %#v", in, in, in),
		"pointer":  fmt.Sprintf("%v %+v", in.GuestSensor, in.GuestSensor),
	} {
		if strings.Contains(got, sensorTestToken) {
			t.Errorf("%s prints the token: %s", name, got)
		}
	}
	if !strings.Contains(in.String(), "[redacted]") {
		t.Errorf("String does not show the token as redacted: %s", in.String())
	}
}

func TestStartGuestSensor_AbsentWithoutBinary(t *testing.T) {
	r := newSensorRig(t)
	r.s.SensorDir = t.TempDir()
	state, reason := r.s.startGuestSensor(sensorInit("http://10.0.0.2:3128"))
	if state != GuestSensorAbsent || reason != "no_sensor_in_image" || r.mounts != 0 {
		t.Fatalf("state %q reason %q mounts %d", state, reason, r.mounts)
	}
}

func TestStartGuestSensor_NoProxyURL(t *testing.T) {
	r := newSensorRig(t)
	state, reason := r.s.startGuestSensor(sensorInit(""))
	if state != GuestSensorFailed || reason != "no_proxy_url" || r.mounts != 0 {
		t.Fatalf("state %q reason %q mounts %d", state, reason, r.mounts)
	}
}

func TestStartGuestSensor_BadProxyURL(t *testing.T) {
	for name, raw := range map[string]string{
		"user info": "http://u:p@10.0.0.2:3128",
		"https":     "https://10.0.0.2:3128",
		"path":      "http://10.0.0.2:3128/x",
		"query":     "http://10.0.0.2:3128?a=1",
		"no port":   "http://10.0.0.2",
	} {
		r := newSensorRig(t)
		state, reason := r.s.startGuestSensor(sensorInit(raw))
		if state != GuestSensorFailed || reason != "bad_proxy_url" || r.mounts != 0 {
			t.Errorf("%s: state %q reason %q mounts %d", name, state, reason, r.mounts)
		}
	}
	if ep, reason := guestSensorEndpoint("http://10.0.0.2:3128/"); ep != "http://10.0.0.2:3128/wardyn/v1/guest-sensor" || reason != "" {
		t.Errorf("a plain proxy URL gave %q %q", ep, reason)
	}
}

func noTokenAnywhere(t *testing.T, root string) {
	t.Helper()
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, "/token") {
			if b, _ := os.ReadFile(p); strings.Contains(string(b), sensorTestToken) {
				t.Errorf("the token was written to %s", p)
			}
		}
		return nil
	})
}

func TestStartGuestSensor_RefusesUnsafeRunDir(t *testing.T) {
	const proxy = "http://10.0.0.2:3128"
	t.Run("group-writable run dir", func(t *testing.T) {
		r := newSensorRig(t)
		if err := os.Chmod(r.run, 0o775); err != nil {
			t.Fatal(err)
		}
		state, reason := r.s.startGuestSensor(sensorInit(proxy))
		if state != GuestSensorFailed || reason != "sensor_dir_unsafe" || r.mounts != 0 {
			t.Fatalf("state %q reason %q mounts %d", state, reason, r.mounts)
		}
		noTokenAnywhere(t, r.run)
	})
	t.Run("sensor dir is a symbolic link", func(t *testing.T) {
		r := newSensorRig(t)
		elsewhere := t.TempDir()
		if err := os.Symlink(elsewhere, filepath.Join(r.run, sensorRunDirName)); err != nil {
			t.Fatal(err)
		}
		state, reason := r.s.startGuestSensor(sensorInit(proxy))
		if state != GuestSensorFailed || reason != "sensor_dir_unsafe" || r.mounts != 0 {
			t.Fatalf("state %q reason %q mounts %d", state, reason, r.mounts)
		}
		noTokenAnywhere(t, elsewhere)
	})
	t.Run("sensor dir is not empty", func(t *testing.T) {
		r := newSensorRig(t)
		dir := filepath.Join(r.run, sensorRunDirName)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{"token", "export.log"} {
			if err := os.WriteFile(filepath.Join(dir, f), []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		state, reason := r.s.startGuestSensor(sensorInit(proxy))
		if state != GuestSensorFailed || reason != "sensor_dir_unsafe" || r.mounts != 0 {
			t.Fatalf("state %q reason %q mounts %d", state, reason, r.mounts)
		}
		if b, _ := os.ReadFile(filepath.Join(dir, "token")); string(b) != "old" {
			t.Fatalf("the old token was touched: %q", b)
		}
	})
	t.Run("not a tmpfs", func(t *testing.T) {
		r := newSensorRig(t)
		r.magic = 0
		state, reason := r.s.startGuestSensor(sensorInit(proxy))
		if state != GuestSensorFailed || reason != "sensor_dir_unsafe" {
			t.Fatalf("state %q reason %q", state, reason)
		}
		noTokenAnywhere(t, r.run)
	})
}

func TestStartGuestSensor_TokenFileExclusive(t *testing.T) {
	r := newSensorRig(t)
	r.s.MountSensorTmpfs = func(dir string) error {
		r.mounts++
		return errors.Join(os.WriteFile(filepath.Join(dir, "token"), []byte("planted"), 0o600))
	}
	state, reason := r.s.startGuestSensor(sensorInit("http://10.0.0.2:3128"))
	if state != GuestSensorFailed || reason != "sensor_dir_unsafe" {
		t.Fatalf("state %q reason %q", state, reason)
	}
	if b, _ := os.ReadFile(filepath.Join(r.run, sensorRunDirName, "token")); string(b) != "planted" {
		t.Fatalf("a token file that was already there was overwritten: %q", b)
	}
}

func TestStartGuestSensor_NilMountAnswersStartFailed(t *testing.T) {
	r := newSensorRig(t)
	r.s.MountSensorTmpfs = nil
	state, reason := r.s.startGuestSensor(sensorInit("http://10.0.0.2:3128"))
	if state != GuestSensorFailed || reason != "start_failed" {
		t.Fatalf("state %q reason %q", state, reason)
	}
}
