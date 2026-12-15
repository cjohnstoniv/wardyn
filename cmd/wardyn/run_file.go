// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// run_file.go — `wardyn run --file <doc>`: launch a kind: Run document. The
// document carries the whole run, so no per-field flag stands beside it; a run
// is named with --title and --description, as it is everywhere else.

// runFileFlags are the flags that may stand beside --file: the run's name, when
// it starts, and what to do with the run once it exists.
var runFileFlags = map[string]bool{"file": true, "title": true, "description": true, "wall-preset": true, "wait": true, "timeout": true, "max-wait": true, "json": true, "dry-run": true,
	"start-at": true, "time-zone": true, "machine-kind": true, "macos-base": true, "correlation-id": true, "client": true, "environment": true, "idempotency-key": true}

// runFileRequest reads the document, has the server's door check it, and maps it
// to the create request: every intent field is the request field of the same
// name, except inline_policy, which must go as policy_overlay so it lays onto
// the caller's own default policy and never replaces it. A document that names
// an experience is a 0.9 request, as with --experience.
func runFileRequest(cmd *cobra.Command, c *sdk.Client, file, title, description string) (sdk.CreateRunRequest, error) {
	var req sdk.CreateRunRequest
	var clash []string
	cmd.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) {
		if f.Changed && !runFileFlags[f.Name] {
			clash = append(clash, "--"+f.Name)
		}
	})
	if len(clash) > 0 {
		return req, fmt.Errorf("--file carries the whole run: remove %s (only --title, --description, --wall-preset, --wait, --timeout, --max-wait, --start-at, --time-zone, --machine-kind, --macos-base, --correlation-id, --client, --environment, --idempotency-key, --json and --dry-run go with it)", strings.Join(clash, ", "))
	}
	format := ""
	if file == "-" {
		format = string(sdk.TemplateFormatYAML) // YAML reads JSON too
	}
	raw, f, err := readTemplateInput(cmd, file, format)
	if err != nil {
		return req, err
	}
	res, err := c.ImportTemplate(cmd.Context(), sdk.TemplateImportRequest{Format: f, Source: string(raw), Kind: sdk.RunDocumentKind})
	if err != nil {
		return req, err
	}
	if res.Document == nil || len(res.Diagnostics) > 0 {
		return req, printTemplateImport(cmd.ErrOrStderr(), res)
	}
	if req, err = sdk.RunDocumentRequest(res.Document.Intent); err != nil {
		return req, err
	}
	req.Title, req.Description = title, description
	return req, nil
}

// errAdoptedIdempotencyKey refuses --idempotency-key on a document whose workload is adopted, before anything is sent.
var errAdoptedIdempotencyKey = errors.New("--idempotency-key cannot be used with an adopted workload: its answer carries a one-time ticket the server keeps for no replay, so the run is created once, without a key. Remove --idempotency-key")

// adoptedRun reports whether req creates an adopted run, whose create takes no Idempotency-Key and whose answer
// alone carries its ticket.
func adoptedRun(req sdk.CreateRunRequest) bool {
	return req.Workload != nil && req.Workload.Kind == sdk.WorkloadAdopted
}

// createRun creates the run, refusing --idempotency-key for an adopted workload before the create is sent.
func createRun(ctx context.Context, c *sdk.Client, body sdk.CreateRunRequest, key string) (sdk.CreateRunResult, error) {
	if key != "" && adoptedRun(body) {
		return sdk.CreateRunResult{}, errAdoptedIdempotencyKey
	}
	return c.CreateRunWith(ctx, body, sdk.CreateRunOptions{IdempotencyKey: key})
}

// createdJSON is what --json prints for a created run: the run, or for an adopted run the whole answer, which also
// carries adoption_ticket and adoption. This answer is the only one with its ticket.
func createdJSON(body sdk.CreateRunRequest, run sdk.CreateRunResult) any {
	if adoptedRun(body) {
		return run
	}
	return run.AgentRun
}

// printAdoption prints an adopted run's one-time ticket and its adoption view. The ticket is in the create's answer
// only and cannot be read again, so this is the one place it is shown.
func printAdoption(w io.Writer, run sdk.CreateRunResult) {
	if run.AdoptionTicket != "" {
		fmt.Fprintf(w, "  adoption ticket (shown once; it cannot be read again): %s\n", run.AdoptionTicket)
	}
	a := run.Adoption
	if a == nil {
		return
	}
	fmt.Fprintf(w, "  adoption: namespace %s, state %s\n", a.Namespace, a.State)
	if p := a.PodRequirements; p != nil {
		labels := make([]string, 0, len(p.Labels))
		for _, k := range slices.Sorted(maps.Keys(p.Labels)) {
			labels = append(labels, k+"="+p.Labels[k])
		}
		fmt.Fprintf(w, "  the pod must carry: scheduling gate %s, the ticket in annotation %s, labels %s, config maps %s and %s",
			p.SchedulingGate, p.TicketAnnotation, strings.Join(labels, ","), p.EnvConfigMap, p.CAConfigMap)
		if p.RuntimeClassName != "" {
			fmt.Fprintf(w, ", runtime class %s", p.RuntimeClassName)
		}
		fmt.Fprintln(w)
	}
}
