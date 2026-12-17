// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"encoding/json"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/javatrust"
	"github.com/cjohnstoniv/wardyn/internal/runner/sizing"
)

// Sandbox-launch primitives shared by every substrate (SECURITY-RELEVANT
// where noted): pure data/string transforms a future non-Docker substrate
// needs byte-identical, hoisted into this TAGLESS file so no substrate
// re-derives (and risks drifting) the agent contract.

// ProxyListenPort is the port wardyn-proxy listens on inside the per-run
// internal network/namespace. The agent's ONLY egress (the sign-in listener on
// SigninListenPort, when open, admits the person's sign-in browser alone).
const ProxyListenPort = 3128

// Conservative platform resource defaults, applied when a Resources field is
// zero, so EVERY agent sandbox is capped even when policy sets nothing:
// without them one runaway or prompt-injected agent can OOM-kill the host,
// fork-bomb the host PID space, or fill host storage and take sibling runs
// down with it (see types.ResourceLimits). A policy value always overrides.
const (
	DefaultCPUMillis = sizing.DefaultCPUMillis // 2 vCPU
	DefaultMemoryMiB = sizing.DefaultMemoryMiB // 4 GiB hard memory cap
	DefaultPidsLimit = sizing.DefaultPidsLimit // max processes/threads (fork-bomb guard)
)

// PriorAgentIdleScript is AgentIdleScript as 0.10.0 through 0.11.0-rc.10 shipped it, byte for byte. A sandbox started
// by a runner or server of those releases still runs it as PID 1, and agentStoppable accepts it so a folder bring-back
// still works across an upgrade. Never edit it; TestPriorAgentIdleScript_Frozen pins its hash.
const PriorAgentIdleScript = `d=/tmp/wardyn
t=` + TrustedCAMountPath + `
if [ -n "${WARDYN_MITM_CA_PEM:-}" ] || [ -s "$t" ]; then
  mkdir -p "$d" 2>/dev/null; chmod 1777 "$d" 2>/dev/null || true
  n="$d/.ca-tmp"
  { { [ -z "${WARDYN_MITM_CA_PEM:-}" ] || printf '%s\n' "$WARDYN_MITM_CA_PEM"; [ ! -s "$t" ] || cat "$t"; } > "$n" && chmod 0644 "$n" && mv -f "$n" "$d/mitm-ca.pem"; } 2>/dev/null || rm -f "$n" 2>/dev/null || true
  sys=""
  for c in /etc/ssl/certs/ca-certificates.crt /etc/ssl/cert.pem /etc/pki/tls/certs/ca-bundle.crt; do
    [ -f "$c" ] && sys="$c" && break
  done
  if [ -n "$sys" ]; then
    { cat "$sys" "$d/mitm-ca.pem" > "$n" && chmod 0644 "$n" && mv -f "$n" "$d/ca-bundle.pem"; } 2>/dev/null || rm -f "$n" 2>/dev/null || true
  else
    { cp "$d/mitm-ca.pem" "$n" && chmod 0644 "$n" && mv -f "$n" "$d/ca-bundle.pem"; } 2>/dev/null || rm -f "$n" 2>/dev/null || true
    echo "wardyn: no system CA bundle found; ca-bundle.pem is proxy-CA-only (non-MITM TLS hosts will not verify)" >&2
  fi
  if command -v update-ca-certificates >/dev/null 2>&1; then
    cp "$d/mitm-ca.pem" /usr/local/share/ca-certificates/wardyn-mitm.crt 2>/dev/null && update-ca-certificates >/dev/null 2>&1 || true
  fi
fi
trap 'exit 143' TERM
trap 'exit 130' INT
while :; do sleep 3600 & wait $!; done`

// PriorAgentIdleScript011 is AgentIdleScript as 0.11.0-rc.11 through 0.12.0-rc.1 shipped it (0.11.0, 0.11.1, 0.11.2
// and 0.11.3 among them), byte for byte: the first text with the Java trust store, whose lock was a directory. A
// sandbox started by a runner or server of those releases still runs it as PID 1; agentStoppable accepts it so a folder
// bring-back still works across an upgrade, and the Docker driver's fenced start accepts it as a stopped container's
// command. Never edit it; TestPriorAgentIdleScript011_Frozen pins its hash.
const PriorAgentIdleScript011 = `trap 'exit 143' TERM
trap 'exit 130' INT
d=/tmp/wardyn
t=/etc/wardyn-trusted-ca.pem
j="$d-java"
jown=""; jok=""
wid="${WARDYN_JAVA_BOOT:-c}"
case "$wid" in ""|*[!0-9a-f]*) wid="";; esac
if [ -n "$wid" ]; then wid="${WARDYN_RUN_ID:-norun}.$wid"; fi
id="$wid"
wardyn_rmstage() {
  if [ -L "$1" ]; then rm -f "$1" 2>/dev/null
  elif [ -d "$1" ] && [ -O "$1" ]; then
    rm -f "$1/src.out" "$1/src.fps" "$1/t.p12" "$1/merge.out" "$1/list.out" "$1/dst.fps" 2>/dev/null
    rmdir "$1" 2>/dev/null || true
  fi
  return 0
}
if [ -n "$id" ] && [ -n "${WARDYN_MITM_CA_P12:-}" ] && [ -z "${WARDYN_JAVA_NOSTATE:-}" ] && [ ! -e "$j" ] && [ ! -L "$j" ]; then mkdir "$j" 2>/dev/null && chmod 0755 "$j" 2>/dev/null; fi
if [ -L "$j" ]; then jok=""
elif [ -d "$j" ] && { [ -O "$j" ] || [ "${WARDYN_JAVA_VOLUME:-}" = 1 ]; }; then jok=1
fi
if [ -n "${WARDYN_JAVA_NOSTATE:-}" ]; then jok=""; fi
if [ -z "$jok" ] && { [ -e "$j" ] || [ -L "$j" ]; } && [ -n "${WARDYN_MITM_CA_P12:-}" ] && [ -z "${WARDYN_JAVA_NOSTATE:-}" ]; then
  echo "wardyn: the Java trust directory is a link or not this user's, so this sandbox has no Java trust store; JVM clients trust only the JDK's own roots" >&2
fi
if [ -z "$id" ]; then
  if [ -n "${WARDYN_MITM_CA_P12:-}" ]; then echo "wardyn: this sandbox's start identity is malformed, so it has no Java trust store; JVM clients trust only the JDK's own roots" >&2; fi
elif [ -n "$jok" ] && mkdir "$j/.lock.$id" 2>/dev/null; then
  jown=1
  rm -f "$j/state" "$j/.state" "$j/truststore.p12" 2>/dev/null
  for o in "$j"/.lock.*; do
    if [ "$o" = "$j/.lock.$id" ]; then continue; fi
    if [ -L "$o" ]; then rm -f "$o" 2>/dev/null; elif [ -d "$o" ]; then rmdir "$o" 2>/dev/null || true; fi
  done
  for o in "$j"/.build.*; do wardyn_rmstage "$o"; done
  if [ -n "${WARDYN_MITM_CA_P12:-}" ]; then
    { printf 'pending %s %s\n' "$id" "$WARDYN_MITM_CA_P12" > "$j/.state"; } 2>/dev/null && mv -f "$j/.state" "$j/state" 2>/dev/null
  fi
fi
if [ -n "${WARDYN_MITM_CA_PEM:-}" ] || [ -s "$t" ]; then
  mkdir -p "$d" 2>/dev/null; chmod 1777 "$d" 2>/dev/null || true
  n="$d/.ca-tmp"
  { { [ -z "${WARDYN_MITM_CA_PEM:-}" ] || printf '%s\n' "$WARDYN_MITM_CA_PEM"; [ ! -s "$t" ] || cat "$t"; } > "$n" && chmod 0644 "$n" && mv -f "$n" "$d/mitm-ca.pem"; } 2>/dev/null || rm -f "$n" 2>/dev/null || true
  sys=""
  for c in /etc/ssl/certs/ca-certificates.crt /etc/ssl/cert.pem /etc/pki/tls/certs/ca-bundle.crt; do
    [ -f "$c" ] && sys="$c" && break
  done
  if [ -n "$sys" ]; then
    { cat "$sys" "$d/mitm-ca.pem" > "$n" && chmod 0644 "$n" && mv -f "$n" "$d/ca-bundle.pem"; } 2>/dev/null || rm -f "$n" 2>/dev/null || true
  else
    { cp "$d/mitm-ca.pem" "$n" && chmod 0644 "$n" && mv -f "$n" "$d/ca-bundle.pem"; } 2>/dev/null || rm -f "$n" 2>/dev/null || true
    echo "wardyn: no system CA bundle found; ca-bundle.pem is proxy-CA-only (non-MITM TLS hosts will not verify)" >&2
  fi
  if command -v update-ca-certificates >/dev/null 2>&1; then
    cp "$d/mitm-ca.pem" /usr/local/share/ca-certificates/wardyn-mitm.crt 2>/dev/null && update-ca-certificates >/dev/null 2>&1 || true
  fi
wardyn_kt() {
  o="$1"; shift
  ( unset JAVA_TOOL_OPTIONS JDK_JAVA_OPTIONS _JAVA_OPTIONS CLASSPATH; exec "$k" "$@" ) > "$o" 2>&1 < /dev/null &
  p=$!; i=0
  while kill -0 "$p" 2>/dev/null; do
    if [ "$i" -ge 75 ]; then kill -9 "$p" 2>/dev/null; break; fi
    if sleep 0.2 2>/dev/null; then i=` + "`" + `expr "$i" + 1` + "`" + `; else sleep 1; i=` + "`" + `expr "$i" + 5` + "`" + `; fi
  done
  wait "$p"
}
wardyn_fpset() {
  awk '/^Certificate fingerprints:/ { f = 1; next }
       f && /^[ \t]*SHA256: / { v = $0; sub(/^[ \t]*SHA256: */, "", v); sub(/[ \t]*$/, "", v)
                                if (length(v) == 95 && v ~ /^[0-9A-F][0-9A-F](:[0-9A-F][0-9A-F])*$/) print v; f = 0; next }
       /^$/ { f = 0 }' "$1"
}
wardyn_fps() {
  [ -s "$1" ] || return 1
  for f in $WARDYN_MITM_CA_SHA256; do grep -Fx "$f" "$2" >/dev/null 2>&1 || return 1; done
  grep -Fxv -f "$2" "$1" >/dev/null 2>&1; [ "$?" = 1 ] || return 1
  return 0
}
wardyn_noentry() { grep -E 'PrivateKeyEntry|SecretKeyEntry' "$1" >/dev/null 2>&1; [ "$?" = 1 ]; }
if [ -n "${jown:-}" ] && [ -n "${WARDYN_MITM_CA_P12:-}" ] && [ -d "$j" ]; then
  k="${WARDYN_KEYTOOL:-}"
  if [ -z "$k" ]; then
    if [ -n "${JAVA_HOME:-}" ] && [ -x "$JAVA_HOME/bin/keytool" ]; then k="$JAVA_HOME/bin/keytool"; fi
    [ -n "$k" ] || k=` + "`" + `command -v keytool 2>/dev/null` + "`" + ` || k=""
  fi
  st=none
  if [ -n "$k" ] && [ -x "$k" ]; then
    st=failed
    h=` + "`" + `readlink -f "$k" 2>/dev/null` + "`" + ` || h="$k"; h="${h%/bin/keytool}"; if [ -d "$h/jre/lib/security" ]; then h="$h/jre"; fi
    src=""; for f in "$h/lib/security/jssecacerts" "$h/lib/security/cacerts"; do if [ -f "$f" ]; then src="$f"; break; fi; done
    s=` + "`" + `mktemp -d "$j/.build.XXXXXX" 2>/dev/null` + "`" + ` || s=""
    if [ -n "$src" ] && [ -n "$s" ] && [ -n "${WARDYN_MITM_CA_SHA256:-}" ] \
      && wardyn_kt "$s/src.out" -list -v -keystore "$src" -storepass changeit -J-Duser.language=en -J-Duser.country=US \
      && wardyn_fpset "$s/src.out" > "$s/src.fps" \
      && { printf '%s' "$WARDYN_MITM_CA_P12" | base64 -d > "$s/t.p12" 2>/dev/null || printf '%s' "$WARDYN_MITM_CA_P12" | base64 -D > "$s/t.p12" 2>/dev/null; } \
      && wardyn_kt "$s/merge.out" -importkeystore -noprompt -srckeystore "$src" -srcstorepass changeit -destkeystore "$s/t.p12" -deststoretype PKCS12 -deststorepass changeit \
           -J-Dkeystore.pkcs12.certProtectionAlgorithm=NONE -J-Dkeystore.pkcs12.macAlgorithm=NONE \
      && wardyn_kt "$s/list.out" -list -v -keystore "$s/t.p12" -storetype PKCS12 -storepass wardyn-unused -J-Duser.language=en -J-Duser.country=US \
      && wardyn_noentry "$s/list.out" \
      && wardyn_fpset "$s/list.out" > "$s/dst.fps" \
      && wardyn_fps "$s/src.fps" "$s/dst.fps" \
      && chmod 0644 "$s/t.p12" && mv -f "$s/t.p12" "$j/truststore.p12"; then st=ok; fi
    if [ -n "$s" ]; then wardyn_rmstage "$s"; fi
    if [ "$st" != ok ]; then echo "wardyn: could not build the Java trust store; JVM clients in this sandbox trust only the JDK's own roots" >&2; fi
  fi
  { printf '%s %s %s\n' "$st" "$id" "$WARDYN_MITM_CA_P12" > "$j/.state"; } 2>/dev/null && mv -f "$j/.state" "$j/state" 2>/dev/null
fi
fi
while :; do sleep 3600 & wait $!; done`

// AgentIdleScript is the agent sandbox's main (idle) process for
// non-interactive runs: installs the per-run TLS-MITM CA (when delivered),
// required so claude trusts the proxy's TLS termination of api.anthropic.com,
// then idles while the task Exec does the real work. Writes the exact paths
// internal/api pins (/tmp/wardyn, any-uid-writable) and assembles the
// COMBINED bundle (system roots + per-run CA) that
// SSL_CERT_FILE/REQUESTS_CA_BUNDLE/CURL_CA_BUNDLE point at, since those vars
// REPLACE the client trust store. Keep in lockstep with install_mitm_ca in
// deploy/images/common/agent-run-lib.sh. A runner's own bundle mounted at
// TrustedCAMountPath is appended after the PEM. No-op when WARDYN_MITM_CA_PEM is
// unset and nothing is mounted there. Each file is written to a temp file in the same
// directory and renamed into place, mitm-ca.pem first and ca-bundle.pem last, so a
// reader (ExecCAWait, a TLS client) never sees a partial file. The script holds no "$$" or "$(": Kubernetes
// rewrites those in a pod Command, and bring-back matches PID 1's command line to this text byte for byte. The idle loop is
// TERM-aware: as PID 1, a bare `sleep` ignores SIGTERM and would wait out the full
// kill timeout; this exits 143/130, not 0, so an out-of-band stop still reads as a
// signal kill downstream. The traps are first, so TERM during a Java build is handled within one 0.2 s poll. On every
// start it takes this start's Java lock; the owner removes earlier Java files and, after ca-bundle.pem, builds
// /tmp/wardyn-java/truststore.p12 (javatrust) as this user, bounded, with its own state file. Nothing here waits on it.
const AgentIdleScript = `trap 'exit 143' TERM
trap 'exit 130' INT
d=/tmp/wardyn
t=` + TrustedCAMountPath + `
j="$d-java"
` + javatrust.ShPrepare + `if [ -n "${WARDYN_MITM_CA_PEM:-}" ] || [ -s "$t" ]; then
  mkdir -p "$d" 2>/dev/null; chmod 1777 "$d" 2>/dev/null || true
  n="$d/.ca-tmp"
  { { [ -z "${WARDYN_MITM_CA_PEM:-}" ] || printf '%s\n' "$WARDYN_MITM_CA_PEM"; [ ! -s "$t" ] || cat "$t"; } > "$n" && chmod 0644 "$n" && mv -f "$n" "$d/mitm-ca.pem"; } 2>/dev/null || rm -f "$n" 2>/dev/null || true
  sys=""
  for c in /etc/ssl/certs/ca-certificates.crt /etc/ssl/cert.pem /etc/pki/tls/certs/ca-bundle.crt; do
    [ -f "$c" ] && sys="$c" && break
  done
  if [ -n "$sys" ]; then
    { cat "$sys" "$d/mitm-ca.pem" > "$n" && chmod 0644 "$n" && mv -f "$n" "$d/ca-bundle.pem"; } 2>/dev/null || rm -f "$n" 2>/dev/null || true
  else
    { cp "$d/mitm-ca.pem" "$n" && chmod 0644 "$n" && mv -f "$n" "$d/ca-bundle.pem"; } 2>/dev/null || rm -f "$n" 2>/dev/null || true
    echo "wardyn: no system CA bundle found; ca-bundle.pem is proxy-CA-only (non-MITM TLS hosts will not verify)" >&2
  fi
  if command -v update-ca-certificates >/dev/null 2>&1; then
    cp "$d/mitm-ca.pem" /usr/local/share/ca-certificates/wardyn-mitm.crt 2>/dev/null && update-ca-certificates >/dev/null 2>&1 || true
  fi
` + javatrust.ShBuild + `fi
while :; do sleep 3600 & wait $!; done`

// ExecCAWait is the shell a person's exec runs first (internal/api's sshExecArgv). A run reads RUNNING
// once its sandbox has started, while the idle process (AgentIdleScript, or install_mitm_ca under
// `agent-run --idle`) may still be writing /tmp/wardyn/mitm-ca.pem and ca-bundle.pem, so a TLS call
// in the first exec failed on a file its CA variables name. When those variables name these files and
// a CA was delivered (the idle script's own test), it waits up to 15 seconds for both, then refuses
// with a sentence and exit 1. A run with no CA, or whose variables name other files, never waits, nor
// does a macOS guest, where nothing writes /tmp/wardyn (its CA lands in ~/.wardyn). The counter's name is one no image is expected to export.
// It then exports this run's Java trust store once this start's build reports ok (ExecJavaTrust).
const ExecCAWait = `if [ "${SSL_CERT_FILE:-}" = /tmp/wardyn/ca-bundle.pem ] && { [ -n "${WARDYN_MITM_CA_PEM:-}" ] || [ -s ` + TrustedCAMountPath + ` ]; } && [ "$(uname -s 2>/dev/null)" = Linux ]; then
  wardyn_ca_wait=0
  while [ ! -s /tmp/wardyn/mitm-ca.pem ] || [ ! -s /tmp/wardyn/ca-bundle.pem ]; do
    if [ "$wardyn_ca_wait" -ge 75 ]; then
      echo "wardyn: this run's CA files (/tmp/wardyn/mitm-ca.pem and ca-bundle.pem) were not written within 15 seconds, so the command did not run: its TLS calls would fail." >&2
      echo "wardyn: try again; if it keeps happening, end the run and start a new one." >&2; exit 1
    fi
    if sleep 0.2 2>/dev/null; then wardyn_ca_wait=$((wardyn_ca_wait+1)); else sleep 1; wardyn_ca_wait=$((wardyn_ca_wait+5)); fi
  done
fi
` + ExecJavaTrust

// ExecJavaTrust is the part of ExecCAWait that adds -Djavax.net.ssl.trustStore, with the run's proxy properties, to
// JAVA_TOOL_OPTIONS (javatrust.ShExport): the same text install_mitm_ca and attach-bashrc.sh carry, so every Wardyn
// shell exports the one store the same way.
// With an idle builder advertised in WARDYN_JAVA_IDLE it waits, at most 15 s, for this start's build; it never waits
// for the CA files, and with no advertisement it never waits at all.
const ExecJavaTrust = javatrust.ShExport

// knownNonVaultRuntimes are OCI runtime families known to NOT boot a
// per-sandbox KVM VM: runc/crun/sysbox share the host kernel, and runsc
// (gVisor) is a userspace-kernel sandbox (the Wall/CC2 tier). Named as
// literal strings so this tagless package never imports a build-tag-gated
// one. A substrate's CC3 pin naming one of these is a silent downgrade and
// is refused even under an explicit pin — unlike an unrecognized runtime
// name, which the operator is trusted to vouch for.
var knownNonVaultRuntimes = []string{"runc", "crun", "sysbox", "runsc"}

// IsKnownNonVaultRuntime reports whether name is a runtime positively known
// to deliver less than a VM boundary (the CC3/Vault floor guard). Prefix
// match, so "runc"/"crun-foo"/"sysbox-runc"/"runsc-*" are all caught. "krun"
// is NOT matched by the "crun" family (different leading byte), so libkrun
// (a real KVM microVM) stays eligible for CC3.
func IsKnownNonVaultRuntime(name string) bool {
	for _, fam := range knownNonVaultRuntimes {
		if strings.HasPrefix(name, fam) {
			return true
		}
	}
	return false
}

// RecorderArgv builds the argv an agent sandbox runs when session recording
// is enabled. It delegates to wardyn-rec (a thin binary in the agent image)
// so the GPL recorder (asciinema) is exec'd as a subprocess, never linked
// into Wardyn.
//
// Layout:
//
//	wardyn-rec -cast-dir <dir> [-out-dir <mount>] [-upload-url <proxy route>] -run <id> -- <agent argv...>
//
// uploadURL is the DEFAULT delivery path (the proxy's brokered recording
// route), letting the control plane MASK secrets before persisting the cast.
// outDir is the shared-mount fallback: no cross-run isolation, and its cast
// is UNMASKED since wardyn-rec holds no secret values. The two are MUTUALLY
// EXCLUSIVE — when uploadURL is set, -out-dir is dropped so an unmasked cast
// can never reach the API-served replay store.
//
// Only called when recording is enabled.
func RecorderArgv(castDir, outDir, uploadURL string, runID uuid.UUID, agentArgv []string) []string {
	out := []string{
		"wardyn-rec",
		"-cast-dir", castDir,
	}
	// Prefer the masked upload over the unmasked shared mount when both are
	// offered; -out-dir is only emitted as the fallback.
	if uploadURL != "" {
		out = append(out, "-upload-url", uploadURL)
	} else if outDir != "" {
		out = append(out, "-out-dir", outDir)
	}
	out = append(out, "-run", runID.String(), "--")
	return append(out, agentArgv...)
}

// proxySidecarEnvKnobNames is the single source of truth for
// ProxySidecarEnvKnobs' key list, so a consumer needing the NAMES without a
// live env (cmd/wardynd/envdoc_guard_test.go) reads the same list rather than
// a hand-copied one that can drift.
var proxySidecarEnvKnobNames = []string{
	"WARDYN_LLM_SCAN",
	// #203 folds the former WARDYN_GIT_PAT_BROKER_ENFORCE_BRANCH_NS into this
	// one name's {app,pat} scope — one knob to forward, not two.
	"WARDYN_GIT_BROKER_ENFORCE_BRANCH_NS",
	// The mid-run credential re-auth hold's budget. A knob missing from this
	// list is not "default", it is UNREACHABLE on a managed substrate.
	"WARDYN_CREDENTIAL_REAUTH_TIMEOUT",
	// The git broker's wait for a wait_for_review mint approval (docs/ENV.md).
	"WARDYN_GIT_APPROVAL_TIMEOUT",
	// The admin's opt-out from model token counting: off stops the proxy metering. A proxy older than
	// the meter ignores it, so an older pinned proxy is never refused for it.
	"WARDYN_MODEL_USAGE",
	// The proxy's shorter bound on serving a last-good injected credential past its lease (inject.go).
	"WARDYN_PROXY_STALE_CREDENTIAL_MAX",
	// The engine behind the egress host and method verdict: builtin (unset) or opa. The proxy reads it at start.
	"WARDYN_POLICY_EVALUATOR",
	// Opt in to reading the forge's push rulesets as evidence on the push row (proxy/push_forge_ruleset.go).
	"WARDYN_PUSH_FORGE_RULESETS",
}

// ProxySidecarEnvKnobNames returns a COPY of the knob-name list: exported for the
// envdoc guard, cloned so no caller can append to or reorder the list that decides
// what reaches every proxy sidecar.
func ProxySidecarEnvKnobNames() []string { return slices.Clone(proxySidecarEnvKnobNames) }

// ProxySidecarEnvKnobs returns the operator knobs the wardyn-proxy sidecar
// reads from ITS OWN environment — as name/value pairs, only for the ones
// wardynd has set — for a substrate to copy into the sidecar it creates.
//
// The sidecar does not inherit wardynd's environment on any substrate, so a
// knob a substrate forgets is UNREACHABLE rather than merely "off" — hence one
// list here, beside BuildProxyConfig, for every substrate. Values pass through
// verbatim; each knob's own reader does the parsing and fail-closed decision.
func ProxySidecarEnvKnobs() [][2]string {
	var out [][2]string
	for _, k := range proxySidecarEnvKnobNames {
		if v, ok := os.LookupEnv(k); ok {
			out = append(out, [2]string{k, v})
		}
	}
	return out
}

// BuildProxyConfig marshals a run's ProxyConfig (egress policy, MITM CA,
// injection rules, run token, ...) into the JSON payload every substrate
// delivers to its wardyn-proxy sidecar (on stdin on Docker, as a staged file on
// Kubernetes; never in its environment) — the proxy fails closed without it.
// port is the sidecar's listen port (ProxyListenPort in production;
// parameterized for tests).
func BuildProxyConfig(runID uuid.UUID, pc ProxyConfig, port int) ([]byte, error) {
	return json.Marshal(ProxyConfigOf(runID, pc, port))
}

// ProxyConfigOf is the proxy.Config a run's ProxyConfig becomes on its way to the sidecar. It is the
// one mapping: BuildProxyConfig marshals it, and a caller that asks what the proxy will do with the
// run reads it, so the two cannot differ.
func ProxyConfigOf(runID uuid.UUID, pc ProxyConfig, port int) proxy.Config {
	inj := make([]proxy.InjectionConfig, 0, len(pc.Injection))
	for _, g := range pc.Injection {
		inj = append(inj, proxy.InjectionConfig{InjectionRule: g.Rule, GrantID: g.GrantID})
	}
	cfg := proxy.Config{
		RunID:                runID,
		ControlPlaneURL:      pc.ControlPlaneURL,
		ControlPlaneCAPEM:    pc.ControlPlaneCAPEM,
		ControlPlanePeerID:   pc.ControlPlanePeerID,
		RunToken:             pc.RunToken,
		Policy:               pc.Policy,
		Injection:            inj,
		Listen:               ":" + strconv.Itoa(port),
		MITMCACertPEM:        pc.MITMCACertPEM,
		MITMCAKeyPEM:         pc.MITMCAKeyPEM,
		MITMHosts:            pc.MITMHosts,
		MITMLLM:              pc.MITMLLM,
		GitGrants:            pc.GitGrants,
		GitPushWithheld:      pc.GitPushWithheld,
		GitReadRefs:          pc.GitReadRefs,
		PATGrants:            pc.PATGrants,
		BrokeredPATGrantIDs:  pc.BrokeredPATGrantIDs,
		ResidentMints:        pc.ResidentMints,
		ADOGrant:             pc.ADOGrant,
		AzureGates:           pc.AzureGates,
		GitHubAPI:            pc.GitHubAPI,
		AzureARM:             pc.AzureARM,
		AWSSigV4:             pc.AWSSigV4,
		KubeAPI:              pc.KubeAPI,
		UpstreamProxyURL:     pc.UpstreamProxyURL,
		TrustedCAPEM:         pc.TrustedCAPEM,
		InternalHosts:        pc.InternalHosts,
		UpstreamProxyNoProxy: pc.UpstreamProxyNoProxy,
		LLMUpstreams:         pc.LLMUpstreams,
		LLMChannelHosts:      pc.LLMChannelHosts,
		LLMHeaders:           pc.LLMHeaders,
		LLMSecretHeaders:     pc.LLMSecretHeaders,
		LLMLaptopGateways:    pc.LLMLaptopGateways,
		ProviderModels:       pc.ProviderModels,
		InferencePaths:       pc.InferencePaths,
		ProviderDeployments:  proxyProviderDeployments(pc.ProviderDeployments),
		ProviderNames:        ProviderNamesFor(pc.ProviderNames, pc.ProviderDeployments),
		AliasOrigins:         pc.AliasOrigins,
		LLMUnavailableDetail: pc.LLMUnavailableDetail,
		LocalModels:          pc.LocalModels,
		AllowedModels:        pc.ModelLimit.proxyList(),
		ModelBudget:          pc.ModelBudget,
		BedrockRoutes:        pc.ModelLimit.proxyRoutes(),
		GatewayIdentity:      pc.GatewayIdentity,
		Unattended:           pc.Unattended,
		ScrubResponses:       pc.ScrubResponses,
		CanonicalPushRepos:   pc.CanonicalPushRepos,
		PushHoldRemovals:     pc.PushHoldRemovals,
		RunInputs:            pc.RunInputs,
		Attribution:          pc.Attribution,
		Outage:               pc.Outage,
		Trace:                pc.Trace,
		PushRuleSets:         pc.PushRuleSets,
		PushRuleBase:         pc.PushRuleBase,
		ForgeHosts:           pc.ForgeHosts,
		HarnessToolRules:     pc.HarnessToolRules,
		ViaOrgRoutes:         pc.ViaOrgRoutes,
		HarnessCredentials:   pc.HarnessCredentials,
		MCPServers:           pc.MCPServers,
		ExtraRoutes:          pc.ExtraRoutes,
		MCPBindings:          pc.MCPBindings,
		MCPApproveEach:       pc.MCPApproveEach,
		ActivityIgnoreHosts:  pc.ActivityIgnoreHosts,
		VM:                   pc.VM,
		GuestSensorToken:     pc.GuestSensorToken,
		GuestSensorProxyKey:  pc.GuestSensorProxyKey,
		PortRule:             pc.PortRule,
		EgressCandidate:      pc.EgressCandidate,
		NoNetwork:            pc.NoNetwork,
		TLSPostQuantum:       pc.TLSPostQuantum,
		ReserveMustRecord:    pc.ReserveMustRecord,
	}
	if pc.DesktopSignins {
		cfg.SigninListen = ":" + strconv.Itoa(SigninListenPort)
	}
	return cfg
}

// ProxySettingsOf is the part of a ProxyConfig that a stored proxy.Config still says: every field a run proxy
// setting gates (runnerwire.ProxySettingsSet, LocalModelRelayNeeded). A revive reads its runner's caps against it,
// as a create reads them against the spec, so the two checks cannot differ. Fields no setting gates are left zero.
func ProxySettingsOf(c proxy.Config) ProxyConfig {
	var inj []InjectionGrant
	for _, ic := range c.Injection { // for injection_path_prefixes
		inj = append(inj, InjectionGrant{GrantID: ic.GrantID, Rule: ic.InjectionRule})
	}
	return ProxyConfig{
		Injection:           inj,
		Policy:              c.Policy,
		AWSSigV4:            c.AWSSigV4,
		ScrubResponses:      c.ScrubResponses,
		VM:                  c.VM,
		PortRule:            c.PortRule,
		GuestSensorToken:    c.GuestSensorToken,
		GuestSensorProxyKey: c.GuestSensorProxyKey,
		EgressCandidate:     c.EgressCandidate,
		LocalModels:         c.LocalModels,
		KubeAPI:             c.KubeAPI,
		CanonicalPushRepos:  c.CanonicalPushRepos,
		GatewayIdentity:     c.GatewayIdentity,
		GitPushWithheld:     c.GitPushWithheld,
		GitReadRefs:         c.GitReadRefs,
		ForgeHosts:          c.ForgeHosts,
		ModelLimit:          ModelLimitOf(c.AllowedModels, c.BedrockRoutes),
		ModelBudget:         c.ModelBudget,
		MCPApproveEach:      c.MCPApproveEach,
		MCPServers:          c.MCPServers,
		LLMHeaders:          c.LLMHeaders,
		LLMSecretHeaders:    c.LLMSecretHeaders,
		ProviderModels:      c.ProviderModels,
		InferencePaths:      c.InferencePaths,
		ProviderDeployments: ProviderDeploymentsOf(c.ProviderDeployments),
		ProviderNames:       c.ProviderNames,
		AliasOrigins:        c.AliasOrigins,
		NoNetwork:           c.NoNetwork,
		TLSPostQuantum:      c.TLSPostQuantum,
		ReserveMustRecord:   c.ReserveMustRecord,
		PushHoldRemovals:    c.PushHoldRemovals,
		RunInputs:           c.RunInputs,
		Outage:              c.Outage,
		Trace:               c.Trace,
		ADOGrant:            c.ADOGrant,
	}
}
