// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const servicePrewrappedTestDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// TestServicePrewrappedPrefix pins which values the security tier may write as a service identity's prewrapped_prefix:
// the image prefix grant form, naming a repository namespace and never a whole registry.
func TestServicePrewrappedPrefix(t *testing.T) {
	long := func(total int) string {
		const head, tail = "registry.example.com/", "/*"
		return head + strings.Repeat("a", total-len(head)-len(tail)) + tail
	}
	for _, tc := range []struct {
		grant string
		want  bool
	}{
		{"registry.example.com/team/*", true},
		{"registry.example.com:5000/team/*", true},
		{"docker.io/acme/*", true},
		{"localhost/x/*", true},
		{"registry.example.com/team/sub/*", true},
		{long(255), true},
		{"registry.example.com/*", false},
		{"REGISTRY.example.com/team/*", false},
		{"team/*", false},
		{"registry.example.com/team", false},
		{"registry.example.com/team:1/*", false},
		{"registry.example.com/team@sha256:../*", false},
		{"registry.example.com/../x/*", false},
		{"registry.example.com/./x/*", false},
		{"registry.example.com//x/*", false},
		{"*", false},
		{"", false},
		{" registry.example.com/team/*", false},
		{"registry.example.com/team/* ", false},
		{"registry.example.com/team/*\n", false},
		{long(256), false},
	} {
		if got := servicePrewrappedPrefixOK(tc.grant); got != tc.want {
			t.Errorf("servicePrewrappedPrefixOK(%q) = %v, want %v", tc.grant, got, tc.want)
		}
	}
	if prefix, ok := servicePrewrappedPrefix("registry.example.com/team/*"); !ok || prefix != "registry.example.com/team" {
		t.Errorf("servicePrewrappedPrefix = %q, %v, want the part before /*", prefix, ok)
	}
}

// TestServicePrewrappedCovers pins which references a prefix covers: canonical, under the prefix on a segment
// boundary, compared as typed. Spellings only the canonical round trip refuses (a percent-escape, an upper-case path,
// a second ":") must be false even where imagePrefixCovers alone answers true.
func TestServicePrewrappedCovers(t *testing.T) {
	d := "@" + servicePrewrappedTestDigest
	const team = "registry.example.com/team"
	for _, tc := range []struct {
		prefix, image string
		want          bool
	}{
		{team, "registry.example.com/team/x" + d, true},
		{team, "registry.example.com/team/x:1" + d, true},
		{team, "registry.example.com/team/a/b/c" + d, true},
		{team, "registry.example.com/team" + d, false},
		{team, "registry.example.com/team-evil/x" + d, false},
		{team, "registry.example.com/teamx/y" + d, false},
		{team, "REGISTRY.example.com/team/x" + d, false},
		{team, "registry.example.com:443/team/x" + d, false},
		{team, "registry.example.com/team/../other/x" + d, false},
		{team, "registry.example.com/team/./x" + d, false},
		{team, "registry.example.com/team//x" + d, false},
		{team, "registry.example.com/team/%2e%2e/x" + d, false},
		{team, "registry.example.com/team/X" + d, false},
		{team, "registry.example.com/team/x:a:b" + d, false},
		{team, "team/x" + d, false},
		{"docker.io/acme", "index.docker.io/acme/x" + d, false},
		{"docker.io/acme", "docker.io/acme/x" + d, true},
		{team, "registry.example.com/team/x*" + d, false},
		{team, `registry.example.com/team/x\y` + d, false},
		{team, "registry.example.com/team/x:" + strings.Repeat("a", 129) + d, false},
		{team, "registry.example.com/team/x@sha256:" + strings.ToUpper(strings.TrimPrefix(servicePrewrappedTestDigest, "sha256:")), false},
		// Under the prefix and canonical: the digest requirement is the door's own 400 (prewrappedPinned), not a prefix rule.
		{team, "registry.example.com/team/x:1", true},
		{"registry.example.com:5000/team", "registry.example.com:50000/team/x" + d, false},
		{"registry.example.com:5000/team", "registry.example.com/team/x" + d, false},
		{"registry.example.com:5000/team", "registry.example.com:5000/team/x" + d, true},
	} {
		if got := servicePrewrappedCovers(tc.prefix, tc.image); got != tc.want {
			t.Errorf("servicePrewrappedCovers(%q, %q) = %v, want %v", tc.prefix, tc.image, got, tc.want)
		}
	}
}

// TestServicePrewrappedDoor_SendsOnlyServices: a request made by a service identity reaches the service handler and
// never next; a person's and a delegated one reach next and never the service handler. The server has no store, so the
// service handler's fail-closed answer (403 service_scope) is how its being reached shows.
func TestServicePrewrappedDoor_SendsOnlyServices(t *testing.T) {
	srv := New(baseTestConfig(newHarness(t), nil))
	reached := func(ctx context.Context) (next bool, w *httptest.ResponseRecorder) {
		h := srv.servicePrewrappedDoor(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
			next = true
			rw.WriteHeader(http.StatusNoContent)
		}))
		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/base-images", strings.NewReader(`{}`)).WithContext(ctx))
		return next, w
	}
	if next, w := reached(withServiceIdentity(context.Background(), svcName, svcSponsor)); next || w.Code != http.StatusForbidden || respReason(w) != "service_scope" {
		t.Errorf("a service request: next=%v %d %s, want the service handler's fail-closed 403 service_scope and no next", next, w.Code, w.Body.String())
	}
	if next, w := reached(context.Background()); !next || w.Code != http.StatusNoContent {
		t.Errorf("a person's request: next=%v %d, want next", next, w.Code)
	}
	delegated := audit.WithDelegation(context.Background(), types.DelegationVia{Delegate: uuid.New(), Grant: uuid.New()})
	if next, w := reached(delegated); !next || w.Code != http.StatusNoContent {
		t.Errorf("a delegated request: next=%v %d, want next", next, w.Code)
	}
}

// TestServicePrewrappedReceipt_Fields: the receipt marshals to exactly id, image, created and status.
func TestServicePrewrappedReceipt_Fields(t *testing.T) {
	b, err := json.Marshal(servicePrewrappedReceipt{ID: uuid.New(), Image: "registry.example.com/team/x@" + servicePrewrappedTestDigest, Created: true, Status: "checking"})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(m))
	for k := range m {
		got = append(got, k)
	}
	slices.Sort(got)
	if want := []string{"created", "id", "image", "status"}; !slices.Equal(got, want) {
		t.Errorf("receipt keys = %v, want %v", got, want)
	}
}

// TestServicePrewrappedBeforeDeadline: with no error, an instant before the deadline is true, one equal to it or after
// it is false (the case where the timer callback has not set Err yet), and with an error an instant before is false.
// The deadline comes from a real WithTimeout, compared with time.Now() readings, so the monotonic clock is exercised.
func TestServicePrewrappedBeforeDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if !servicePrewrappedBeforeDeadline(time.Now(), deadline, nil) {
		t.Error("an instant before the deadline with no error is false, want true")
	}
	if servicePrewrappedBeforeDeadline(deadline, deadline, nil) {
		t.Error("an instant equal to the deadline is true, want false")
	}
	if servicePrewrappedBeforeDeadline(deadline.Add(time.Nanosecond), deadline, nil) || servicePrewrappedBeforeDeadline(deadline.Add(time.Hour), deadline, nil) {
		t.Error("an instant after the deadline with Err still nil is true, want false")
	}
	if servicePrewrappedBeforeDeadline(time.Now(), deadline, context.Canceled) {
		t.Error("an instant before the deadline with an error is true, want false")
	}
}

// lateLiveStore answers the work row's liveness test true, but only after sleeping past delay and ignoring its context,
// as a client that does not honour cancellation would.
type lateLiveStore struct {
	unsupportedRunStore
	store.ServicePrewrappedStore
	delay time.Duration
}

func (l lateLiveStore) ServiceImageCheckLive(context.Context, store.ServiceImageCheck, time.Duration) (bool, error) {
	time.Sleep(l.delay)
	return true, nil
}

// lateLiveRevocations reports the session unrevoked after sleeping past delay, ignoring its context.
type lateLiveRevocations struct {
	oidc.SessionRevocations
	delay time.Duration
}

func (l lateLiveRevocations) IsSessionRevoked(context.Context, string, string, time.Time) (bool, error) {
	time.Sleep(l.delay)
	return false, nil
}

// TestServicePrewrappedStopCause_LateLiveAnswerStops: a store read or a session read that answers live after the read
// bound is a timeout, not a live check; the same reads inside the bound are live.
func TestServicePrewrappedStopCause_LateLiveAnswerStops(t *testing.T) {
	old := servicePrewrappedLiveRead
	servicePrewrappedLiveRead = 150 * time.Millisecond
	t.Cleanup(func() { servicePrewrappedLiveRead = old })
	for _, tc := range []struct {
		name            string
		storeDelay, rev time.Duration
		want            string
	}{
		{"both inside the bound", 0, 0, ""},
		{"the store answers live after the bound", 400 * time.Millisecond, 0, "timeout"},
		{"the session read answers live after the bound", 0, 400 * time.Millisecond, "timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{cfg: Config{
				Store:              lateLiveStore{delay: tc.storeDelay},
				SessionRevocations: lateLiveRevocations{delay: tc.rev},
			}}
			got := s.servicePrewrappedStopCause(context.Background(), servicePrewrappedWork{sponsor: "sponsor"}, 0)
			if got != tc.want {
				t.Fatalf("stop cause = %q, want %q", got, tc.want)
			}
		})
	}
	t.Run("the context ended before the answer", func(t *testing.T) {
		s := &Server{cfg: Config{Store: lateLiveStore{}, SessionRevocations: lateLiveRevocations{}}}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if got := s.servicePrewrappedStopCause(ctx, servicePrewrappedWork{sponsor: "sponsor"}, 0); got != "timeout" {
			t.Fatalf("stop cause = %q, want timeout", got)
		}
	})
}
