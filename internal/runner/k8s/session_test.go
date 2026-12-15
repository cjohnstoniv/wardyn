// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// TestEnvWrapScript is M5's table test: embedded single-quote, spaces, and
// an entry with no '=' (a bare name, exported as is).
func TestEnvWrapScript(t *testing.T) {
	cases := []struct {
		name string
		env  []string
		argv []string
		want string
	}{
		{
			name: "simple",
			env:  []string{"FOO=bar"},
			argv: []string{"echo", "hi"},
			want: "export FOO='bar'; exec 'echo' 'hi'",
		},
		{
			name: "embedded single quote in value",
			env:  []string{"FOO=it's"},
			argv: []string{"echo"},
			want: `export FOO='it'\''s'; exec 'echo'`,
		},
		{
			name: "spaces in value and argv",
			env:  []string{"MSG=hello world"},
			argv: []string{"echo", "a b"},
			want: "export MSG='hello world'; exec 'echo' 'a b'",
		},
		{
			name: "entry with no =",
			env:  []string{"MALFORMED"},
			argv: []string{"true"},
			want: "export MALFORMED; exec 'true'",
		},
		{
			name: "multiple env vars",
			env:  []string{"A=1", "B=2"},
			argv: []string{"cmd"},
			want: "export A='1' B='2'; exec 'cmd'",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := envWrapScript(tc.env, tc.argv); err != nil || got != tc.want {
				t.Errorf("envWrapScript(%v, %v) = %q, %v, want %q", tc.env, tc.argv, got, err, tc.want)
			}
		})
	}
}

// An env name is written into the script unquoted, so only a shell identifier
// is accepted. The refusal names the name and never the value.
func TestEnvWrapScript_RefusesNonIdentifierNames(t *testing.T) {
	for _, kv := range []string{"=s3cr3t", "1A=s3cr3t", "A-B=s3cr3t", "A B=s3cr3t", "A;touch x=s3cr3t", "$(id)=s3cr3t", "A`id`", "A\nB=s3cr3t", "\u00e9=s3cr3t"} {
		got, err := envWrapScript([]string{"OK=1", kv}, []string{"true"})
		if err == nil {
			t.Errorf("envWrapScript(%q) = %q, want an error", kv, got)
		} else if strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("envWrapScript(%q) error %q carries the value", kv, err)
		}
	}
}

// Values with quotes, spaces, newlines and shell syntax reach the program
// byte for byte when the script runs under a real /bin/sh.
func TestEnvWrapScript_ValuesRoundTripThroughShell(t *testing.T) {
	if _, err := exec.LookPath("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
	values := []string{"it's \"quoted\"", "two  spaces", "line1\nline2\n", "$(echo no); `echo no` *"}
	env := make([]string, len(values))
	for i, v := range values {
		env[i] = "V" + string(rune('A'+i)) + "=" + v
	}
	script, err := envWrapScript(env, []string{"/bin/sh", "-c", `printf '%s\0' "$VA" "$VB" "$VC" "$VD"`})
	if err != nil {
		t.Fatalf("envWrapScript: %v", err)
	}
	out, err := exec.Command("/bin/sh", "-c", script).Output()
	if err != nil {
		t.Fatalf("run script: %v", err)
	}
	if got := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"); strings.Join(got, "|") != strings.Join(values, "|") {
		t.Errorf("values = %q, want %q", got, values)
	}
}

// ExecStream refuses an invalid env name before any executor is built.
func TestExecStream_RefusesInvalidEnvNameBeforeExecutor(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	ref := createAgentPodFixture(t, cs, uuid.New(), "wardyn/conformance-agent:local", nil)
	called := false
	d.execFactory = func(string, string, []string, bool, bool) (remotecommand.Executor, error) {
		called = true
		return newFakeExecutor(), nil
	}
	_, err := d.ExecStream(context.Background(), ref, runner.ExecSpec{Argv: []string{"true"}, Env: []string{"A;id=s3cr3t"}})
	if err == nil || !strings.Contains(err.Error(), `"A;id" is not a shell identifier`) || strings.Contains(err.Error(), "s3cr3t") {
		t.Errorf("ExecStream err = %v, want a refusal naming the invalid name and not its value", err)
	}
	if called {
		t.Error("an executor was built for an exec with an invalid env name")
	}
}

// TestTermSizeQueue_ConcurrentPushStop is M5's race test: concurrent
// pushers racing a stop must never panic — push must stay panic-safe even
// after (or during) a concurrent Close, which is exactly why stop signals
// via a separate done channel instead of closing the data channel outright.
// Run under -race.
func TestTermSizeQueue_ConcurrentPushStop(t *testing.T) {
	q := newTermSizeQueue()
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := uint16(1); i < 100; i++ {
			q.push(i, i)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			q.Next()
		}
	}()
	go func() {
		defer wg.Done()
		q.stop()
	}()
	wg.Wait()

	// A push (and a redundant stop) after the race above settled must still
	// never panic.
	q.push(1, 1)
	q.stop()
}

// TestTermSizeQueue_NextNilAfterStop is the deterministic (non-concurrent)
// half of the stop contract: with nothing racing it, Next() reliably
// observes "stopped" and returns nil — the TerminalSizeQueue contract for
// "monitoring has stopped".
func TestTermSizeQueue_NextNilAfterStop(t *testing.T) {
	q := newTermSizeQueue()
	q.stop()
	if got := q.Next(); got != nil {
		t.Errorf("Next() after stop with nothing pending = %v, want nil", got)
	}
}
