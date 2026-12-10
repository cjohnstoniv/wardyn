// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"github.com/cjohnstoniv/wardyn/internal/setup"
)

// redactSetupStatusForUser drops the operator/admin-facing DIAGNOSTIC detail
// a member has no route to act on — the environment/credential checklist rows,
// resident-CLI login detection, and secret NAMES — the explicit drop list
// (checks/providers/secret names/runner detail), plus the integration rows' OWN
// credential refs, egress hosts and operator config, which are secret names by
// another name and were shipping in the same body — while keeping everything a
// member's own console needs: Ready/Auth (App.tsx's reachability gate) and
// HasRuns, plus every field the run-launch UI reads (Bedrock.Ready,
// Harness*, Integrations, Platform, AgeKey) so a member can still launch runs
// normally. This only ZEROES fields on an already-computed,
// already-200 response — it can never itself produce an error state (no
// non-401 error is possible for a member here, by construction).
//
// Runner.ConfinementClasses survives redaction: it is not diagnostic detail,
// it is the barrier-count signal ui/lib/readiness.ts's deriveReadiness reads
// verbatim to compute barrierReady, which gates the keyless demos' Start
// button (demo-screen.tsx) for every role. Dropping it zeroed barrierReady
// for every member regardless of the real runner state. Only Driver and the
// per-class ConfinementSubstrates map — genuine diagnostic detail — are
// dropped. So is EphemeralDiskEnforcement: which word binds a run's disk_mib
// is an operator's sizing answer, actionable only on the providers/setup
// surfaces a member has no route to. Kubernetes survives as a bare boolean
// (#1238) — the anonymous /healthz already names the runner, so it discloses
// nothing new. The strip is structural
// (the SetupRunner below is rebuilt from ConfinementClasses and the Kubernetes bit alone, so a field
// added later is dropped by default rather than by a line somebody remembered
// to write); TestRedactSetupStatusForMember_DropsHostCredentialPosture pins it.
// Secrets.Present keeps demoSecretNames' presence bits (#850): those are the
// console demo catalog's own seed-secret names
// (demo-catalog-secrets.ts's needsSecret values, e.g. "wardyn-demo-key"),
// already public in the shipped client bundle — knowing one is stored says
// nothing about the deployment's real credential posture, unlike a real
// provider secret name. Without this, walkableDemos/stepOrder
// (setup/steps.ts) never offer a demo whose secret an admin has in fact
// stored, because their only signal is this same, otherwise fully redacted,
// list.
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
