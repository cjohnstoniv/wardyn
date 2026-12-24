// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/cjohnstoniv/wardyn/internal/atomicfile"
)

// runRecordingCmd downloads a run's terminal recording. It lives under the
// `run` noun, NOT under `wardyn record` — that noun is Recording MODE (learning
// a least-privilege policy from a run's activity), an unrelated concept the
// name would fuse with this one.
func runRecordingCmd(client clientFn) *cobra.Command {
	var outPath, session string
	var timeout time.Duration
	rec := &cobra.Command{
		Use:   "recording <run-id>",
		Short: "Download a run's terminal recording as an asciicast (stdout unless -o)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseID("run", args[0])
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if timeout > 0 {
				// GetRecording's stream is deliberately NOT bounded by
				// Client.Timeout (pkg/client/stream_timeout_test.go pins that —
				// http.Client.Timeout is a whole-request deadline that would cut
				// off a legitimately large, slow .cast). A peer that sends
				// headers and then never finishes the body isn't caught by that
				// either, and TCP keepalive only bounds a dead one after
				// minutes — --timeout bounds THIS call's ctx instead, so the SDK
				// itself stays untouched.
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, timeout)
				defer cancel()
			}
			// Defaults to the run's own (bare-id) cast when --session is
			// unset — an interactive run's OTHER recordings (one per attach
			// session, keyed "<run-id>~<session>") are otherwise unreachable from
			// the CLI/SDK even though the server has always served them.
			rc, err := client().GetRecording(ctx, id, session)
			if err != nil {
				return err
			}
			defer rc.Close()
			if outPath == "" {
				_, err = io.Copy(cmd.OutOrStdout(), rc)
				return err
			}
			// Downloaded to a .part and renamed on success: a transfer that
			// dies partway (a dropped link, a killed server) otherwise left a
			// truncated cast at exactly the path a player — or the next step of
			// a CI job — then opens, and the only symptom was a parse error
			// much later somewhere else. finalizePartFile makes the rename
			// atomic on the same directory, so outPath either does not exist or
			// is the whole file.
			// A private, unique sibling cannot overwrite a pre-existing .part
			// or share its inode with another concurrent download.
			f, err := os.CreateTemp(filepath.Dir(outPath), ".wardyn-recording-*.part")
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(f, rc)
			// Close is checked (not deferred-and-ignored): a swallowed flush
			// error writes a truncated cast that only fails much later, in a
			// player. The copy error wins if both fired — it is the earlier,
			// more specific cause.
			if closeErr := f.Close(); copyErr == nil {
				copyErr = closeErr
			}
			if err := finalizePartFile(f.Name(), outPath, copyErr); err != nil {
				return fmt.Errorf("recording download for run %s did not complete: %w", id, err)
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "wrote %s\n", outPath)
			return nil
		},
	}
	rec.Flags().StringVarP(&outPath, "output", "o", "", "write the .cast here instead of stdout")
	rec.Flags().StringVar(&session, "session", "", "attach-session id, for an interactive run's OTHER recordings (default: the run's own recording)")
	rec.Flags().DurationVar(&timeout, "timeout", 0, "abort the download after this long, e.g. 30s (0 = no deadline)")
	return rec
}

// finalizePartFile finishes a temporary sibling file that already exists on
// disk (its writer/encoder is already fully closed by the caller): if err is
// non-nil, partPath is removed and err is returned unchanged; otherwise
// partPath is synced and renamed to path (atomic on the same directory), and a
// failure also removes partPath. Every caller ends up with a WHOLE file at
// path or none at all — never a truncated one a downstream reader (a cast
// player, a support ticket) can't tell from a complete one. Shared by `run
// recording` (a streamed copy) and support-bundle (a tar.gz writer).
func finalizePartFile(partPath, path string, err error) error {
	if err != nil {
		os.Remove(partPath)
		return err
	}
	f, err := os.OpenFile(partPath, os.O_RDWR, 0)
	if err == nil {
		err = atomicfile.Commit(f, func() error { return os.Rename(partPath, path) })
	}
	if err != nil {
		os.Remove(partPath)
	}
	return err
}
