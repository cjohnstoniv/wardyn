// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

const maxInputFlags = 4

// inputUploadTimeout bounds one --input upload. It is over the server's own 572 s limit for the largest file, so
// a slow connection gets the server's answer and not the 30 s limit of an ordinary call.
const inputUploadTimeout = 10 * time.Minute

// addInputFlag registers --input on cmd; applyInputs reads it back.
func addInputFlag(cmd *cobra.Command) {
	cmd.Flags().StringArray("input", nil, "upload a file and give it to the run's task at $WARDYN_INPUTS_DIR/<id>; inputs.tsv there maps ids to names "+
		"(<path>[=<name>], repeatable, at most 4; default name: the file's base name; needs features.run_inputs; not with --idempotency-key)")
}

// applyInputs uploads the --input files and names them on body. A dry run launches nothing for an input to belong
// to, so it refuses them instead of uploading; so does an idempotency key, which every upload's fresh id would
// make a different request on the re-run it is for.
func applyInputs(cmd *cobra.Command, client clientFn, body *sdk.CreateRunRequest, dryRun bool) error {
	specs, _ := cmd.Flags().GetStringArray("input")
	if len(specs) == 0 {
		return nil
	}
	if dryRun {
		return fmt.Errorf("--input is not sent with --dry-run")
	}
	if key, _ := cmd.Flags().GetString("idempotency-key"); key != "" {
		return fmt.Errorf("--input and --idempotency-key are mutually exclusive: each launch uploads its files anew, so a re-run with the same key would be refused instead of getting the first run back")
	}
	c := client()
	if c.HTTPClient != nil {
		hc := *c.HTTPClient
		hc.Timeout = inputUploadTimeout
		c.HTTPClient = &hc
	}
	ids, err := uploadInputs(cmd.Context(), c, specs, cmd.ErrOrStderr())
	body.Inputs = ids
	return err
}

// uploadInputs uploads each <path>[=<name>] and returns the ids in order, printing each "<id>\t<name>" to errw.
func uploadInputs(ctx context.Context, c *sdk.Client, specs []string, errw io.Writer) ([]uuid.UUID, error) {
	if len(specs) > maxInputFlags {
		return nil, fmt.Errorf("--input takes at most %d files", maxInputFlags)
	}
	ids := make([]uuid.UUID, 0, len(specs))
	for _, spec := range specs {
		path, name := spec, ""
		if _, err := os.Stat(spec); err != nil {
			if i := strings.LastIndex(spec, "="); i > 0 {
				path, name = spec[:i], spec[i+1:]
			}
		}
		in, err := uploadInputFile(ctx, c, path, name)
		if err != nil {
			return nil, fmt.Errorf("--input %s: %w", path, err)
		}
		fmt.Fprintf(errw, "%s\t%s\n", in.ID, in.Name)
		ids = append(ids, in.ID)
	}
	return ids, nil
}

func uploadInputFile(ctx context.Context, c *sdk.Client, path, name string) (sdk.RunInput, error) {
	f, err := os.Open(path)
	if err != nil {
		return sdk.RunInput{}, err
	}
	defer f.Close()
	if name == "" {
		name = baseName(path)
	}
	return c.UploadRunInput(ctx, name, f)
}

func baseName(path string) string {
	if i := strings.LastIndexAny(path, `/\`); i >= 0 {
		path = path[i+1:]
	}
	return path
}
