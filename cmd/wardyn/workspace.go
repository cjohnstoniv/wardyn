// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//lint:file-ignore SA1019 The CLI still accepts --kind/--source/--writable and
// sends them as the deprecated scalars; the server folds them into one source.
// Reading them here is the compatibility path, not an oversight.

package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// parseWorkspaceSourceArg parses one --add TYPE:VALUE[@TARGET] argument into a
// WorkspaceSource. TYPE is "dir" (local_dir), "repo", or "ephemeral"; VALUE is
// the host path / repo slug (empty for ephemeral); an optional "@TARGET"
// suffix sets the in-container mount/clone/scratch path. TARGET follows the LAST "@" and, like every
// target, starts with "/", so an "@" inside VALUE (ssh://git@host/org/repo) stays part of it. There is no
// per-source --ref/--writable in this grammar — onboard a single source
// needing those with --kind/--source/--ref/--writable instead.
func parseWorkspaceSourceArg(s string) (sdk.WorkspaceSource, error) {
	typ, rest, ok := strings.Cut(s, ":")
	if !ok {
		return sdk.WorkspaceSource{}, fmt.Errorf("invalid --add %q: want TYPE:VALUE[@TARGET]", s)
	}
	value, target := rest, ""
	if i := strings.LastIndex(rest, "@"); i >= 0 && (i == len(rest)-1 || rest[i+1] == '/') {
		value, target = rest[:i], rest[i+1:]
	}
	switch typ {
	case "dir", "local_dir":
		if value == "" {
			return sdk.WorkspaceSource{}, fmt.Errorf("invalid --add %q: dir needs a host path", s)
		}
		return sdk.WorkspaceSource{Type: sdk.WorkspaceSourceTypeLocalDir, Path: value, Target: target}, nil
	case "repo":
		if value == "" {
			return sdk.WorkspaceSource{}, fmt.Errorf("invalid --add %q: repo needs a slug/URL", s)
		}
		return sdk.WorkspaceSource{Type: sdk.WorkspaceSourceTypeRepo, Source: value, Target: target}, nil
	case "ephemeral":
		return sdk.WorkspaceSource{Type: sdk.WorkspaceSourceTypeEphemeral, Target: target}, nil
	default:
		return sdk.WorkspaceSource{}, fmt.Errorf("invalid --add %q: type must be dir, repo, or ephemeral", s)
	}
}

// bindDirSources binds every dir folder of req to runner (--runner, none when empty): each one is on that
// runner, which checks it when a run starts. A legacy --kind local_dir source becomes the one composition source, as
// the server would fold it, so it can carry the binding. A folder already bound to another runner (an attached
// library folder) is refused, not moved. The server answers whether the runner is the caller's own.
func bindDirSources(req *sdk.WorkspaceRequest, runner string) error {
	if runner == "" {
		return nil
	}
	id, err := uuid.Parse(runner)
	if err != nil {
		return fmt.Errorf("invalid --runner %q: want a runner id", runner)
	}
	if req.Kind == sdk.WorkspaceKindLocalDir && len(req.Sources) == 0 {
		req.Sources = []sdk.WorkspaceSource{{Type: sdk.WorkspaceSourceTypeLocalDir, Path: strings.TrimSpace(req.Source), Target: req.DefaultTarget, Writable: req.Writable}}
		req.Kind, req.Source, req.DefaultTarget, req.Writable = "", "", "", false
	}
	bound := false
	for i := range req.Sources {
		if req.Sources[i].Type == sdk.WorkspaceSourceTypeLocalDir {
			if have := req.Sources[i].RunnerID; have != nil && *have != id {
				return fmt.Errorf("--runner %s differs from the runner %s that folder %s is already bound to; drop --runner, or attach a folder on %s", id, *have, req.Sources[i].Path, id)
			}
			req.Sources[i].RunnerID, bound = &id, true
		}
	}
	if !bound {
		return fmt.Errorf("--runner names the runner that holds this command's dir folders, and it adds none")
	}
	return nil
}

// firstWorkspaceSourceLabel is the human-meaningful value of one source: the
// host path (local_dir), the repo slug/URL (repo), or its target (ephemeral,
// which has neither).
func firstWorkspaceSourceLabel(src sdk.WorkspaceSource) string {
	switch src.Type {
	case sdk.WorkspaceSourceTypeLocalDir:
		return src.Path
	case sdk.WorkspaceSourceTypeRepo:
		return src.Source
	default:
		return src.Target
	}
}

// workspaceComposition renders a workspace's composition for CLI display: the
// single source's type+value when there's exactly one (matching how a
// single-source row always rendered), or a "N dirs · N repos · N ephemeral"
// summary for a multi-source row — never an empty Kind, which a multi-source
// workspace's derived mirror always leaves blank.
func workspaceComposition(ws sdk.Workspace) string {
	if len(ws.Sources) == 1 {
		return string(ws.Sources[0].Type) + " " + firstWorkspaceSourceLabel(ws.Sources[0])
	}
	var dirs, repos, ephemeral int
	for _, src := range ws.Sources {
		switch src.Type {
		case sdk.WorkspaceSourceTypeLocalDir:
			dirs++
		case sdk.WorkspaceSourceTypeRepo:
			repos++
		case sdk.WorkspaceSourceTypeEphemeral:
			ephemeral++
		}
	}
	var parts []string
	if dirs > 0 {
		parts = append(parts, pluralCount(dirs, "dir"))
	}
	if repos > 0 {
		parts = append(parts, pluralCount(repos, "repo"))
	}
	if ephemeral > 0 {
		parts = append(parts, pluralCount(ephemeral, "ephemeral"))
	}
	if len(parts) == 0 {
		return "no sources"
	}
	return strings.Join(parts, " · ")
}

func pluralCount(n int, noun string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, noun)
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// resolveAttachSources turns --attach SOURCE-ID[@TARGET][:ro|:rw] arguments
// into composition entries by resolving each LIBRARY source — the server's
// upsert dedupes on canonical identity, so the attachment lands on the SAME
// library row (contract and all), never a duplicate.
func resolveAttachSources(cmd *cobra.Command, client clientFn, args []string) ([]sdk.WorkspaceSource, error) {
	var out []sdk.WorkspaceSource
	for _, a := range args {
		id, target, writable, err := parseAttachArg(a)
		if err != nil {
			return nil, err
		}
		src, err := client().GetSource(cmd.Context(), id)
		if err != nil {
			return nil, fmt.Errorf("resolve --attach %s: %w", id, err)
		}
		entry := sdk.WorkspaceSource{Type: sdk.WorkspaceSourceType(src.Kind), Ref: src.Ref, Target: target}
		switch src.Kind {
		case sdk.SourceLocalDir:
			// The runner is part of the source's identity: without it the same path names a folder on the server.
			entry.Path, entry.Writable, entry.RunnerID = src.Locator, writable, src.RunnerID
		case sdk.SourceRepo:
			entry.Source = src.Locator
		}
		out = append(out, entry)
	}
	return out, nil
}

// workspaceSourceArg is one --add or --attach value.
type workspaceSourceArg struct {
	value  string
	attach bool
}

// sourceFlag collects --add and --attach into one list, so the order across both flags is kept: the first source is
// the primary one.
type sourceFlag struct {
	list   *[]workspaceSourceArg
	attach bool
}

func (f sourceFlag) Set(v string) error {
	*f.list = append(*f.list, workspaceSourceArg{v, f.attach})
	return nil
}
func (sourceFlag) String() string { return "" }
func (sourceFlag) Type() string   { return "stringArray" }

// resolveSourceArgs turns the --add and --attach values into sources, in the order given.
func resolveSourceArgs(cmd *cobra.Command, client clientFn, args []workspaceSourceArg) ([]sdk.WorkspaceSource, error) {
	var out []sdk.WorkspaceSource
	for _, a := range args {
		if a.attach {
			attached, err := resolveAttachSources(cmd, client, []string{a.value})
			if err != nil {
				return nil, err
			}
			out = append(out, attached...)
			continue
		}
		src, err := parseWorkspaceSourceArg(a.value)
		if err != nil {
			return nil, err
		}
		out = append(out, src)
	}
	return out, nil
}

// workspaceCmd onboards and inspects workspaces. `create` is the load-bearing
// verb: a run whose policy names workspace_mounts/workspace_repos is refused
// (422) unless that source is already ONBOARDED — an un-bypassable gate that
// runs over inline, stored and default policies alike. This family is what
// makes the gate clearable outside the console.
//
// Interactive workspace review — the requirements contract, approved-egress
// promotion, llm-cred binding, Record sessions and their confined replay, and
// env-as-code — stays console-only: it is a review loop, not a scriptable step.
func workspaceCmd(client clientFn) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "workspace",
		Aliases: []string{"workspaces"},
		Short:   "Onboard and inspect workspaces (a run may only mount/clone an onboarded source)",
	}

	var req sdk.WorkspaceRequest
	var createJSON bool
	var sourceArgs []workspaceSourceArg
	var createRunner string
	create := &cobra.Command{
		Use:   "create --kind local_dir --source <path> [--add TYPE:VALUE[@TARGET] ...] [--attach SOURCE-ID[@TARGET][:ro|:rw] ...]",
		Short: "Onboard a workspace (this is what clears the run-create onboarding gate)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			sources, err := resolveSourceArgs(cmd, client, sourceArgs)
			if err != nil {
				return err
			}
			req.Sources = append(req.Sources, sources...)
			// Default the name to the source (legacy shape) or the first
			// source: onboarding one directory should not require inventing a
			// label for it.
			if req.Name == "" {
				switch {
				case req.Source != "":
					req.Name = req.Source
				case len(req.Sources) > 0:
					req.Name = firstWorkspaceSourceLabel(req.Sources[0])
				}
			}
			if err := bindDirSources(&req, createRunner); err != nil {
				return err
			}
			ws, err := client().CreateWorkspace(cmd.Context(), req)
			if err != nil {
				return err
			}
			if createJSON {
				return emitJSON(cmd.OutOrStdout(), ws)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "created workspace %s (%q, %s, status %s)\n", ws.ID, ws.Name, workspaceComposition(ws), ws.Status)
			return nil
		},
	}
	create.Flags().StringVar(&req.Name, "name", "", "human-readable name (defaults to --source, or the first --add or --attach source)")
	create.Flags().StringVar((*string)(&req.Kind), "kind", "", "local_dir (a host directory), repo (a git slug/URL) or container (a base image ref) — a single legacy source; mutually exclusive with --add")
	create.Flags().StringVar(&req.Source, "source", "", "absolute host path, repo slug/clone URL, or image ref — validated by the same deny-list the run path uses")
	create.Flags().StringVar(&req.Ref, "ref", "", "git ref (branch/tag/sha); repo kind only")
	create.Flags().StringVar(&req.DefaultTarget, "target", "", "default in-container mount/clone target (must be under /home/agent, /work or /workspace)")
	create.Flags().BoolVar(&req.Writable, "writable", false, "mount READ-WRITE so a run attaching this source can PERSIST changes to the host directory (default read-only)")
	create.Flags().Var(sourceFlag{list: &sourceArgs}, "add", `add one composition source, repeatable (--add and --attach keep the order given; the first source is the primary one): `+
		`"dir:/host/path[@/target]", "repo:org/lib[@/target]", or "ephemeral:[@/target]" (mutually exclusive with --kind/--source/--ref/--target/--writable; no per-source --ref/--writable in this form)`)
	create.Flags().Var(sourceFlag{list: &sourceArgs, attach: true}, "attach", `attach one LIBRARY source by id, repeatable: "SOURCE-ID[@/target][:ro|:rw]" (ids from `+"`wardyn source list`"+`; default read-only, ":rw" opts a dir into read-write)`)
	create.Flags().StringVar(&createRunner, "runner", "", "The id of one of your own runners that holds the folders. Every dir folder in this command is on it.")
	create.Flags().BoolVar(&createJSON, "json", false, "emit the created workspace as JSON")

	var listJSON bool
	var listLimit, listOffset int
	list := &cobra.Command{
		Use:   "list",
		Short: "List onboarded workspaces",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			wss, truncated, err := client().ListWorkspacesPage(cmd.Context(), listPageOptsAt(listLimit, listOffset)...)
			if err != nil {
				return err
			}
			warnListTruncated(cmd, truncated, "workspace", len(wss), listOffset)
			if listJSON {
				return emitJSON(cmd.OutOrStdout(), wss)
			}
			tw := newTab(cmd.OutOrStdout())
			fmt.Fprintln(tw, "ID\tNAME\tCOMPOSITION\tSTATUS")
			for _, ws := range wss {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", ws.ID, termLine(ws.Name), termLine(workspaceComposition(ws)), ws.Status)
			}
			return tw.Flush()
		},
	}
	list.Flags().BoolVar(&listJSON, "json", false, "emit raw JSON")
	list.Flags().IntVar(&listLimit, "limit", 0, "max rows to return (0 = server default page)")
	list.Flags().IntVar(&listOffset, "offset", 0, "skip this many rows (page forward past a truncated list)")

	getJSON := false
	get := &cobra.Command{
		Use:   "get <workspace-id>",
		Short: "Show one workspace (full row, including its scan profile)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseID("workspace", args[0])
			if err != nil {
				return err
			}
			ws, err := client().GetWorkspace(cmd.Context(), id)
			if err != nil {
				return err
			}
			if getJSON {
				return emitJSON(cmd.OutOrStdout(), ws)
			}
			tw := newTab(cmd.OutOrStdout())
			fmt.Fprintln(tw, "ID\tNAME\tCOMPOSITION\tSTATUS")
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", ws.ID, termLine(ws.Name), termLine(workspaceComposition(ws)), ws.Status)
			return tw.Flush()
		},
	}
	get.Flags().BoolVar(&getJSON, "json", false, "emit raw JSON (default: a one-line composition table)")

	del := &cobra.Command{
		Use:     "delete <workspace-id>",
		Aliases: []string{"rm"},
		Short:   "Delete a workspace (runs can no longer mount/clone its source)",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseID("workspace", args[0])
			if err != nil {
				return err
			}
			if err := client().DeleteWorkspace(cmd.Context(), id); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "workspace %s deleted\n", args[0])
			return nil
		},
	}

	scan := &cobra.Command{
		Use:   "scan <workspace-id>",
		Short: "Scan a workspace to derive its least-privilege profile",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseID("workspace", args[0])
			if err != nil {
				return err
			}
			// The reply shape varies (a completed profile vs an accepted async
			// run), so emit it raw rather than pretending it is one shape.
			raw, err := client().ScanWorkspace(cmd.Context(), id)
			if err != nil {
				return err
			}
			return emitJSON(cmd.OutOrStdout(), raw)
		},
	}

	cmd.AddCommand(create, list, get, del, scan, workspaceBuildCmd(client), workspaceSetUnitCmd(client))
	return subcommandGroup(cmd)
}

// workspaceBuildCmd starts, refreshes or reads a workspace's image build.
func workspaceBuildCmd(client clientFn) *cobra.Command {
	var buildRefresh, buildStatus, buildJSON bool
	build := &cobra.Command{
		Use:   "build <workspace-id>",
		Short: "Build a workspace's image (--refresh rebuilds it from fresh inputs) and print its build state",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if buildRefresh && buildStatus {
				return fmt.Errorf("--refresh and --status cannot be used together")
			}
			id, err := parseID("workspace", args[0])
			if err != nil {
				return err
			}
			var b sdk.WorkspaceBuild
			if buildStatus {
				b, err = client().GetWorkspaceBuild(cmd.Context(), id)
			} else {
				b, err = client().BuildWorkspace(cmd.Context(), id, buildRefresh)
			}
			if err != nil {
				return err
			}
			if buildJSON {
				return emitJSON(cmd.OutOrStdout(), b)
			}
			printWorkspaceBuild(cmd.OutOrStdout(), id.String(), b)
			return nil
		},
	}
	build.Flags().BoolVar(&buildRefresh, "refresh", false, "rebuild from fresh inputs even when an image is kept; the new image replaces the old one only if no other build replaced it meanwhile")
	build.Flags().BoolVar(&buildStatus, "status", false, "print the current build state without starting a build")
	build.Flags().BoolVar(&buildJSON, "json", false, "emit the build state as JSON")
	return build
}

// printWorkspaceBuild writes the build state one line per set field; the record line says whether the
// image is reproducible.
func printWorkspaceBuild(w io.Writer, id string, b sdk.WorkspaceBuild) {
	fmt.Fprintf(w, "workspace %s: %s\n", id, b.State)
	if b.Image != "" {
		fmt.Fprintf(w, "image: %s\n", b.Image)
	}
	if b.Detail != "" {
		fmt.Fprintf(w, "detail: %s\n", b.Detail)
	}
	if b.RecordSHA256 != "" {
		repro := "not reproducible"
		if b.Reproducible != nil && *b.Reproducible {
			repro = "reproducible"
		}
		fmt.Fprintf(w, "record: %s (%s)\n", b.RecordSHA256, repro)
	}
}
