// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/cjohnstoniv/wardyn/internal/certbundle"
	"github.com/cjohnstoniv/wardyn/internal/cliutil"
	"github.com/cjohnstoniv/wardyn/internal/doctor"
	"github.com/cjohnstoniv/wardyn/internal/federation"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// runnerDoctorBound is how long the installed runner's own stages may take: its relay check starts a probe
// container, which may wait on a slow engine.
const runnerDoctorBound = 4 * time.Minute

// doctorCmd is `wardyn doctor`: the connection to your organisation, stage by stage, changing no setting.
func doctorCmd(client func() *sdk.Client) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check, stage by stage, how this computer reaches your organisation (changes no setting)",
		Long: `Run the connection checks in order and print one line per stage: the organisation URL and where it came from,
name resolution, the proxy route, the TLS handshake (the issuer presented and which trust store verified it),
/healthz and the server version, and who /api/v1/me says you are. When a runner is installed on this computer, its
own stages follow (its engine, proxy image and relay), then whether the organisation parked any of its exit
receipts, then, for an administrator or security administrator, one line per link on its post-quantum posture (what it is
configured to do, where its key-exchange group is observed, and its certificate algorithm, flagged when classical). A
failing stage names the setting that fixes it.

Names are shown, values are not: no token, password or proxy credential appears in either format. doctor changes
no setting. Like every command that calls the server, it renews a saved sign-in whose access token is spent, and
stores the renewal, or the server's refusal of it, with that sign-in. It exits 0 when no stage failed and 1
otherwise; --json prints the same stages as data.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := client()
			net := doctor.Network{OrgURL: c.BaseURL, Source: urlSource(cmd), OrgSetting: "WARDYN_URL", Identity: true, Token: c.Token,
				TokenSource: authHintFor.tokenFrom, TokenSignIn: authHintFor.tokenFrom == tokenFromLogin, OriginCASource: "`wardyn ca add`",
				ExtraCASource: "WARDYN_TRUSTED_CA_FILE", ExtraCA: trustedCAPool(os.Getenv("WARDYN_TRUSTED_CA_FILE"))}
			// The anchors `wardyn ca add` stored vouch for the organisation's host here as they do in orgClient, and a
			// store orgClient refuses is a failed stage, as it fails every other command.
			anchors, aerr := storedAnchors(c.BaseURL)
			if len(anchors) > 0 {
				net.OriginCA = certbundle.Pool(anchors)
			}
			report := doctor.Report{Stages: net.Run(cmd.Context())}
			if aerr != nil {
				report.Stages = append([]doctor.Stage{doctor.FailStage("cli-ca", aerr.Error(), "", caHint(aerr))}, report.Stages...)
			}
			connected := report.OK()
			report.Stages = append(report.Stages, runnerStages(cmd.Context(), net.ServerVersion)...)
			report.Stages = append(report.Stages, parkedExitStages(cmd.Context(), c)...)
			report.Stages = append(report.Stages, postQuantumStages(cmd.Context(), c, connected)...)
			report = report.Scrubbed()
			write := report.WriteText
			if asJSON {
				write = report.WriteJSON
			}
			if err := write(cmd.OutOrStdout()); err != nil {
				return err
			}
			if !report.OK() {
				return &exitError{code: 1, err: errors.New("doctor: one or more stages failed")}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the stages as JSON")
	return cmd
}

// urlSource names where the URL the command dials came from, in resolveURL's own order.
func urlSource(cmd *cobra.Command) string {
	switch {
	case cmd.Flags().Changed("url"):
		return "--url"
	case os.Getenv("WARDYN_URL") != "":
		return "WARDYN_URL"
	case urlFromDefault:
		return "the built-in default: nothing named an organisation"
	}
	return "the CLI profile that wardyn login saved"
}

// trustedCAPool is the bundle WARDYN_TRUSTED_CA_FILE names, nil when it names none or cannot be read: a
// runner reads that setting, and doctor only uses it to say whether it would have vouched for the server.
func trustedCAPool(path string) *x509.CertPool {
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	raw, _ := io.ReadAll(io.LimitReader(f, 1<<20))
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(raw) {
		return nil
	}
	return pool
}

// runnerStages are the installed runner's own stages, from its own doctor, so the two commands never
// disagree: the binary setup installed for this person is run with --runner-only. No binary there means no
// runner is installed here.
func runnerStages(ctx context.Context, serverVersion string) []doctor.Stage {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	path := doctor.RunnerdPath(runtime.GOOS, home, os.Getenv("XDG_DATA_HOME"))
	if _, err := os.Stat(path); path == "" || err != nil {
		return []doctor.Stage{doctor.SkipStage("runner", "no runner is installed on this computer")}
	}
	args := []string{"doctor", "--runner-only", "--json"}
	if serverVersion != "" {
		args = append(args, "--server-version", serverVersion)
	}
	ctx, cancel := context.WithTimeout(ctx, runnerDoctorBound)
	defer cancel()
	c := exec.CommandContext(ctx, path, args...) // #nosec G204 -- the binary setup installed for this person
	c.Env = cliutil.ScrubChildEnv(os.Environ())
	// On timeout, interrupt rather than kill, so the child's deferred probe-container removal runs.
	c.Cancel = func() error { return c.Process.Signal(os.Interrupt) }
	c.WaitDelay = 15 * time.Second
	// A failing stage exits 1 and still prints its stages, so the output decides, not the exit code.
	out, runErr := c.Output()
	var report struct{ Stages []doctor.Stage }
	if err := json.Unmarshal(out, &report); err != nil || len(report.Stages) == 0 {
		return []doctor.Stage{doctor.FailStage("runner", fmt.Sprintf("the installed runner (%s) did not report its stages: %v", path, errors.Join(runErr, err)), "", fmt.Sprintf("the installed wardyn-runnerd at %[1]s is older than this CLI or failed; re-run `wardyn-runnerd setup` with this release, or run `%[1]s doctor` to see why", path))}
	}
	return report.Stages
}

// parkedExitStages is the runner-exits stage for the runner whose identity is on this computer and
// registered with this organisation; nothing when there is none.
func parkedExitStages(ctx context.Context, c *sdk.Client) []doctor.Stage {
	local, err := findRunnerIdentity()
	if err != nil || local.dir == "" || local.id.RunnerID == uuid.Nil || local.id.OrgURLSHA256 != federation.OrgURLSHA256(c.BaseURL) {
		return nil
	}
	return []doctor.Stage{parkedExitStage(ctx, c, local.id.RunnerID)}
}

// parkedExitStage says whether the organisation parked any of the runner's exit receipts: refused on
// every try for about ten minutes as a foreign, stale or incomplete incarnation, kept, and no longer
// retried. Only an administrator can look further, so it names no setting.
func parkedExitStage(ctx context.Context, c *sdk.Client, runner uuid.UUID) doctor.Stage {
	view, err := c.GetMyRunner(ctx, runner)
	if err != nil {
		return doctor.SkipStage("runner-exits", "could not read this runner from the organisation: "+err.Error()+
			". If the runner was revoked the organisation no longer shows it to its owner, so this cannot say whether it parked any exit receipts: "+
			"ask an administrator to look for runner.exit.park audit rows (docs/runner-offline.md#a-parked-exit-receipt)")
	}
	if view.ParkedExits == 0 {
		return doctor.OKStage("runner-exits", "the organisation has parked none of this runner's exit receipts")
	}
	return doctor.FailStage("runner-exits", fmt.Sprintf("the organisation parked %d of this runner's exit receipts: it refused each on every try as a foreign, stale "+
		"or incomplete incarnation, keeps it and no longer retries it, so its run keeps the state the organisation last recorded", view.ParkedExits), "",
		"ask an administrator to read the run's runner.exit.park audit row and, to start the run again, follow docs/runner-offline.md#a-parked-exit-receipt")
}
