// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/hostrules"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// proxyProbeTargets are the endpoints a connectivity probe tries, in order, each paired with a substring its REAL response
// is known to contain. Two properties matter. Availability: a false "no internet" now GATES setup, so these must not be hosts
// an enterprise plausibly blocks (api.github.com was a bad pick); they are the Windows (NCSI) and Firefox network-detection
// endpoints, about as close to unblockable as the public internet offers. CONTENT: a corporate block page is a 200 with
// HTML, so an exit-code-only probe reports "reached" while egress is blocked; matching the known payload is how
// captive-portal detection works, and why these endpoints publish a fixed body.
var proxyProbeTargets = []struct{ url, want string }{
	{"https://www.msftconnecttest.com/connecttest.txt", "Microsoft Connect Test"},
	{"https://detectportal.firefox.com/success.txt", "success"},
}

// proxyProbeHosts is proxyProbeTargets' host set, for the probe run's egress
// allowlist. Derived, never hand-listed -- a target added above without its
// host allowed would fail as "DNS resolution failed" and read as a real
// network fault.
var proxyProbeHosts = func() []string {
	hosts := make([]string, 0, len(proxyProbeTargets))
	for _, t := range proxyProbeTargets {
		if h := hostrules.HostOf(t.url); h != "" {
			hosts = append(hosts, h)
		}
	}
	return hosts
}()

// stripURLScheme is display-only compaction for detail messages -- the mock's
// endpoint spelling ("www.msftconnecttest.com/connecttest.txt") drops the
// scheme but keeps the path, because a payload claim is about the full
// endpoint, not just its host.
func stripURLScheme(u string) string {
	if _, after, ok := strings.Cut(u, "://"); ok {
		return after
	}
	return u
}

// proxyProbeEndpointsLabel names every builtin target, scheme-stripped and
// "and"-joined, for the detail messages that make a PAYLOAD claim (reached /
// intercepted). Connection-level failures use the host-only join instead --
// a refused connection is a host-level fact, the path never got a say.
var proxyProbeEndpointsLabel = func() string {
	parts := make([]string, 0, len(proxyProbeTargets))
	for _, t := range proxyProbeTargets {
		parts = append(parts, stripURLScheme(t.url))
	}
	return strings.Join(parts, " and ")
}()

// siteConfigProbeWaitTimeout bounds how long a handler waits for the throwaway probe run to reach a terminal state before
// reclaiming it. A healthy path finishes in ~20s, but the budget must cover the run's WORST case: task (2 targets x 15s
// --max-time = 30s) + startup (~2s) + the recorder's upload tail (uploadClientTimeout, cmd/wardyn-rec/main.go, 20s) + margin
// = 90s. A run.exec success does not mean the RUN is done: see runSiteConfigProbe's timeout branch, which separates a timeout
// after the task started (`timed_out`) from one where the sandbox never got that far (`not_run`). A var, not a const, so
// tests can shrink it instead of waiting 90 real seconds.
var siteConfigProbeWaitTimeout = 90 * time.Second

// proxyProbeScript walks proxyProbeTargets through the sandbox's normal egress path (HTTP_PROXY/HTTPS_PROXY already point at
// wardyn-proxy, which chains to the operator's upstream; see resolveRunUpstreamProxy in runs_dispatch.go) and succeeds on
// the FIRST target that returns its own known payload. Three outcomes, deliberately distinguished:
//   - a target answers with its expected body -> exit 0, genuinely reached.
//   - every target fails at the connection level -> propagate the last curl exit code, so curlExitDetail can name the cause.
//   - something ANSWERED with the wrong body -> exit the intercepted sentinel (a block page is a well-formed 200).
//
// The URL/expectation pairs are compiled-in constants, never operator input, so they are interpolated into the script
// directly (see buildProxyProbeScript); nothing a caller controls reaches this shell.
var proxyProbeScript = buildProxyProbeScript()

func buildProxyProbeScript() string {
	var b strings.Builder
	b.WriteString("answered=0\nlast=0\n")
	for _, t := range proxyProbeTargets {
		fmt.Fprintf(&b, `out=$(curl -sS --connect-timeout 5 --max-time 15 %q 2>/dev/null)
rc=$?
if [ "$rc" -eq 0 ]; then
  answered=1
  case "$out" in *%q*) exit 0 ;; esac
else
  last=$rc
fi
`, t.url, t.want)
	}
	fmt.Fprintf(&b, "[ \"$answered\" -eq 1 ] && exit %d\nexit \"$last\"\n", proxyProbeInterceptedCode)
	return b.String()
}

// redirectProbeScript runs the TWO-probe check a redirect needs inside ONE sandbox, so both probes see the SAME confinement
// class's egress. Probe 1 fetches To through the proxied path and propagates curl's own exit code on failure (`|| exit $?`);
// it keeps -f because without it wardyn-proxy's policy deny (a well-formed 403) is a curl SUCCESS scored as "To reached".
// Probe 2 dials From directly (--noproxy '*') to test whether the class's OWN network setup blocks the public host. It drops
// -f and reads %{http_code}, the curl code and %{num_connects} from one -w, because "did the fetch succeed" is not "did the
// public host answer". Bypass (exit redirectProbeBypassCode, 250) is: any HTTP answer with exit 0, curl 35/52/56/60 (reachable
// only after connect() succeeded), or any non-zero num_connects (curl 28 is ambiguous: a never-completed connect vs an expiry
// AFTER connect). 6, 7 and a 28 that connected to nothing mean enforced: exit 0. A curl that never dialed (empty num_connects,
// or rc 1/3 from a From like `example.com/a b`) exits redirectProbeInconclusiveCode (252), checked AFTER the bypass arms.
// A literal-IP To has a certificate scoped to From's hostname, so WARDYN_PROBE_TO_CONNECT makes probe 1 request From's URL
// with --connect-to (what the data path does); empty leaves probe 1 unchanged. Budgets are shell defaults (${VAR:-N}) so a
// test can shrink WARDYN_PROBE_CONNECT_TIMEOUT/WARDYN_PROBE_MAX_TIME; 251 stays the proxy probe's (proxyProbeInterceptedCode).
const redirectProbeScript = `ct=${WARDYN_PROBE_CONNECT_TIMEOUT:-5}
mt=${WARDYN_PROBE_MAX_TIME:-15}
to() { curl -sS -f -o /dev/null --connect-timeout "$ct" --max-time "$mt" "$@"; }
if [ -n "$WARDYN_PROBE_TO_CONNECT" ]; then
  to --connect-to "$WARDYN_PROBE_TO_CONNECT" "$WARDYN_PROBE_TO_URL" || exit $?
else
  to "$WARDYN_PROBE_TO_URL" || exit $?
fi
out=$(curl -sS -o /dev/null -w '%{http_code} %{num_connects}' --connect-timeout "$ct" --max-time "$mt" --noproxy '*' "$WARDYN_PROBE_FROM_URL")
rc=$?
code=${out%% *}
conns=${out##* }
[ "$rc" -eq 0 ] && [ "$code" != "000" ] && exit 250
case "$rc" in 35|52|56|60) exit 250 ;; esac
[ -n "$conns" ] && [ "$conns" != "0" ] && exit 250
[ -z "$conns" ] && exit 252
case "$rc" in 1|3) exit 252 ;; esac
exit 0`

// redirectProbeTo decides HOW probe 1 dials this redirect: the URL to request and the optional --connect-to swap (see
// redirectProbeScript). A hostname To requests To's own URL with no swap. A LITERAL-IP To is dialed at that address while
// presenting From's hostname, the shape a private endpoint has and the data path dials. The swap is skipped when From has no
// host, and PORT1 is read off the URL curl will actually request (not assumed 443): --connect-to only fires when PORT1
// matches, and a mismatch would silently dial the public host and report a false "blocked".
//
// The requested URL borrows From's authority, NEVER its scheme. --connect-to decides the CONNECTION; the URL still decides
// which protocol curl speaks inside it, so From's whole URL would speak cleartext into the mirror's TLS port or TLS into a
// plain-http mirror, a verdict from a conversation the mirror could never have. The scheme comes from To (which redirectPort's
// port belongs to); only host, port and path come from From.
func redirectProbeTo(red types.EgressRedirect, toHost, fromHost string) (toURL, connectTo string) {
	toURL = probeTargetURL(red.To)
	if fromHost == "" || net.ParseIP(toHost) == nil {
		return toURL, ""
	}
	to, terr := url.Parse(toURL)
	u, err := url.Parse(probeTargetURL(red.From))
	if terr != nil || err != nil || u.Hostname() == "" {
		return toURL, ""
	}
	u.Scheme = to.Scheme
	fromPort := u.Port()
	if fromPort == "" {
		// The default port of the scheme curl will REQUEST -- To's, now that the
		// URL carries it -- because that is the PORT1 --connect-to matches on.
		fromPort = "443"
		if u.Scheme == "http" {
			fromPort = "80"
		}
	}
	return u.String(), fmt.Sprintf("%s:%s:%s:%d", u.Hostname(), fromPort, toHost, redirectPort(red.To))
}

// curlExitDetail maps curl's own stable, documented exit codes to a SPECIFIC,
// real cause -- never a generic "probe failed" string. Only the codes a
// network-reachability probe can plausibly hit are named; any other code
// still reports the real number curl returned rather than inventing a label.
var curlExitDetail = map[int]string{
	6:  "DNS resolution failed",
	7:  "connection refused (or the host is unreachable)",
	22: "the endpoint answered with an HTTP error (4xx/5xx) -- a mirror's own 401/500, or wardyn-proxy's policy deny of a plain-http target; check the mirror directly if the cause matters",
	28: "connection timed out",
	35: "TLS handshake failed",
	52: "empty reply from the server",
	56: "the connection was reset, or wardyn-proxy (or the proxy it chains to) refused the HTTPS tunnel with an HTTP 4xx at CONNECT -- the usual cause is a policy deny, such as a private address with no internal_hosts entry or a host the governance ceiling denies",
	60: "TLS certificate verification failed — the host answered, but this client does not trust the CA that signed its certificate; on a TLS-intercepting corporate network point WARDYN_TRUSTED_CA_FILE at the middlebox CA bundle",
}

// curlFailureDetail reports the REAL, specific reason a probe curl failed.
func curlFailureDetail(exitCode int) string {
	if d, ok := curlExitDetail[exitCode]; ok {
		return d
	}
	return fmt.Sprintf("curl exit code %d", exitCode)
}
