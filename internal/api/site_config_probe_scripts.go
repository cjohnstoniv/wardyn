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

// proxyProbeTargets are the endpoints a connectivity probe tries, in order,
// each paired with a substring its REAL response is known to contain.
//
// Two properties matter, and a plausible-looking pick fails both. First,
// availability: this must not be a host an enterprise plausibly blocks, because
// a false "no internet" now GATES setup. api.github.com was the original choice
// and is a bad one -- plenty of orgs block GitHub outright, and Wardyn would
// have reported their working network as broken. These two are the endpoints
// Windows (NCSI) and Firefox use for their own network detection, so blocking
// them breaks the OS's connectivity indicator -- about as close to
// structurally-unblockable as the public internet offers.
//
// Second, and easier to miss: the response CONTENT has to be checked. A
// corporate block page is a 200 with HTML in it, so an exit-code-only probe
// reports "reached" while egress is firmly blocked -- precisely backwards on
// the networks this feature exists for. Matching the known payload is how
// captive-portal detection works everywhere, and it is why these endpoints
// publish a fixed body at all.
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

// siteConfigProbeWaitTimeout bounds how long a handler waits for the
// throwaway probe run to reach a terminal state before reclaiming it. The UI
// shows seconds, not minutes, and a healthy path still finishes in ~20s — but
// the budget must cover the run's actual WORST case, not just its curls:
// task (2 targets x 15s --max-time, which bounds the connect too = 30s) + startup (~2s) + the
// recorder's upload tail (uploadClientTimeout, cmd/wardyn-rec/main.go, 20s)
// + margin = 90s. Every curl inside the probe scripts below is capped well
// under this on its own, but a run.exec success does not mean the RUN is
// done — see runSiteConfigProbe's timeout branch, which distinguishes a
// timeout after the task started (state `timed_out`) from one where the
// sandbox never got that far (`not_run`). A var (not a const) purely so
// tests can shrink it instead of taking 90 real seconds to exercise the
// timeout/reclaim path.
var siteConfigProbeWaitTimeout = 90 * time.Second

// proxyProbeScript walks proxyProbeTargets through the sandbox's normal egress
// path (HTTP_PROXY/HTTPS_PROXY already point at wardyn-proxy, which chains to
// the operator's configured upstream automatically -- see
// resolveRunUpstreamProxy in runs_dispatch.go) and succeeds on the FIRST target
// that returns its own known payload.
//
// Three outcomes, deliberately distinguished:
//   - a target answers with its expected body  -> exit 0, genuinely reached.
//   - every target fails at the connection level -> propagate the last curl
//     exit code, so curlExitDetail can name the real cause (DNS/refused/TLS).
//   - something ANSWERED but with the wrong body -> exit the intercepted
//     sentinel. This is the case an exit-code-only probe gets backwards: a
//     corporate block page is a perfectly well-formed 200.
//
// The URL/expectation pairs are compiled-in constants, never operator input, so
// they are interpolated into the script directly (see buildProxyProbeScript);
// nothing a caller controls reaches this shell.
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

// redirectProbeScript runs the TWO-probe check a redirect needs, inside ONE
// sandbox so both probes observe the SAME confinement class's structural
// egress:
//  1. fetch To through the normal (proxied) path. If this fails, propagate
//     curl's own exit code unchanged (`|| exit $?`) -- classified blocked. -f
//     turns an HTTP-level error response (4xx/5xx) into a failure too (curl
//     exit 22) -- without it, an HTTP error response is a curl SUCCESS
//     (connection worked, curl doesn't look at the status line), so
//     wardyn-proxy's own policy deny (a well-formed 403) scored as "To
//     reached" -- exactly backwards, and the one case this probe exists to
//     catch.
//  2. To succeeded: try From again, but with --noproxy '*' -- a DIRECT dial
//     that bypasses wardyn-proxy's policy entirely, so this tests whether the
//     confinement class's OWN network setup (not the proxy's allowlist)
//     structurally blocks the public host. Reaching it means the redirect is
//     configured but not enforced (bypass); the script exits the reserved
//     sentinel explicitly (see redirectProbeBypassCode) -- never a
//     passed-through curl code.
//  3. From could not be reached: the redirect is enforced end to end (reached).
//
// Probe 2 classifies, it does not just test for success, and that is the whole
// difference between the two questions it can be asked. "Did the fetch
// succeed?" and "did the public host answer?" are not the same question, and
// only the second one is about enforcement. -f collapsed them: it turns a 403
// into a curl failure, so a public host that ANSWERED -- proving the
// confinement class does not block it -- fell through to exit 0 and was
// reported as "correctly blocked when dialed directly". A network that is wide
// open scored as enforced, which is the one verdict an operator must never be
// handed wrongly. So probe 2 drops -f and reads two things instead:
//
//   - %{http_code} with exit 0: the host answered at the HTTP layer, whatever
//     the status. 403, 404, 500 -- all of them are answers, all of them are
//     bypass.
//   - the post-connect curl codes 35 (TLS handshake), 52 (empty reply), 56
//     (reset while receiving) and 60 (certificate verification). Each is
//     reachable ONLY after connect() succeeded against the public host, so each
//     is proof the class let the connection out; a middlebox that intercepts
//     the direct dial is still a dial that left the sandbox. Bypass.
//   - %{num_connects}, from the SAME -w. An exit code alone cannot answer the
//     only question probe 2 asks, because curl returns 28 for two opposite
//     facts: a connect() that never completed (the DROP rule's signature) AND a
//     --max-time/handshake expiry AFTER connect() succeeded. A tarpit, an
//     accept-and-hold load balancer, or a public host merely slower than the
//     budget therefore scored as "correctly blocked" -- a wide-open network
//     reported as enforced, the one verdict an operator must never be handed
//     wrongly. num_connects is 1 whenever a TCP connection was actually
//     established and 0 when none was, so ANY non-zero count is bypass whatever
//     rc says. Read, never inferred.
//
// Everything else -- 6 (DNS), 7 (refused/unreachable), a 28 that connected to
// nothing, and any other code with num_connects=0 -- is a dial that never
// reached the host, which is what enforcement looks like: exit 0, reported as
// reached.
//
// With one exception, because "no connection was made" and "curl never tried"
// are not the same fact either. A curl that fails BEFORE any dial writes no
// count to read: %{num_connects} comes back empty when curl wrote no -w output
// at all, and rc is 1 (unsupported protocol) or 3 (malformed URL) when the URL
// itself was never usable. An empty conns skipped the count arm and an rc of
// 1/3 matched no case, so both fell through to exit 0 -- a redirect that was
// never TESTED reported as enforced. validateSiteConfig accepts spellings that
// land there (`example.com/a b` -> curl 3, `000 0`), so this is a From an
// operator can save, not a theoretical shape. Both now exit
// redirectProbeInconclusiveCode, which classifyRedirectProbe reports as an
// untested redirect. The bypass arms are checked FIRST, so nothing that DID
// connect can be downgraded to inconclusive.
//
// Probe 1 has two shapes, and the second is why WARDYN_PROBE_TO_CONNECT exists.
// A private-endpoint To is a LITERAL IP whose TLS certificate is scoped to the
// PUBLIC (From) hostname -- that is the normal, correct shape of a VPC
// endpoint, not a misconfiguration. Curling the IP directly presents the IP as
// SNI and fails certificate verification (curl 60), so the probe reported a
// CORRECT configuration as broken: a false negative whose verdict actively
// discourages the one setup this feature exists for. When the caller supplies
// WARDYN_PROBE_TO_CONNECT, probe 1 instead requests the FROM url with curl's
// --connect-to, which dials the To address while keeping the From hostname for
// SNI, Host and certificate validation -- exactly what the data path does, and
// what the proxy sees is still CONNECT <to-address> (--connect-to instructs the
// proxy too), so the policy leg of the test is unchanged. Empty (a hostname
// To) leaves probe 1 byte-identical to before.
//
// All three sentinels keep their meaning: 250 is still probe 2's explicit
// bypass exit (redirectProbeBypassCode), 251 stays reserved for the proxy probe
// (proxyProbeInterceptedCode) and 252 is probe 2's "no connection fact was
// produced" exit (redirectProbeInconclusiveCode); probe 1 still propagates
// curl's own code.
//
// The connect/max-time budgets are shell defaults (${VAR:-N}) so a test that
// deliberately stalls a probe (an accept-and-hold listener) can shrink
// WARDYN_PROBE_CONNECT_TIMEOUT/WARDYN_PROBE_MAX_TIME instead of waiting out the
// real 5s/15s per curl; unset, production gets the same 5/15 it always has.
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

// redirectProbeTo decides HOW probe 1 dials this redirect: the URL to request
// and the optional --connect-to swap (see redirectProbeScript).
//
// A hostname To keeps today's behavior exactly -- request To's own URL, no
// swap. A LITERAL-IP To is dialed at that address while presenting From's
// hostname, because that is the shape a private endpoint actually has and the
// shape the data path already dials. The swap needs From's own authority to be
// usable, so it is skipped when From has no host, and PORT1 is read off the URL
// curl will actually request (not assumed 443) -- --connect-to only fires when
// PORT1 matches, so a mismatched port would silently fall back to dialing the
// public host and report a false "blocked".
//
// The requested URL borrows From's authority, NEVER its scheme. --connect-to
// decides the CONNECTION; the URL still decides which application protocol curl
// speaks inside it. Built from From's whole URL, an `http://` From made the
// probe speak cleartext into the mirror's TLS port, and an `https://` From made
// it speak TLS into a plain-http mirror -- either way a protocol the STORED To
// does not serve, and a verdict about the mirror derived from a conversation the
// mirror could never have. The scheme therefore comes from To (which is also
// what redirectPort's port belongs to) and only the host, port and path come
// from From, which is all the SNI/Host/certificate half of the swap needs.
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
