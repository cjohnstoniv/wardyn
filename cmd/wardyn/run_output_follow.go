// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// addFollowFlag adds `wardyn run output --follow`.
func addFollowFlag(cmd *cobra.Command, follow *bool) {
	cmd.Flags().BoolVarP(follow, "follow", "f", false, "stream the run's output as it is written, until the run ends")
}

// followRunOutput streams a run's stdout to out, a line at a time, until the run's capture is final. Notes go to
// errW. On a terminal the lines are escaped unless raw; piped, the bytes pass as they are.
func followRunOutput(ctx context.Context, out, errW io.Writer, c *sdk.Client, id uuid.UUID, raw bool) error {
	escape := !raw && writerIsTerminal(out)
	end, err := c.RunOutputStream(ctx, id, "", func(ev sdk.RunOutputEvent) error {
		if ev.Type == sdk.RunOutputGap {
			fmt.Fprintln(errW, runOutputGapNote(ev))
			return nil
		}
		text := ev.Text
		if escape {
			text = escapeControls(text)
		}
		_, err := io.WriteString(out, text)
		return err
	})
	if err != nil {
		var apiErr *sdk.APIError
		if errors.As(err, &apiErr) && apiErr.Reason != "" {
			return fmt.Errorf("%s: %w", apiErr.Reason, err)
		}
		return err
	}
	if !end.Complete {
		fmt.Fprintf(errW, "the stream did not hold the run's whole final output; read it with: wardyn run output %s\n", id)
	}
	return nil
}

// runOutputGapNote is the stderr note for a gap in the stream.
func runOutputGapNote(ev sdk.RunOutputEvent) string {
	switch ev.Reason {
	case sdk.RunOutputGapTrimmed:
		return fmt.Sprintf("output skipped: bytes %d-%d are no longer kept", ev.From, ev.To)
	case sdk.RunOutputGapDropped:
		return fmt.Sprintf("output lost: bytes %d-%d were not kept", ev.From, ev.To)
	case sdk.RunOutputGapRestarted:
		return "output restarted: the run's output was captured again (another server took it over, or it was revived)"
	}
	return fmt.Sprintf("output gap: bytes %d-%d", ev.From, ev.To)
}
