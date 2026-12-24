// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import "context"

type callIDKey struct{}

// WithCallID marks ctx as one state-changing call on a sandbox, unlike every other call, so a record of the calls in
// flight tells apart two with the same method and ref.
func WithCallID(ctx context.Context) context.Context {
	return context.WithValue(ctx, callIDKey{}, new(byte))
}

// CallID is the identity WithCallID gave ctx, comparable with ==, nil without one.
func CallID(ctx context.Context) *byte {
	id, _ := ctx.Value(callIDKey{}).(*byte)
	return id
}
