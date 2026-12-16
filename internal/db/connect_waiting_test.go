// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package db

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const testDSN = "postgres://wardyn:pw@postgres:5432/wardyn?sslmode=disable"

// connectErr wraps err the way a failed connect reports it: the cause stays reachable through the chain.
func connectErr(err error) error {
	return fmt.Errorf("db: ping: failed to connect: %w", err)
}

func TestRetryableConnectErr(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"connection refused":    {connectErr(&net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}), true},
		"dns failure":           {connectErr(&net.DNSError{Err: "no such host", Name: "postgres", IsNotFound: true}), true},
		"attempt deadline":      {fmt.Errorf("db: ping: %w", context.DeadlineExceeded), true},
		"connection dropped":    {connectErr(io.ErrUnexpectedEOF), true},
		"database starting up":  {connectErr(&pgconn.PgError{Severity: "FATAL", Code: "57P03"}), true},
		"password refused":      {connectErr(&pgconn.PgError{Severity: "FATAL", Code: "28P01"}), false},
		"unknown database":      {connectErr(&pgconn.PgError{Severity: "FATAL", Code: "3D000"}), false},
		"error it cannot place": {errors.New("db: something else"), false},
		"pool open failed":      {fmt.Errorf("db: open pool: %w", errors.New("bad config")), false},
	} {
		if got := retryableConnectErr(tc.err); got != tc.want {
			t.Errorf("%s: retryableConnectErr = %v, want %v", name, got, tc.want)
		}
	}
}

// dialSeq returns a dial that answers with errs in turn, then succeeds, and counts its calls.
func dialSeq(calls *int, errs ...error) func(context.Context, string, ...ConnectOption) (*pgxpool.Pool, error) {
	return func(context.Context, string, ...ConnectOption) (*pgxpool.Pool, error) {
		*calls++
		if *calls <= len(errs) {
			return nil, errs[*calls-1]
		}
		return nil, nil
	}
}

func TestConnectWaitingRetriesUntilTheDatabaseAnswers(t *testing.T) {
	var calls int
	refused := connectErr(&net.OpError{Op: "dial", Err: syscall.ECONNREFUSED})
	starting := connectErr(&pgconn.PgError{Severity: "FATAL", Code: "57P03"})
	if _, err := connectWaiting(context.Background(), testDSN, time.Second, time.Millisecond, dialSeq(&calls, refused, starting)); err != nil {
		t.Fatalf("connectWaiting: %v", err)
	}
	if calls != 3 {
		t.Errorf("dial calls = %d, want 3", calls)
	}
}

func TestConnectWaitingStopsAtOnceOnAnAnswerARetryCannotChange(t *testing.T) {
	for name, code := range map[string]string{"password refused": "28P01", "unknown database": "3D000"} {
		var calls int
		_, err := connectWaiting(context.Background(), testDSN, time.Second, time.Millisecond,
			dialSeq(&calls, connectErr(&pgconn.PgError{Severity: "FATAL", Code: code})))
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != code {
			t.Errorf("%s: err = %v, want the %s answer", name, err, code)
		}
		if calls != 1 {
			t.Errorf("%s: dial calls = %d, want 1", name, calls)
		}
	}
}

func TestConnectWaitingStopsAtOnceOnADSNThatDoesNotParse(t *testing.T) {
	var calls int
	if _, err := connectWaiting(context.Background(), "postgres://wardyn@postgres:notaport/wardyn", time.Second, time.Millisecond, dialSeq(&calls)); err == nil {
		t.Fatal("connectWaiting accepted a DSN that does not parse")
	}
	if calls != 0 {
		t.Errorf("dial calls = %d, want 0", calls)
	}
}

// Each attempt carries its own deadline; when ctx ends during an attempt, ConnectWaiting stops without a
// further attempt and returns that attempt's error.
func TestConnectWaitingBoundsEachAttemptAndReturnsTheLastErrorWhenCtxEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls int
	dial := func(c context.Context, _ string, _ ...ConnectOption) (*pgxpool.Pool, error) {
		calls++
		if _, ok := c.Deadline(); !ok {
			return nil, errors.New("attempt has no deadline of its own")
		}
		if calls == 3 {
			cancel()
		}
		return nil, fmt.Errorf("db: ping: %w", context.DeadlineExceeded)
	}
	_, err := connectWaiting(ctx, testDSN, time.Minute, time.Millisecond, dial)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want one wrapping the last attempt's deadline error", err)
	}
	if calls != 3 {
		t.Errorf("dial calls = %d, want 3", calls)
	}
}
