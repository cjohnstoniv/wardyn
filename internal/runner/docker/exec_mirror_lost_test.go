// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// mirrorLostDocker is the fake daemon with the recorder's mirror-loss sidecar present in the agent container when lost
// is set, absent otherwise, and the paths of the sidecar reads it was asked for.
type mirrorLostDocker struct {
	*fakeDocker
	lost  bool
	pmu   sync.Mutex
	asked []string
}

func (m *mirrorLostDocker) CopyFromContainer(ctx context.Context, id string, o client.CopyFromContainerOptions) (client.CopyFromContainerResult, error) {
	if !strings.HasSuffix(o.SourcePath, types.RecorderMirrorLostExt) {
		return m.fakeDocker.CopyFromContainer(ctx, id, o)
	}
	m.pmu.Lock()
	m.asked = append(m.asked, o.SourcePath)
	m.pmu.Unlock()
	if !m.lost {
		return client.CopyFromContainerResult{}, fakeNotFound{msg: "no such path: " + o.SourcePath}
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	body := "the terminal copy lacks output\n"
	_ = tw.WriteHeader(&tar.Header{Name: path.Base(o.SourcePath), Typeflag: tar.TypeReg, Mode: 0o640, Size: int64(len(body))})
	_, _ = tw.Write([]byte(body))
	_ = tw.Close()
	return client.CopyFromContainerResult{Content: io.NopCloser(&buf)}, nil
}

func (m *mirrorLostDocker) sidecarReads() []string {
	m.pmu.Lock()
	defer m.pmu.Unlock()
	return append([]string(nil), m.asked...)
}

// A recorded exec whose stream ends cleanly is ended with an error when its recorder left the mirror-loss sidecar: the
// stream is the recorder's terminal copy, and it lacks output, so the run's output must not be vouched complete. With
// no sidecar the drain ends cleanly, as before. The sidecar is read once, after the stream's end, at the recorder's
// cast directory under the run's id.
func TestExec_ARecorderMirrorLossEndsTheDrainIncomplete(t *testing.T) {
	for _, lost := range []bool{false, true} {
		f := newFakeDocker()
		f.images["busybox:latest"] = true
		m := &mirrorLostDocker{fakeDocker: f, lost: lost}
		d := newWithClient(m, Config{ProxyImage: "wardyn-proxy:dev", Record: true})
		out := &drainSpyBuffer{}
		spec := testSpec()
		spec.ExecOutput = out
		sb, err := d.CreateSandbox(context.Background(), spec)
		if err != nil {
			t.Fatalf("CreateSandbox: %v", err)
		}
		if _, err := d.Exec(context.Background(), sb.Ref, []string{"agent-run", "task"}); err != nil {
			t.Fatalf("Exec: %v", err)
		}
		var endErr error
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			_, ended, err := out.counts()
			if ended == 1 {
				endErr = err
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("lost %v: the drain never ended", lost)
			}
		}
		if lost && !errors.Is(endErr, errRecorderMirrorLost) {
			t.Errorf("lost %v: the drain ended with %v, want errRecorderMirrorLost", lost, endErr)
		}
		if !lost && endErr != nil {
			t.Errorf("lost %v: the drain ended with %v, want a clean EOF", lost, endErr)
		}
		want := path.Join(defaultCastDir, spec.RunID.String()+types.RecorderMirrorLostExt)
		if got := m.sidecarReads(); len(got) != 1 || got[0] != want {
			t.Errorf("lost %v: sidecar reads = %v, want one of %s", lost, got, want)
		}
	}
}
