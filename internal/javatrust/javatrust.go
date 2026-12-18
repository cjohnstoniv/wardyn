// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package javatrust gives a sandbox's JVMs this run's CA: Encode writes the CA certificates as a PKCS #12 file of
// trusted-certificate entries (RFC 7292, encoding/asn1; no key, no MAC, no encryption), and the shell texts have the
// sandbox user's own keytool merge the JDK's default trust store into it, check it, and publish it, and Wardyn's
// shells point JAVA_TOOL_OPTIONS at it, with the run's proxy beside it (ProxyOptions). A leaf package (standard library
// only) so the VM guest agents can import it without internal/runner.
package javatrust

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode/utf16"
)

// LinuxDir is the Java state directory on a Linux sandbox or Linux VM guest: the store, its state and its lock. It is
// beside /tmp/wardyn, not in it, so a Kubernetes pod can mount its own emptyDir here (k8s javaStateVolume).
const LinuxDir = "/tmp/wardyn-java"

// StoreName is the store's file name in its directory.
const StoreName = "truststore.p12"

// trustStoreProp is the one system property Wardyn adds. Its prefix also covers ...Type, ...Password and ...Provider,
// so any of them in a user's options leaves Wardyn's option out.
const trustStoreProp = "-Djavax.net.ssl.trustStore"

var (
	oidData             = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 1}
	oidCertBag          = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 12, 10, 1, 3}
	oidX509Cert         = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 22, 1}
	oidFriendlyName     = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 20}
	oidTrustedKeyUsage  = asn1.ObjectIdentifier{2, 16, 840, 1, 113894, 746875, 1, 1}
	oidAnyExtendedUsage = asn1.ObjectIdentifier{2, 5, 29, 37, 0}
)

type contentInfo struct {
	Type    asn1.ObjectIdentifier
	Content asn1.RawValue
}

type pfx struct {
	Version  int
	AuthSafe contentInfo
}

type safeBag struct {
	ID    asn1.ObjectIdentifier
	Value asn1.RawValue
	Attrs asn1.RawValue
}

type certBag struct {
	ID    asn1.ObjectIdentifier
	Value asn1.RawValue
}

type attribute struct {
	ID     asn1.ObjectIdentifier
	Values asn1.RawValue
}

// explicit0 wraps der in a context-specific [0] EXPLICIT tag.
func explicit0(der []byte) asn1.RawValue {
	return asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, Bytes: der}
}

// setOf is a DER SET OF the given encodings, in DER's order (sorted by encoding).
func setOf(items [][]byte) asn1.RawValue {
	sorted := append([][]byte(nil), items...)
	sort.Slice(sorted, func(i, j int) bool { return string(sorted[i]) < string(sorted[j]) })
	var b []byte
	for _, it := range sorted {
		b = append(b, it...)
	}
	return asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSet, IsCompound: true, Bytes: b}
}

// dataContent is a ContentInfo{id-data, [0] EXPLICIT OCTET STRING(payload)}.
func dataContent(payload []byte) (contentInfo, error) {
	oct, err := asn1.Marshal(payload)
	if err != nil {
		return contentInfo{}, err
	}
	return contentInfo{Type: oidData, Content: explicit0(oct)}, nil
}

func bmpString(s string) asn1.RawValue {
	u := utf16.Encode([]rune(s))
	b := make([]byte, 0, 2*len(u))
	for _, c := range u {
		b = append(b, byte(c>>8), byte(c))
	}
	return asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagBMPString, Bytes: b}
}

func attr(id asn1.ObjectIdentifier, value any) ([]byte, error) {
	vb, err := asn1.Marshal(value)
	if err != nil {
		return nil, err
	}
	return asn1.Marshal(attribute{ID: id, Values: setOf([][]byte{vb})})
}

// Encode writes certs as a PKCS #12 (RFC 7292) of trusted-certificate entries: PFX version 3, no macData, one
// certBag per certificate in order, each with a friendlyName "wardyn-ca-<i>" (lower case: keytool lowercases aliases)
// and the JDK's trusted-key-usage attribute (anyExtendedKeyUsage), which is what makes the JDK's PKCS12KeyStore treat
// the bag as a trusted entry. It holds no key and encrypts nothing. The same certificates give the same bytes.
func Encode(certs []*x509.Certificate) ([]byte, error) {
	if len(certs) == 0 {
		return nil, errors.New("javatrust: no certificates")
	}
	var bags []byte
	for i, c := range certs {
		oct, err := asn1.Marshal(c.Raw)
		if err != nil {
			return nil, err
		}
		cb, err := asn1.Marshal(certBag{ID: oidX509Cert, Value: explicit0(oct)})
		if err != nil {
			return nil, err
		}
		fn, err := attr(oidFriendlyName, bmpString(fmt.Sprintf("wardyn-ca-%d", i)))
		if err != nil {
			return nil, err
		}
		tku, err := attr(oidTrustedKeyUsage, oidAnyExtendedUsage)
		if err != nil {
			return nil, err
		}
		sb, err := asn1.Marshal(safeBag{ID: oidCertBag, Value: explicit0(cb), Attrs: setOf([][]byte{fn, tku})})
		if err != nil {
			return nil, err
		}
		bags = append(bags, sb...)
	}
	safeContents, err := asn1.Marshal(asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSequence, IsCompound: true, Bytes: bags})
	if err != nil {
		return nil, err
	}
	inner, err := dataContent(safeContents)
	if err != nil {
		return nil, err
	}
	innerDER, err := asn1.Marshal(inner)
	if err != nil {
		return nil, err
	}
	authSafe, err := asn1.Marshal(asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSequence, IsCompound: true, Bytes: innerDER})
	if err != nil {
		return nil, err
	}
	outer, err := dataContent(authSafe)
	if err != nil {
		return nil, err
	}
	return asn1.Marshal(pfx{Version: 3, AuthSafe: outer})
}

// Fingerprints is the SHA-256 of each certificate's DER, upper-case hex in colon-separated pairs (keytool's SHA256:
// form), joined by single spaces, in Encode's order. The builder checks each against the merged store.
func Fingerprints(certs []*x509.Certificate) string {
	out := make([]string, 0, len(certs))
	for _, c := range certs {
		sum := sha256.Sum256(c.Raw)
		parts := make([]string, len(sum))
		for i, b := range sum {
			parts[i] = fmt.Sprintf("%02X", b)
		}
		out = append(out, strings.Join(parts, ":"))
	}
	return strings.Join(out, " ")
}

// Option is the one JVM option Wardyn adds: exactly -Djavax.net.ssl.trustStore=<path>. Callers pass only Wardyn's
// fixed paths, which hold no whitespace or quote. No type or password is added, so a user's own trust store, named
// anywhere, replaces Wardyn's whole with nothing of Wardyn's left paired to it.
func Option(path string) string { return trustStoreProp + "=" + path }

// proxyProps are the prefixes of the proxy properties ProxyOptions sets. Any of them in a user's options leaves all of
// Wardyn's proxy properties out, the trust store still added.
var proxyProps = []string{"-Dhttp.proxy", "-Dhttps.proxy", "-Dhttp.nonProxyHosts"}

// ProxyOptions is the JVM proxy properties that send a JVM's HTTP and HTTPS through the run's proxy at proxyURL
// (http://host:port, the port 3128 when left out), with loopback and the proxy left direct. A JVM ignores HTTPS_PROXY.
// MAVEN_OPTS and GRADLE_OPTS carry the same string, and so does JAVA_TOOL_OPTIONS beside the trust store, which reaches
// the JVMs Maven and Gradle fork. It is "" unless the host is letters, digits and . _ - or a bracketed IPv6 literal
// (hex digits, : and ., kept in its brackets, which the JVM reads as the address), and the port is digits: the options
// are split on spaces, and ShExport parses the URL the same way.
func ProxyOptions(proxyURL string) string {
	host, port, ok := ProxyHostPort(proxyURL)
	if !ok {
		return ""
	}
	return fmt.Sprintf("-Dhttp.proxyHost=%s -Dhttp.proxyPort=%s -Dhttps.proxyHost=%s -Dhttps.proxyPort=%s "+
		"-Dhttp.nonProxyHosts=%s", host, port, host, port, NonProxyHostsFor(host))
}

// NonProxyHostsFor is the hosts ProxyOptions leaves direct for a proxy at host: loopback and the proxy itself, in the
// JVM's | form, which Maven's settings.xml reads too. The proxy is named by its own host, not by the default
// sidecar name, as NO_PROXY is (noProxyFor in internal/api); shProxy and the shell copies of it build the same list.
func NonProxyHostsFor(host string) string { return "localhost|127.0.0.1|::1|" + host }

// ProxyHostPort is the host and port ProxyOptions names for proxyURL, and ok=false where ProxyOptions is "".
func ProxyHostPort(proxyURL string) (host, port string, ok bool) {
	s := strings.TrimSpace(proxyURL)
	s = strings.TrimPrefix(strings.TrimPrefix(s, "https://"), "http://")
	s = strings.TrimRight(s, "/")
	host, port = s, "3128"
	bracket := strings.HasPrefix(s, "[")
	if i := strings.LastIndex(s, ":"); i >= 0 && (!bracket || !strings.HasSuffix(s, "]") && strings.Contains(s, "]:")) {
		host, port = s[:i], s[i+1:]
	}
	hostOK := allIn(host, "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ._-")
	if len(host) >= 2 && strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		inner := host[1 : len(host)-1]
		hostOK = strings.Contains(inner, ":") && allIn(inner, "0123456789abcdefABCDEF:.")
	}
	if !hostOK || !allIn(port, "0123456789") {
		return "", "", false
	}
	return host, port, true
}

// allIn reports whether s is not empty and every byte of it is in set.
func allIn(s, set string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !strings.ContainsRune(set, rune(s[i])) {
			return false
		}
	}
	return true
}

// Merge is the guests' Go form of ShExport's rule, over the guest's effective env (env, then secretEnv, which wins).
// It returns the JAVA_TOOL_OPTIONS value with Option(path) appended, then ProxyOptions of env's WARDYN_PROXY_URL
// unless one of the three options names a proxy property, and ok=true, or "", false when Wardyn must
// leave the env alone: any of JAVA_TOOL_OPTIONS, JDK_JAVA_OPTIONS or _JAVA_OPTIONS comes from a secret (never read,
// rewritten, logged or handed on), or any of the three in env names a trust store (-Djavax.net.ssl.trustStore
// anywhere, which also covers ...Type, ...Password and ...Provider). The existing value is kept byte for byte.
func Merge(env, secretEnv map[string]string, path string) (value string, ok bool) {
	opts := []string{"JAVA_TOOL_OPTIONS", "JDK_JAVA_OPTIONS", "_JAVA_OPTIONS"}
	for _, k := range opts {
		if _, in := secretEnv[k]; in {
			return "", false
		}
	}
	for _, k := range opts {
		if strings.Contains(env[k], trustStoreProp) {
			return "", false
		}
	}
	add := Option(path)
	if proxy := ProxyOptions(env["WARDYN_PROXY_URL"]); proxy != "" && !slices.ContainsFunc(opts, func(k string) bool {
		return slices.ContainsFunc(proxyProps, func(p string) bool { return strings.Contains(env[k], p) })
	}) {
		add += " " + proxy
	}
	cur := env["JAVA_TOOL_OPTIONS"]
	if cur == "" {
		return add, true
	}
	return cur + " " + add, true
}

// bq is a backtick, for command substitution in the shell texts below: they may hold neither "$(" nor "$$"
// (runner.AgentIdleScript is a pod Command, which Kubernetes rewrites, and bring-back compares it byte for byte).
const bq = "`"

// The shell texts are POSIX sh, run as whoever runs the shell: the container's user, or the agent user on a VM
// guest. They read WARDYN_MITM_CA_P12 (the bundle identity), WARDYN_MITM_CA_SHA256, WARDYN_RUN_ID and
// WARDYN_JAVA_BOOT, and the caller sets j, the Java state directory ("$d-java": LinuxDir, or MacJavaDir/java on a
// macOS guest). Everything Java writes is in $j: the store, $j/state (one line, "<status> <id> <bundle>", status
// pending, ok, failed or none), the lock and the staging directories. The 15-second bound is 75 steps of 0.2 s.

// ShIdent sets wid to this start's identity, "<run id>.<start>", or to "" for a malformed start value. The start is
// WARDYN_JAVA_BOOT (a fresh random nonce a VM guest hands its builder at every Init) or, in a container, the constant
// c: a container's $j is empty at every start, so it needs none. Only lower-case hex passes, so wid is safe in a path.
// It uses no positional parameter and ends with status 0.
const ShIdent = `wid="${WARDYN_JAVA_BOOT:-c}"
case "$wid" in ""|*[!0-9a-f]*) wid="";; esac
if [ -n "$wid" ]; then wid="${WARDYN_RUN_ID:-norun}.$wid"; fi
`

// ShPrepare runs on every start, with or without a CA, before the CA block writes anything. It verifies $j (not a
// link, a directory, owned by the user running the shell or, on Kubernetes, the pod's own emptyDir marked
// WARDYN_JAVA_VOLUME=1), takes this start's lock (jown=1 for the one process whose create of $j/.lock.$id wins), and
// only then removes Wardyn's own names from $j: state, .state, truststore.p12, other .lock.*, and .build.* staging by
// wardyn_rmstage.
// The lock is a file the shell creates under set -C, an exclusive open by the shell itself: a mkdir lock was not
// exclusive where mkdir reports success when the directory already exists, and then two builders both owned a start.
// Older images take the lock with mkdir, so on a shared $j either form refuses the other for the same id (set -C
// opens no directory, mkdir creates nothing over a file), and the stale-lock sweep removes both forms. An older
// image's sweep removes only directories and leaves a newer file lock of another start; every start has a fresh id
// or, in a container, an empty $j, so that file blocks nothing.
// A shell with no set -C fails the claim and takes no lock. The claim is the one open that follows a link: set -C
// refuses an existing regular file, a directory or a dangling link, but opens a link to a device (one to /dev/null is
// then claimed) and blocks on a FIFO. Only the sandbox's own user can plant either at $j/.lock.$id, and a container's
// $j is fresh at each start.
// It never lists or removes anything it did not name: no wildcard over $j, no recursive removal, and apart from that
// claim no link followed.
// WARDYN_JAVA_NOSTATE (set by the Docker driver when $j may be a mount or image volume that outlives a start) makes it
// touch nothing at $j: no lock, no read, no write, no removal.
// $j is created only when a CA is present, the start identity is well formed, and nothing, not even a dangling link,
// is at the path.
const ShPrepare = `jown=""; jok=""
` + ShIdent + `id="$wid"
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
elif [ -n "$jok" ] && ( set -C && : > "$j/.lock.$id" ) 2>/dev/null; then
  jown=1
  rm -f "$j/state" "$j/.state" "$j/truststore.p12" 2>/dev/null
  for o in "$j"/.lock.*; do
    if [ "$o" = "$j/.lock.$id" ]; then continue; fi
    if [ -L "$o" ] || [ -f "$o" ]; then rm -f "$o" 2>/dev/null || true; elif [ -d "$o" ]; then rmdir "$o" 2>/dev/null || true; fi
  done
  for o in "$j"/.build.*; do wardyn_rmstage "$o"; done
  if [ -n "${WARDYN_MITM_CA_P12:-}" ]; then
    { printf 'pending %s %s\n' "$id" "$WARDYN_MITM_CA_P12" > "$j/.state"; } 2>/dev/null && mv -f "$j/.state" "$j/state" 2>/dev/null
  fi
fi
`

// ShBuild runs after ca-bundle.pem, and only in the owner (jown=1). It merges the JDK's effective default trust
// (jssecacerts, else cacerts, copied whole) into a copy of the run's CA store with the image's own keytool, checks the
// result, and publishes $j/truststore.p12; the status lands in $j/state. wardyn_kt bounds each keytool call at 15 s
// and reaps it. The result is declined (failed, no store) if keytool does not write a password-less store, if any
// entry is a key, or if the result lacks a run CA or a source certificate, each compared by SHA-256 fingerprint field
// (wardyn_fpset, wardyn_fps). With no keytool the state is none. Messages are fixed text and name no option value.
const ShBuild = `wardyn_kt() {
  o="$1"; shift
  ( unset JAVA_TOOL_OPTIONS JDK_JAVA_OPTIONS _JAVA_OPTIONS CLASSPATH; exec "$k" "$@" ) > "$o" 2>&1 < /dev/null &
  p=$!; i=0
  while kill -0 "$p" 2>/dev/null; do
    if [ "$i" -ge 75 ]; then kill -9 "$p" 2>/dev/null; break; fi
    if sleep 0.2 2>/dev/null; then i=` + bq + `expr "$i" + 1` + bq + `; else sleep 1; i=` + bq + `expr "$i" + 5` + bq + `; fi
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
    [ -n "$k" ] || k=` + bq + `command -v keytool 2>/dev/null` + bq + ` || k=""
  fi
  st=none
  if [ -n "$k" ] && [ -x "$k" ]; then
    st=failed
    h=` + bq + `readlink -f "$k" 2>/dev/null` + bq + ` || h="$k"; h="${h%/bin/keytool}"; if [ -d "$h/jre/lib/security" ]; then h="$h/jre"; fi
    src=""; for f in "$h/lib/security/jssecacerts" "$h/lib/security/cacerts"; do if [ -f "$f" ]; then src="$f"; break; fi; done
    s=` + bq + `mktemp -d "$j/.build.XXXXXX" 2>/dev/null` + bq + ` || s=""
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
`

// shProxy sets wardyn_jx to " " and ProxyOptions of WARDYN_PROXY_URL, parsed as ProxyOptions parses it, or to "" when
// that is "" or one of the three options already names a proxy property (proxyProps).
const shProxy = `        wardyn_jx=""
        case " ${JAVA_TOOL_OPTIONS:-} ${JDK_JAVA_OPTIONS:-} ${_JAVA_OPTIONS:-} " in
        *-Dhttp.proxy*|*-Dhttps.proxy*|*-Dhttp.nonProxyHosts*) ;;
        *)
          wardyn_jp="${WARDYN_PROXY_URL:-}"; wardyn_jp="${wardyn_jp#https://}"; wardyn_jp="${wardyn_jp#http://}"
          while [ "${wardyn_jp%/}" != "$wardyn_jp" ]; do wardyn_jp="${wardyn_jp%/}"; done
          wardyn_jh="$wardyn_jp"; wardyn_jq=3128
          case "$wardyn_jp" in
          \[*\]) ;;
          \[*\]:*) wardyn_jh="${wardyn_jp%:*}"; wardyn_jq="${wardyn_jp##*:}";;
          \[*) ;;
          *:*) wardyn_jh="${wardyn_jp%:*}"; wardyn_jq="${wardyn_jp##*:}";;
          esac
          case "$wardyn_jh" in
          \[*\])
            wardyn_jz="${wardyn_jh#?}"; wardyn_jz="${wardyn_jz%?}"
            case "$wardyn_jz" in *:*) ;; *) wardyn_jq="";; esac
            case "$wardyn_jz" in *[!0-9A-Fa-f:.]*) wardyn_jq="";; esac;;
          ""|*[!0-9A-Za-z._-]*) wardyn_jq="";;
          esac
          case "$wardyn_jq" in
          ""|*[!0-9]*) ;;
          *) wardyn_jx=" -Dhttp.proxyHost=$wardyn_jh -Dhttp.proxyPort=$wardyn_jq -Dhttps.proxyHost=$wardyn_jh -Dhttps.proxyPort=$wardyn_jq -Dhttp.nonProxyHosts=localhost|127.0.0.1|::1|$wardyn_jh";;
          esac;;
        esac
`

// ShExport is the exporter every Wardyn shell runs (runner.ExecJavaTrust, install_mitm_ca after its build, and
// attach-bashrc.sh). It adds -Djavax.net.ssl.trustStore=<LinuxDir>/truststore.p12 to JAVA_TOOL_OPTIONS only when this
// run's build for this start reported ok, with the run's proxy beside it (shProxy), and leaves everything alone when
// JAVA_TOOL_OPTIONS, JDK_JAVA_OPTIONS or _JAVA_OPTIONS already names a trust store (Merge's rule). When the runner
// advertises an idle builder (WARDYN_JAVA_IDLE=script, or agent-run with an image whose agent-run and lib build), it
// first waits, bounded at 15 s from its own start, for the state to be final for this start: no $j, no lock, no state
// and pending all mean not yet. It reads only a verified $j (not a link, a directory this user owns or the k8s volume),
// and never names a link at state or truststore.p12. Every read of the state is a regular file, at most the longest
// record this start can write (the identity and bundle it holds plus 16 bytes), and under timeout (else a non-blocking
// dd) for at most 2 s and what is left of the same 15 s. With no bounded reader, a longer record, a reader that fails
// or times out, no time left, or no way to tell the time (date unusable, or the clock gone backwards) it reads nothing,
// so the state counts as not ready. The notice names no option value.
const ShExport = `if [ -n "${WARDYN_MITM_CA_P12:-}" ] && [ -z "${WARDYN_JAVA_NOSTATE:-}" ]; then
  case " ${JAVA_TOOL_OPTIONS:-} ${JDK_JAVA_OPTIONS:-} ${_JAVA_OPTIONS:-} " in
  *-Djavax.net.ssl.trustStore*) ;;
  *)
    wardyn_jok() { [ ! -L "$1" ] && [ -d "$1" ] && { [ -O "$1" ] || [ "${WARDYN_JAVA_VOLUME:-}" = 1 ]; }; }
    wardyn_jrem() {
      wardyn_jn=` + bq + `date +%s 2>/dev/null` + bq + ` || wardyn_jn=""
      case "$wardyn_jn" in ""|*[!0-9]*) echo 0; return 0;; esac
      case "${wardyn_jt0:-}" in ""|*[!0-9]*) echo 0; return 0;; esac
      wardyn_jn=` + bq + `expr "$wardyn_jn" - "$wardyn_jt0" 2>/dev/null` + bq + ` || true
      case "$wardyn_jn" in ""|*[!0-9]*) echo 0; return 0;; esac
      wardyn_jn=` + bq + `expr 15 - "$wardyn_jn" 2>/dev/null` + bq + ` || true
      case "$wardyn_jn" in ""|0|*[!0-9]*) echo 0;; 1) echo 1;; *) echo 2;; esac
      return 0
    }
    wardyn_jrd() {
      if [ -f "$1" ] && [ ! -L "$1" ]; then
        wardyn_jl=` + bq + `expr ${#wardyn_jid} + ${#WARDYN_MITM_CA_P12} + 17` + bq + ` || wardyn_jl=0
        wardyn_jr=` + bq + `wardyn_jrem` + bq + `
        wardyn_jv=""
        if [ "$wardyn_jr" != 0 ]; then
          if command -v timeout >/dev/null 2>&1; then wardyn_jv=` + bq + `timeout "$wardyn_jr" head -c "$wardyn_jl" "$1" 2>/dev/null; printf '@%s' "$?"` + bq + `
          elif dd if=/dev/null of=/dev/null iflag=nonblock 2>/dev/null; then wardyn_jv=` + bq + `dd if="$1" iflag=nonblock bs="$wardyn_jl" count=1 2>/dev/null; printf '@%s' "$?"` + bq + `
          fi
        fi
        case "$wardyn_jv" in
        *@0) wardyn_jv="${wardyn_jv%@0}"; if [ "${#wardyn_jv}" -lt "$wardyn_jl" ]; then printf '%s' "$wardyn_jv"; fi;;
        esac
      fi
      return 0
    }
` + ShIdent + `    wardyn_jid="$wid"; wardyn_jw=0; wardyn_jb=""
    wardyn_jt0=` + bq + `date +%s 2>/dev/null` + bq + ` || wardyn_jt0=""
    case "${WARDYN_JAVA_IDLE:-}" in
    script) wardyn_jb=1;;
    agent-run)
      wardyn_ar=` + bq + `command -v agent-run 2>/dev/null` + bq + ` || wardyn_ar=""
      if [ -n "$wardyn_ar" ] && grep -q 'WARDYN_JAVA_BUILDER=1' "$wardyn_ar" 2>/dev/null \
        && grep -q 'WARDYN_JAVA_BUILDER' /usr/local/bin/agent-run-lib.sh 2>/dev/null; then wardyn_jb=1; fi;;
    esac
    if [ -z "$wardyn_jid" ]; then wardyn_jb=""; fi
    while [ -n "$wardyn_jb" ] && [ "$wardyn_jw" -lt 75 ] && [ "` + bq + `wardyn_jrem` + bq + `" != 0 ]; do
      if { [ -L /tmp/wardyn-java ] || [ -e /tmp/wardyn-java ]; } && ! wardyn_jok /tmp/wardyn-java; then break; fi
      case "` + bq + `wardyn_jrd /tmp/wardyn-java/state` + bq + `" in
      "ok $wardyn_jid "*|"failed $wardyn_jid "*|"none $wardyn_jid "*) break;;
      esac
      if sleep 0.2 2>/dev/null; then wardyn_jw=` + bq + `expr "$wardyn_jw" + 1` + bq + `; else sleep 1; wardyn_jw=` + bq + `expr "$wardyn_jw" + 5` + bq + `; fi
    done
    wardyn_js=""
    if wardyn_jok /tmp/wardyn-java && [ ! -L /tmp/wardyn-java/state ] && [ ! -L /tmp/wardyn-java/truststore.p12 ]; then
      wardyn_js="` + bq + `wardyn_jrd /tmp/wardyn-java/state` + bq + `"
    elif [ -L /tmp/wardyn-java ] || [ -e /tmp/wardyn-java ]; then wardyn_jb=""
    fi
    case "$wardyn_js" in
    "ok $wardyn_jid $WARDYN_MITM_CA_P12")
      if [ -f /tmp/wardyn-java/truststore.p12 ] && [ ! -L /tmp/wardyn-java/truststore.p12 ] && [ -r /tmp/wardyn-java/truststore.p12 ]; then
` + shProxy + `        JAVA_TOOL_OPTIONS="${JAVA_TOOL_OPTIONS:+$JAVA_TOOL_OPTIONS }-Djavax.net.ssl.trustStore=/tmp/wardyn-java/truststore.p12$wardyn_jx"; export JAVA_TOOL_OPTIONS
      elif [ -n "$wardyn_jb" ]; then
        echo "wardyn: the Java trust store was not ready; JVM clients in this command trust only the JDK's own roots" >&2
      fi;;
    "ok $wardyn_jid "*|"failed $wardyn_jid "*|"none $wardyn_jid "*) ;;
    *) if [ -n "$wardyn_jb" ]; then echo "wardyn: the Java trust store was not ready; JVM clients in this command trust only the JDK's own roots" >&2; fi;;
    esac;;
  esac
fi
`
