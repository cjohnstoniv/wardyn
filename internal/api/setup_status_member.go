// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"github.com/cjohnstoniv/wardyn/internal/setup"
)

// redactSetupStatusForUser drops the operator/admin-facing DIAGNOSTIC detail a member has no route to act on: the
// environment/credential checklist rows, resident-CLI login detection, secret NAMES, and the integration rows' OWN
// credential refs, egress hosts and operator config (secret names by another name). It keeps what a member's own console
// needs: Ready/Auth (App.tsx's reachability gate), HasRuns, and every field the run-launch UI reads (Bedrock.Ready,
// Harness*, Integrations, Platform, AgeKey). It only ZEROES fields of an already-computed 200, so it never produces an error.
// Runner.ConfinementClasses survives: deriveReadiness (ui/lib/readiness.ts) reads it for barrierReady, which gates the
// keyless demos' Start button for every role. Driver, ConfinementSubstrates and EphemeralDiskEnforcement are dropped.
// Kubernetes survives as a bare boolean (#1238): /healthz already names the runner. The strip is structural (SetupRunner is
// rebuilt from ConfinementClasses and the Kubernetes bit alone, so a later field drops by default);
// TestRedactSetupStatusForMember_DropsHostCredentialPosture pins it. Secrets.Present keeps demoSecretNames' presence bits
// (#850): the demo catalog's seed-secret names are already public in the client bundle, and without them walkableDemos
// (setup/steps.ts) never offers a demo whose secret an admin stored.
func redactSetupStatusForUser(st SetupStatus) SetupStatus {
	st.Checks = []SetupCheck{}
	// Say the strip happened, so a reader never takes [] for "nothing is wired".
	st.ChecksRedacted = true
	st.Providers = []SetupProvider{}
	st.Secrets = SetupSecrets{Present: demoSecretPresence(st.Secrets.Present)}
	st.Runner = SetupRunner{ConfinementClasses: st.Runner.ConfinementClasses, Kubernetes: st.Runner.Kubernetes, ComputerFolders: st.Runner.ComputerFolders, SandboxStart: st.Runner.SandboxStart}
	// Host credential/environment posture — a description of the OPERATOR'S
	// MACHINE, not of anything a member can act on, and the last place a member
	// could read it off this endpoint. SCM names which git credentials sit on
	// the wardynd host's disk (a gh session, ~/.git-credentials, ~/.netrc, a
	// plaintext-ish "store"/"cache" helper); HostProxy carries the corporate
	// proxy topology, host:port and a "the operator's proxy credentials live
	// here" flag.
	st.SCM = setup.SCMPosture{}
	st.HostProxy = setup.HostProxyDetection{}
	// The same rows /integrations publishes, and the same projection. Dropping
	// SetupSecrets.Present as "secret NAMES" while shipping
	// integrations[].secrets[].secret_name in the SAME response body was the
	// contradiction: one credential-ref list withheld, an equivalent one beside
	// it passed through, together with the internal egress hosts and the
	// operator's connection config.
	st.Integrations = userSafeIntegrations(st.Integrations)
	return st
}

// demoSecretNames are ui/src/app/components/screens/demos/demo-catalog-secrets.ts's
// needsSecret values verbatim — the console demo catalog's own seed-secret
// names, kept here as the one server-side spelling so a renamed or added demo
// secret is a single-line diff in both places, not a drift risk.
var demoSecretNames = map[string]bool{
	"wardyn-demo-key":       true,
	"wardyn-demo-api-token": true,
	"wardyn-demo-pat":       true,
	"wardyn-demo-ssh-key":   true,
}

// demoSecretPresence narrows a secret-name list to the ones demoSecretNames
// lists — see redactSetupStatusForUser's own comment for why this subset
// alone survives redaction.
func demoSecretPresence(present []string) []string {
	out := make([]string, 0, len(present))
	for _, n := range present {
		if demoSecretNames[n] {
			out = append(out, n)
		}
	}
	return out
}
