// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package javatrust

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

func testCerts(t *testing.T, n int) []*x509.Certificate {
	t.Helper()
	var out []*x509.Certificate
	for i := 0; i < n; i++ {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tpl := &x509.Certificate{
			SerialNumber:          big.NewInt(int64(i + 1)),
			Subject:               pkix.Name{CommonName: fmt.Sprintf("test-ca-%d", i)},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(time.Hour),
			IsCA:                  true,
			BasicConstraintsValid: true,
			KeyUsage:              x509.KeyUsageCertSign,
		}
		der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
		if err != nil {
			t.Fatal(err)
		}
		c, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

func TestEncode_Structure(t *testing.T) {
	certs := testCerts(t, 3)
	der, err := Encode(certs)
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		Version  int
		AuthSafe struct {
			Type    asn1.ObjectIdentifier
			Content asn1.RawValue
		}
		Rest asn1.RawValue `asn1:"optional"`
	}
	if rest, err := asn1.Unmarshal(der, &p); err != nil || len(rest) != 0 {
		t.Fatalf("pfx: %v rest=%d", err, len(rest))
	}
	if p.Version != 3 || len(p.Rest.FullBytes) != 0 {
		t.Fatalf("version %d, macData %d bytes", p.Version, len(p.Rest.FullBytes))
	}
	if !p.AuthSafe.Type.Equal(oidData) || p.AuthSafe.Content.Class != asn1.ClassContextSpecific || p.AuthSafe.Content.Tag != 0 {
		t.Fatalf("authSafe is not [0] EXPLICIT id-data: %+v", p.AuthSafe.Type)
	}
	var authSafe []byte
	if _, err := asn1.Unmarshal(p.AuthSafe.Content.Bytes, &authSafe); err != nil {
		t.Fatalf("authSafe octet string: %v", err)
	}
	var infos []struct {
		Type    asn1.ObjectIdentifier
		Content asn1.RawValue
	}
	if _, err := asn1.Unmarshal(authSafe, &infos); err != nil || len(infos) != 1 || !infos[0].Type.Equal(oidData) {
		t.Fatalf("authenticated safe: %v %d", err, len(infos))
	}
	var safeContents []byte
	if _, err := asn1.Unmarshal(infos[0].Content.Bytes, &safeContents); err != nil {
		t.Fatalf("safe contents octet string: %v", err)
	}
	var bags []struct {
		ID    asn1.ObjectIdentifier
		Value asn1.RawValue
		Attrs []struct {
			ID     asn1.ObjectIdentifier
			Values asn1.RawValue
		} `asn1:"set"`
	}
	if _, err := asn1.Unmarshal(safeContents, &bags); err != nil {
		t.Fatalf("safe bags: %v", err)
	}
	if len(bags) != len(certs) {
		t.Fatalf("%d bags for %d certificates", len(bags), len(certs))
	}
	for i, b := range bags {
		if !b.ID.Equal(oidCertBag) {
			t.Fatalf("bag %d is %v, not a certBag", i, b.ID)
		}
		var cb struct {
			ID    asn1.ObjectIdentifier
			Value asn1.RawValue
		}
		if _, err := asn1.Unmarshal(b.Value.Bytes, &cb); err != nil || !cb.ID.Equal(oidX509Cert) {
			t.Fatalf("bag %d certBag: %v", i, err)
		}
		var raw []byte
		if _, err := asn1.Unmarshal(cb.Value.Bytes, &raw); err != nil || !bytes.Equal(raw, certs[i].Raw) {
			t.Fatalf("bag %d certValue differs from cert.Raw (%v)", i, err)
		}
		var sawName, sawUsage bool
		for _, a := range b.Attrs {
			switch {
			case a.ID.Equal(oidFriendlyName):
				var bmp asn1.RawValue
				if _, err := asn1.Unmarshal(a.Values.Bytes, &bmp); err != nil || bmp.Tag != asn1.TagBMPString {
					t.Fatalf("friendlyName is not a BMPString: %v tag=%d", err, bmp.Tag)
				}
				u := make([]uint16, 0, len(bmp.Bytes)/2)
				for j := 0; j+1 < len(bmp.Bytes); j += 2 {
					u = append(u, uint16(bmp.Bytes[j])<<8|uint16(bmp.Bytes[j+1]))
				}
				if got, want := string(utf16.Decode(u)), fmt.Sprintf("wardyn-ca-%d", i); got != want {
					t.Fatalf("friendlyName %q, want %q", got, want)
				}
				sawName = true
			case a.ID.Equal(oidTrustedKeyUsage):
				var usage asn1.ObjectIdentifier
				if _, err := asn1.Unmarshal(a.Values.Bytes, &usage); err != nil || !usage.Equal(oidAnyExtendedUsage) {
					t.Fatalf("trusted key usage %v (%v), want 2.5.29.37.0", usage, err)
				}
				sawUsage = true
			}
		}
		if !sawName || !sawUsage {
			t.Fatalf("bag %d: friendlyName=%v trustedKeyUsage=%v", i, sawName, sawUsage)
		}
	}
}

func TestEncode_NoKeyMaterial(t *testing.T) {
	der, err := Encode(testCerts(t, 2))
	if err != nil {
		t.Fatal(err)
	}
	for _, oid := range []asn1.ObjectIdentifier{
		{1, 2, 840, 113549, 1, 12, 10, 1, 2}, // pkcs8ShroudedKeyBag
		{1, 2, 840, 113549, 1, 12, 10, 1, 1}, // keyBag
	} {
		enc, err := asn1.Marshal(oid)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(der, enc) {
			t.Fatalf("output holds the key bag OID %v", oid)
		}
	}
}

func TestEncode_Deterministic(t *testing.T) {
	certs := testCerts(t, 2)
	a, err := Encode(certs)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Encode(certs)
	if err != nil || !bytes.Equal(a, b) {
		t.Fatalf("same certificates gave different bytes (%v)", err)
	}
}

func TestEncode_Empty(t *testing.T) {
	if _, err := Encode(nil); err == nil {
		t.Fatal("Encode(nil) succeeded")
	}
}

func TestOption_Exact(t *testing.T) {
	if got := Option("/x/y.p12"); got != "-Djavax.net.ssl.trustStore=/x/y.p12" {
		t.Fatalf("Option = %q", got)
	}
}

func TestMerge(t *testing.T) {
	const p = "/tmp/wardyn-java/truststore.p12"
	for _, c := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"empty", nil, Option(p)},
		{"plain", map[string]string{"JAVA_TOOL_OPTIONS": "-Xmx1g"}, "-Xmx1g " + Option(p)},
		{"quoted", map[string]string{"JAVA_TOOL_OPTIONS": `-Dx="a b" -Dy=c`}, `-Dx="a b" -Dy=c ` + Option(p)},
	} {
		got, ok := Merge(c.env, nil, p)
		if !ok || got != c.want {
			t.Errorf("%s: got %q ok=%v, want %q", c.name, got, ok, c.want)
		}
	}
	for _, name := range []string{"JAVA_TOOL_OPTIONS", "JDK_JAVA_OPTIONS", "_JAVA_OPTIONS"} {
		for _, v := range []string{
			"-Djavax.net.ssl.trustStore=/x",
			"-Djavax.net.ssl.trustStoreType=JKS",
			`"-Djavax.net.ssl.trustStorePassword=p w"`,
		} {
			if got, ok := Merge(map[string]string{name: v}, nil, p); ok || got != "" {
				t.Errorf("%s=%s: got %q ok=%v, want not ok", name, v, got, ok)
			}
		}
		// A secret-sourced option is never read, rewritten or echoed.
		if got, ok := Merge(nil, map[string]string{name: "opaque-7f3a"}, p); ok || got != "" {
			t.Errorf("secret %s: got %q ok=%v, want not ok and empty", name, got, ok)
		}
	}
	first, ok := Merge(map[string]string{"JAVA_TOOL_OPTIONS": "-Xmx1g"}, nil, p)
	if !ok {
		t.Fatal("first merge not ok")
	}
	if got, ok := Merge(map[string]string{"JAVA_TOOL_OPTIONS": first}, nil, p); ok || got != "" {
		t.Errorf("merging its own output: got %q ok=%v, want not ok", got, ok)
	}
}

// proxyOpts is ProxyOptions' string for host and port.
func proxyOpts(host, port string) string {
	return "-Dhttp.proxyHost=" + host + " -Dhttp.proxyPort=" + port + " -Dhttps.proxyHost=" + host + " -Dhttps.proxyPort=" + port +
		" -Dhttp.nonProxyHosts=localhost|127.0.0.1|::1|" + host
}

// proxyURLCases are proxy URLs and the options each gives, "" for one Wardyn leaves out.
var proxyURLCases = []struct{ url, want string }{
	{"http://wardyn-proxy:3128", proxyOpts("wardyn-proxy", "3128")},
	{"http://wardyn-proxy:3128//", proxyOpts("wardyn-proxy", "3128")},
	{"wardyn-proxy", proxyOpts("wardyn-proxy", "3128")},
	{"https://proxy.example", proxyOpts("proxy.example", "3128")},
	{"http://10.0.0.7:8080", proxyOpts("10.0.0.7", "8080")},
	{"http://[::1]:3128", proxyOpts("[::1]", "3128")},
	{"http://[fd00::7]:8080/", proxyOpts("[fd00::7]", "8080")},
	{"http://[FD00::A:7]", proxyOpts("[FD00::A:7]", "3128")},
	{"http://[::ffff:10.0.0.7]:8080", proxyOpts("[::ffff:10.0.0.7]", "8080")},
	{"", ""},
	{"http://wardyn-proxy:", ""},
	{"http://:3128", ""},
	{"http://u:p@wardyn-proxy:3128", ""},
	{"http://wardyn-proxy:3128/x", ""},
	{"http://wardyn proxy:3128", ""},
	{"http://[fd00::7:3128", ""},
	{"http://[fd00::7]x:3128", ""},
	{"http://[fd00::7]:", ""},
	{"http://[fd00::7]:x", ""},
	{"http://[]:3128", ""},
	{"http://[10.0.0.7]:3128", ""},
	{"http://[fd00::g]:3128", ""},
	{"http://[fd00::7%25eth0]:3128", ""},
	{"http://[a]:1]", ""},
	{"http://u@[fd00::7]:3128", ""},
	{"http://[fd00::7]:3128/x", ""},
	{"http://[fd00::7 -Dx=y]:3128", ""},
}

func TestProxyOptions(t *testing.T) {
	for _, c := range proxyURLCases {
		if got := ProxyOptions(c.url); got != c.want {
			t.Errorf("ProxyOptions(%q) = %q, want %q", c.url, got, c.want)
		}
	}
}

// ShExport parses the proxy URL as ProxyOptions does, a bracketed IPv6 address and a malformed bracket included.
func TestProxyOptions_ShExportParses(t *testing.T) {
	for _, c := range proxyURLCases {
		for _, sh := range shells {
			var j string
			out, errOut, _ := exportRun(t, sh, "ok r1.c QUJD", func(e map[string]string, jj string) {
				j = jj
				e["WARDYN_PROXY_URL"] = c.url
			})
			want := Option(filepath.Join(j, StoreName))
			if c.want != "" {
				want += " " + c.want
			}
			if out != want || errOut != "" {
				t.Errorf("ShExport in %s, %q: out %q err %q, want %q", sh, c.url, out, errOut, want)
			}
		}
	}
}

// Merge and ShExport put the run's proxy beside the trust store, the same way, and leave it out when the user's
// options already name a proxy property.
func TestProxyBesideTheTrustStore(t *testing.T) {
	const proxy = "http://wardyn-proxy:3128"
	opts := ProxyOptions(proxy)
	for _, c := range []struct {
		name  string
		env   map[string]string
		proxy bool
	}{
		{"no options", map[string]string{}, true},
		{"the user's options", map[string]string{"JAVA_TOOL_OPTIONS": `-Dx="a b"`}, true},
		{"no proxy url", map[string]string{"WARDYN_PROXY_URL": ""}, false},
		{"an unusable proxy url", map[string]string{"WARDYN_PROXY_URL": "http://u:p@h:1"}, false},
		{"the user's proxy host", map[string]string{"JAVA_TOOL_OPTIONS": "-Dhttps.proxyHost=corp"}, false},
		{"the user's proxy port", map[string]string{"JDK_JAVA_OPTIONS": "-Dhttp.proxyPort=1"}, false},
		{"the user's direct hosts", map[string]string{"_JAVA_OPTIONS": "-Dhttp.nonProxyHosts=x"}, false},
	} {
		env := map[string]string{"WARDYN_PROXY_URL": proxy}
		for k, v := range c.env {
			env[k] = v
		}
		const p = "/tmp/wardyn-java/truststore.p12"
		want := strings.TrimPrefix(env["JAVA_TOOL_OPTIONS"]+" "+Option(p), " ")
		if c.proxy {
			want += " " + opts
		}
		if got, ok := Merge(env, nil, p); !ok || got != want {
			t.Errorf("Merge, %s: got %q ok=%v, want %q", c.name, got, ok, want)
		}
		for _, sh := range shells {
			var j string
			out, errOut, _ := exportRun(t, sh, "ok r1.c QUJD", func(e map[string]string, jj string) {
				j = jj
				for k, v := range env {
					e[k] = v
				}
			})
			if want := strings.ReplaceAll(want, p, filepath.Join(j, StoreName)); out != want || errOut != "" {
				t.Errorf("ShExport in %s, %s: out %q err %q, want %q", sh, c.name, out, errOut, want)
			}
		}
	}
	// A secret-sourced option still leaves everything alone.
	if got, ok := Merge(map[string]string{"WARDYN_PROXY_URL": proxy}, map[string]string{"JAVA_TOOL_OPTIONS": "x"}, "/s"); ok || got != "" {
		t.Errorf("a secret option: got %q ok=%v", got, ok)
	}
}

func TestFingerprints(t *testing.T) {
	certs := testCerts(t, 2)
	fps := strings.Split(Fingerprints(certs), " ")
	if len(fps) != 2 {
		t.Fatalf("fingerprints %v", fps)
	}
	for i, c := range certs {
		sum := sha256.Sum256(c.Raw)
		var parts []string
		for _, b := range sum {
			parts = append(parts, fmt.Sprintf("%02X", b))
		}
		if want := strings.Join(parts, ":"); fps[i] != want {
			t.Errorf("fingerprint %d = %s, want %s", i, fps[i], want)
		}
	}
}

func allTexts() map[string]string {
	return map[string]string{"ShIdent": ShIdent, "ShPrepare": ShPrepare, "ShBuild": ShBuild, "ShExport": ShExport}
}

func TestShellTexts_NoDollarParen(t *testing.T) {
	for name, text := range allTexts() {
		for _, bad := range []string{"$(", "$$"} {
			if strings.Contains(text, bad) {
				t.Errorf("%s holds %q", name, bad)
			}
		}
	}
}

func TestShellTexts_NoWildcardRemoval(t *testing.T) {
	for name, text := range allTexts() {
		for _, bad := range []string{"rm -r", "rm -rf", `"$j"/*`, `"$j"/.[`, `$j/*`} {
			if strings.Contains(text, bad) {
				t.Errorf("%s holds %q", name, bad)
			}
		}
		for _, line := range strings.Split(text, "\n") {
			for _, seg := range strings.Split(line, `"$j"/`)[1:] {
				if !strings.HasPrefix(seg, ".lock.*") && !strings.HasPrefix(seg, ".build.*") && !strings.ContainsAny(seg[:1], " ") {
					// any other glob directly under "$j"
					if i := strings.IndexAny(seg, "* \t;"); i >= 0 && seg[i] == '*' {
						t.Errorf("%s globs over $j: %q", name, line)
					}
				}
			}
		}
	}
}

// run executes script under the named shell ("sh" or "bash", the latter with -euo pipefail) and returns its output.
func run(t *testing.T, shell, script string, env map[string]string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	argv := []string{"-c", script, "wardyn"}
	if shell == "bash" {
		argv = append([]string{"-euo", "pipefail"}, argv...)
	}
	cmd := exec.Command(shell, append(argv, args...)...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	err := cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("%s: %v", shell, err)
	}
	return so.String(), se.String(), code
}

var shells = []string{"sh", "bash"}

func TestShIdent(t *testing.T) {
	for _, sh := range shells {
		for _, c := range []struct{ boot, want string }{
			{"", "r1.c"},
			{"0123456789abcdef0123456789abcdef", "r1.0123456789abcdef0123456789abcdef"},
			{"../x", ""},
			{"AB", ""},
			{"ab cd", ""},
		} {
			env := map[string]string{"WARDYN_RUN_ID": "r1"}
			if c.boot != "" {
				env["WARDYN_JAVA_BOOT"] = c.boot
			}
			out, _, code := run(t, sh, ShIdent+`printf %s "$wid"`, env)
			if code != 0 || out != c.want {
				t.Errorf("%s boot=%q: got %q rc=%d, want %q", sh, c.boot, out, code, c.want)
			}
		}
	}
}

const fpA = "AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA:AA"
const fpB = "BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB:BB"
const fpC = "CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC:CC"
const fpD = "DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD:DD"

type entry struct{ alias, kind, fp string }

// listing renders a verbose keytool listing of the given entries.
func listing(entries ...entry) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Keystore type: PKCS12\nKeystore provider: SUN\n\nYour keystore contains %d entries\n\n", len(entries))
	for _, e := range entries {
		kind := e.kind
		if kind == "" {
			kind = "trustedCertEntry"
		}
		fmt.Fprintf(&b, "Alias name: %s\nCreation date: Jan 1, 2026\nEntry type: %s\nOwner: CN=%s\nIssuer: CN=%s\nSerial number: 1\n"+
			"Valid from: Mon Jan 01 00:00:00 UTC 2026 until: Tue Jan 01 00:00:00 UTC 2030\nCertificate fingerprints:\n\t SHA1: 11:22\n\t SHA256: %s\n"+
			"Signature algorithm name: SHA256withECDSA\n\n*******************************************\n*******************************************\n\n\n",
			e.alias, kind, e.alias, e.alias, e.fp)
	}
	return b.String()
}

func TestFpset(t *testing.T) {
	// An alias, an Owner: line and an extension line each hold "SHA256: <fp A>"; the real block holds fp B.
	list := "Alias name: SHA256: " + fpA + "\nOwner: SHA256: " + fpA + "\nCertificate fingerprints:\n\t SHA1: 11:22\n\t SHA256: " + fpB +
		"\nExtensions:\n\n#1: ObjectId: 1.2.3\n\t SHA256: " + fpA + "\n\n"
	dir := t.TempDir()
	write := func(name, s string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	text := func(f string) string {
		return ShBuild[:strings.Index(ShBuild, "if [ -n \"${jown:-}\"")] + "wardyn_fpset " + f
	}
	for _, sh := range shells {
		out, _, code := run(t, sh, text(write("a.txt", list)), nil)
		if code != 0 || out != fpB+"\n" {
			t.Errorf("%s: got %q rc=%d, want only fp B", sh, out, code)
		}
		for name, fp := range map[string]string{
			"31 pairs":   strings.TrimSuffix(fpB, ":BB"),
			"lower case": strings.ToLower(fpB),
			"trailing":   fpB + " extra",
		} {
			l := "Certificate fingerprints:\n\t SHA256: " + fp + "\n"
			if out, _, _ := run(t, sh, text(write(name+".txt", l)), nil); out != "" {
				t.Errorf("%s %s: got %q, want nothing", sh, name, out)
			}
		}
	}
}

// snapshot records every path under roots without following links: type, mode (for non-links), content or target.
func snapshot(t *testing.T, roots ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, root := range roots {
		_ = filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			switch {
			case fi.Mode()&os.ModeSymlink != 0:
				tgt, _ := os.Readlink(p)
				out[p] = "link->" + tgt
			case fi.IsDir():
				out[p] = fmt.Sprintf("dir %v", fi.Mode().Perm())
			default:
				b, _ := os.ReadFile(p)
				out[p] = fmt.Sprintf("file %v %q", fi.Mode().Perm(), b)
			}
			return nil
		})
	}
	return out
}

func diffSnap(before, after map[string]string) (changed []string) {
	for p, v := range before {
		if after[p] != v {
			changed = append(changed, p+": "+v+" => "+after[p])
		}
	}
	for p, v := range after {
		if _, ok := before[p]; !ok {
			changed = append(changed, p+": new "+v)
		}
	}
	sort.Strings(changed)
	return changed
}

func mustWrite(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustLink(t *testing.T, target, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
}

func prepEnv(withCA bool) map[string]string {
	env := map[string]string{"WARDYN_RUN_ID": "r1"}
	if withCA {
		env["WARDYN_MITM_CA_P12"] = "QUJD"
	}
	return env
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

const linkNotice = "link or not this user's"

// ShPrepare works only inside $j: a stand-in /tmp holds Wardyn's stale names in $j (including links that point
// out of it) beside siblings, and only those names go. $j stays, and nothing outside it changes.
func TestShPrepare_OnlyTouchesJ(t *testing.T) {
	for _, sh := range shells {
		for _, withCA := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/ca=%v", sh, withCA), func(t *testing.T) {
				tmp := t.TempDir()
				j := filepath.Join(tmp, "wardyn-java")
				outsideFile := filepath.Join(tmp, "outside.txt")
				outsideDir := filepath.Join(tmp, "outdir")
				mustWrite(t, outsideFile, "keep")
				mustWrite(t, filepath.Join(outsideDir, "f"), "f")
				mustWrite(t, filepath.Join(tmp, "wardyn", "ca-bundle.pem"), "pem")
				mustWrite(t, filepath.Join(tmp, "wardyn-java2", "state"), "ok r0.c QUJD\n")
				mustWrite(t, filepath.Join(tmp, "other.txt"), "other")
				mustWrite(t, filepath.Join(j, "state"), "ok r0.c QUJD\n")
				mustWrite(t, filepath.Join(j, "truststore.p12"), "stale")
				mustWrite(t, filepath.Join(j, ".build.old", "src.out"), "s")
				mustLink(t, outsideFile, filepath.Join(j, ".state"))
				mustLink(t, outsideDir, filepath.Join(j, ".lock.link"))
				mustLink(t, outsideDir, filepath.Join(j, ".build.link"))
				mustWrite(t, filepath.Join(j, "unrelated.txt"), "u")
				before := snapshot(t, tmp)
				run(t, sh, "j="+j+"\n"+ShPrepare+ShBuild, prepEnv(withCA))
				after := snapshot(t, tmp)
				if fi, err := os.Lstat(j); err != nil || !fi.IsDir() {
					t.Fatalf("$j is not a directory afterwards: %v", err)
				}
				for _, gone := range []string{"truststore.p12", ".build.old", ".state", ".lock.link", ".build.link"} {
					if exists(filepath.Join(j, gone)) {
						t.Errorf("%s survived in $j", gone)
					}
				}
				if !exists(filepath.Join(j, "unrelated.txt")) {
					t.Error("an unrelated child of $j was removed")
				}
				for p, v := range before {
					if rel, _ := filepath.Rel(j, p); rel != ".." && !strings.HasPrefix(rel, "..") {
						continue // inside $j
					}
					if after[p] != v {
						t.Errorf("outside $j, %s changed: %s => %s", p, v, after[p])
					}
				}
				for p, v := range after {
					if rel, _ := filepath.Rel(j, p); strings.HasPrefix(rel, "..") {
						if _, ok := before[p]; !ok {
							t.Errorf("outside $j, new path %s: %s", p, v)
						}
					}
				}
			})
		}
	}
}

func TestShPrepare_KeepsUnrelatedData(t *testing.T) {
	for _, sh := range shells {
		for _, withCA := range []bool{true, false} {
			name := fmt.Sprintf("%s/ca=%v", sh, withCA)
			t.Run(name+"/aliased", func(t *testing.T) {
				root := t.TempDir()
				outside := filepath.Join(root, "outside")
				mustWrite(t, filepath.Join(outside, "keep.txt"), "keep")
				mustWrite(t, filepath.Join(outside, "sub", "f"), "f")
				mustWrite(t, filepath.Join(outside, "state"), "ok r1.c QUJD\n")
				mustWrite(t, filepath.Join(outside, "truststore.p12"), "store")
				if err := os.MkdirAll(filepath.Join(outside, ".lock.old"), 0o755); err != nil {
					t.Fatal(err)
				}
				j := filepath.Join(root, "j")
				mustLink(t, outside, j)
				before := snapshot(t, root)
				_, errOut, _ := run(t, sh, "j="+j+"\n"+ShPrepare+ShBuild, prepEnv(withCA))
				if d := diffSnap(before, snapshot(t, root)); len(d) > 0 {
					t.Fatalf("tree changed: %v", d)
				}
				if n := strings.Count(errOut, linkNotice); (n == 1) != withCA || n > 1 {
					t.Errorf("%d link notices (stderr %q), withCA=%v", n, errOut, withCA)
				}
				// The exporter returns at once and exports nothing.
				env := prepEnv(true)
				env["WARDYN_JAVA_IDLE"] = "script"
				env["WARDYN_JAVA_BOOT"] = ""
				start := time.Now()
				out, errOut, _ := run(t, sh, strings.ReplaceAll(ShExport, LinuxDir, j)+`printf %s "${JAVA_TOOL_OPTIONS:-}"`, env)
				if out != "" || time.Since(start) > 3*time.Second || errOut != "" {
					t.Errorf("exporter over an aliased j: out=%q err=%q after %v", out, errOut, time.Since(start))
				}
			})
			t.Run(name+"/dangling", func(t *testing.T) {
				root := t.TempDir()
				j := filepath.Join(root, "j")
				mustLink(t, filepath.Join(root, "nowhere"), j)
				before := snapshot(t, root)
				run(t, sh, "j="+j+"\n"+ShPrepare+ShBuild, prepEnv(withCA))
				if d := diffSnap(before, snapshot(t, root)); len(d) > 0 {
					t.Fatalf("tree changed: %v", d)
				}
				if exists(filepath.Join(root, "nowhere")) {
					t.Fatal("the link's target was created")
				}
			})
			t.Run(name+"/unrelated-children", func(t *testing.T) {
				root := t.TempDir()
				outside := filepath.Join(root, "outside")
				mustWrite(t, filepath.Join(outside, "o.txt"), "o")
				j := filepath.Join(root, "j")
				mustWrite(t, filepath.Join(j, "keep.txt"), "keep")
				mustWrite(t, filepath.Join(j, "data", "d.txt"), "d")
				mustLink(t, outside, filepath.Join(j, "out"))
				mustWrite(t, filepath.Join(j, "state"), "ok r0.c QUJD\n")
				mustWrite(t, filepath.Join(j, "truststore.p12"), "stale")
				if err := os.MkdirAll(filepath.Join(j, ".lock.old"), 0o755); err != nil {
					t.Fatal(err)
				}
				mustWrite(t, filepath.Join(j, ".lock.oldfile"), "")
				for _, n := range []string{"src.out", "src.fps", "t.p12", "merge.out", "list.out", "dst.fps", "extra.txt"} {
					mustWrite(t, filepath.Join(j, ".build.abc123", n), n)
				}
				before := snapshot(t, root)
				env := prepEnv(withCA)
				env["WARDYN_KEYTOOL"] = "/nonexistent/keytool" // a JDK on the host's PATH must not decide the build
				run(t, sh, "j="+j+"\n"+ShPrepare+ShBuild, env)
				after := snapshot(t, root)
				for _, p := range []string{"keep.txt", "data", "data/d.txt", "out"} {
					if before[filepath.Join(j, p)] != after[filepath.Join(j, p)] {
						t.Errorf("%s changed: %s => %s", p, before[filepath.Join(j, p)], after[filepath.Join(j, p)])
					}
				}
				for p, v := range before {
					if strings.HasPrefix(p, outside) && after[p] != v {
						t.Errorf("outside %s changed", p)
					}
				}
				for _, gone := range []string{"truststore.p12", ".lock.old", ".lock.oldfile", ".build.abc123/src.out", ".build.abc123/t.p12", ".build.abc123/dst.fps"} {
					if exists(filepath.Join(j, gone)) {
						t.Errorf("%s survived", gone)
					}
				}
				if !exists(filepath.Join(j, ".build.abc123", "extra.txt")) {
					t.Error("extra.txt in the staging directory was removed")
				}
				if !exists(filepath.Join(j, ".lock.r1.c")) {
					t.Error("this start's lock is missing")
				}
				state, err := os.ReadFile(filepath.Join(j, "state"))
				if withCA {
					if err != nil || !strings.HasPrefix(string(state), "none r1.c QUJD") {
						// the named keytool does not exist, so the build ends none
						t.Errorf("state = %q (%v)", state, err)
					}
				} else if err == nil {
					t.Errorf("state survived with no CA: %q", state)
				}
			})
			t.Run(name+"/wardyn-names-as-links", func(t *testing.T) {
				root := t.TempDir()
				outsideFile := filepath.Join(root, "outside.txt")
				mustWrite(t, outsideFile, "keep")
				outsideDir := filepath.Join(root, "outdir")
				mustWrite(t, filepath.Join(outsideDir, "f"), "f")
				j := filepath.Join(root, "j")
				if err := os.MkdirAll(j, 0o755); err != nil {
					t.Fatal(err)
				}
				for _, n := range []string{"state", "truststore.p12"} {
					mustLink(t, outsideFile, filepath.Join(j, n))
				}
				mustLink(t, outsideDir, filepath.Join(j, ".lock.old"))
				mustLink(t, outsideDir, filepath.Join(j, ".build.x"))
				before := snapshot(t, outsideFile, outsideDir)
				run(t, sh, "j="+j+"\n"+ShPrepare+ShBuild, prepEnv(withCA))
				if d := diffSnap(before, snapshot(t, outsideFile, outsideDir)); len(d) > 0 {
					t.Fatalf("a link's target changed: %v", d)
				}
				for _, n := range []string{"truststore.p12", ".lock.old", ".build.x"} {
					if exists(filepath.Join(j, n)) {
						t.Errorf("link %s survived", n)
					}
				}
			})
			t.Run(name+"/foreign-owner", func(t *testing.T) {
				if os.Getuid() == 0 {
					t.Skip("/proc is this user's when running as root")
				}
				_, errOut, _ := run(t, sh, "j=/proc\n"+ShPrepare+ShBuild, prepEnv(withCA))
				if n := strings.Count(errOut, linkNotice); (n == 1) != withCA || n > 1 {
					t.Errorf("%d notices (stderr %q), withCA=%v", n, errOut, withCA)
				}
				if exists("/proc/.lock.r1.c") {
					t.Error("a lock was made in a foreign directory")
				}
			})
			for _, form := range []string{"dir", "file"} {
				// This start's lock in either form, an older image's directory or a file, refuses the claim.
				t.Run(name+"/same-id-lock-"+form, func(t *testing.T) {
					j := filepath.Join(t.TempDir(), "j")
					lock := filepath.Join(j, ".lock.r1.c")
					if form == "dir" {
						if err := os.MkdirAll(lock, 0o755); err != nil {
							t.Fatal(err)
						}
					} else {
						mustWrite(t, lock, "")
					}
					mustWrite(t, filepath.Join(j, "state"), "ok r1.c QUJD\n")
					out, errOut, code := run(t, sh, "j="+j+"\n"+ShPrepare+`printf 'jown=%s' "$jown"`, prepEnv(withCA))
					if out != "jown=" || code != 0 {
						t.Errorf("out %q code %d stderr %q, want no lock taken", out, code, errOut)
					}
					if b, _ := os.ReadFile(filepath.Join(j, "state")); string(b) != "ok r1.c QUJD\n" {
						t.Errorf("state changed: %q", b)
					}
				})
			}
			t.Run(name+"/no-j", func(t *testing.T) {
				root := t.TempDir()
				j := filepath.Join(root, "j")
				run(t, sh, "j="+j+"\n"+ShPrepare+ShBuild, prepEnv(withCA))
				if exists(j) != withCA {
					t.Errorf("j exists=%v with CA=%v", exists(j), withCA)
				}
			})
		}
	}
}

// fakeKeytool writes a keytool stand-in into dir and returns its path. It logs its argv and the option variables it
// saw, and answers from files named by FAKE_* variables: FAKE_SRC_LIST for a listing of the source store,
// FAKE_DST_LIST for the merged store, FAKE_HANG to never return.
func fakeKeytool(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "bin", "keytool")
	script := `#!/bin/sh
echo "$@" >> "$FAKE_LOG"
env | grep -E '^(JAVA_TOOL_OPTIONS|JDK_JAVA_OPTIONS|_JAVA_OPTIONS|CLASSPATH)=' >> "$FAKE_ENVLOG"
if [ -n "${FAKE_HANG:-}" ]; then echo $$ > "$FAKE_PIDFILE"; exec sleep 100000; fi
ks=""; prev=""
for a in "$@"; do if [ "$prev" = -keystore ]; then ks="$a"; fi; prev="$a"; done
case " $* " in
*" -importkeystore "*) exit "${FAKE_MERGE_RC:-0}";;
*" -list "*)
  case "$ks" in
  */t.p12) if [ -n "${FAKE_LIST_RC:-}" ]; then exit "$FAKE_LIST_RC"; fi; cat "$FAKE_DST_LIST"; exit 0;;
  *) cat "$FAKE_SRC_LIST"; exit 0;;
  esac;;
esac
exit 0
`
	mustWrite(t, p, script)
	if err := os.Chmod(p, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dir, "lib", "security", "cacerts"), "store")
	return p
}

type buildCase struct {
	root, j, log, envlog string
	env                  map[string]string
}

func newBuild(t *testing.T) *buildCase {
	t.Helper()
	root := t.TempDir()
	kt := fakeKeytool(t, filepath.Join(root, "jdk"))
	b := &buildCase{root: root, j: filepath.Join(root, "j"), log: filepath.Join(root, "kt.log"), envlog: filepath.Join(root, "kt.env")}
	mustWrite(t, b.log, "")
	mustWrite(t, b.envlog, "")
	b.env = map[string]string{
		"WARDYN_RUN_ID": "r1", "WARDYN_MITM_CA_P12": base64.StdEncoding.EncodeToString([]byte("p12")),
		"WARDYN_MITM_CA_SHA256": fpA + " " + fpB, "WARDYN_KEYTOOL": kt,
		"FAKE_LOG": b.log, "FAKE_ENVLOG": b.envlog, "FAKE_PIDFILE": filepath.Join(root, "kt.pid"),
		"FAKE_SRC_LIST": filepath.Join(root, "src.list"), "FAKE_DST_LIST": filepath.Join(root, "dst.list"),
		"JAVA_TOOL_OPTIONS": "-Xmx1g", "JDK_JAVA_OPTIONS": "-Xmx1g", "_JAVA_OPTIONS": "-Xmx1g", "CLASSPATH": "/x",
	}
	mustWrite(t, b.env["FAKE_SRC_LIST"], listing(entry{"jdk-1", "", fpC}, entry{"jdk-2", "", fpD}))
	mustWrite(t, b.env["FAKE_DST_LIST"], listing(entry{"wardyn-ca-0", "", fpA}, entry{"wardyn-ca-1", "", fpB}, entry{"jdk-1", "", fpC}, entry{"jdk-2", "", fpD}))
	return b
}

func (b *buildCase) run(t *testing.T, sh string) (state, stderr string) {
	t.Helper()
	_, stderr, _ = run(t, sh, "j="+b.j+"\n"+ShPrepare+ShBuild, b.env)
	s, _ := os.ReadFile(filepath.Join(b.j, "state"))
	return strings.TrimSpace(string(s)), stderr
}

func TestShBuild(t *testing.T) {
	bundle := base64.StdEncoding.EncodeToString([]byte("p12"))
	set := func(b *buildCase, name, text string) { mustWrite(t, b.env[name], text) }
	for _, sh := range shells {
		t.Run(sh+"/ok", func(t *testing.T) {
			b := newBuild(t)
			state, errOut := b.run(t, sh)
			if state != "ok r1.c "+bundle || errOut != "" {
				t.Fatalf("state %q stderr %q", state, errOut)
			}
			fi, err := os.Stat(filepath.Join(b.j, StoreName))
			if err != nil || fi.Mode().Perm() != 0o644 {
				t.Fatalf("store: %v %v", fi, err)
			}
			if ents, _ := filepath.Glob(filepath.Join(b.j, ".build.*")); len(ents) != 0 {
				t.Errorf("staging left: %v", ents)
			}
			log, _ := os.ReadFile(b.log)
			for _, want := range []string{"-J-Dkeystore.pkcs12.certProtectionAlgorithm=NONE", "-J-Dkeystore.pkcs12.macAlgorithm=NONE", "-list -v -keystore", "-storepass wardyn-unused", filepath.Join(b.root, "jdk", "lib", "security", "cacerts")} {
				if !strings.Contains(string(log), want) {
					t.Errorf("keytool argv lacks %q: %s", want, log)
				}
			}
			if env, _ := os.ReadFile(b.envlog); len(env) != 0 {
				t.Errorf("keytool saw option variables: %q", env)
			}
		})
		t.Run(sh+"/jssecacerts-first", func(t *testing.T) {
			b := newBuild(t)
			mustWrite(t, filepath.Join(b.root, "jdk", "lib", "security", "jssecacerts"), "x")
			b.run(t, sh)
			log, _ := os.ReadFile(b.log)
			if !strings.Contains(string(log), "-srckeystore "+filepath.Join(b.root, "jdk", "lib", "security", "jssecacerts")) {
				t.Errorf("merge did not read jssecacerts: %s", log)
			}
		})
		t.Run(sh+"/jre-layout", func(t *testing.T) {
			b := newBuild(t)
			jre := filepath.Join(b.root, "jdk", "jre", "lib", "security", "cacerts")
			mustWrite(t, jre, "x")
			b.run(t, sh)
			log, _ := os.ReadFile(b.log)
			if !strings.Contains(string(log), "-srckeystore "+jre) {
				t.Errorf("merge did not read the jre store: %s", log)
			}
		})
		declines := map[string]func(b *buildCase){
			"key-entry": func(b *buildCase) {
				set(b, "FAKE_DST_LIST", listing(entry{"wardyn-ca-0", "", fpA}, entry{"wardyn-ca-1", "", fpB}, entry{"jdk-1", "", fpC}, entry{"jdk-2", "", fpD}, entry{"k", "PrivateKeyEntry", fpD}))
			},
			"passworded": func(b *buildCase) { b.env["FAKE_LIST_RC"] = "1" },
			"alias-replaced-run-ca": func(b *buildCase) {
				set(b, "FAKE_DST_LIST", listing(entry{"wardyn-ca-0", "", fpC}, entry{"wardyn-ca-1", "", fpB}, entry{"jdk-1", "", fpC}, entry{"jdk-2", "", fpD}))
			},
			"only-first-run-ca": func(b *buildCase) {
				set(b, "FAKE_DST_LIST", listing(entry{"wardyn-ca-0", "", fpA}, entry{"jdk-1", "", fpC}, entry{"jdk-2", "", fpD}))
			},
			"fingerprint-only-in-alias-and-owner": func(b *buildCase) {
				set(b, "FAKE_DST_LIST", listing(entry{"wardyn-ca-0", "", fpA}, entry{"SHA256: " + fpB, "", fpC}, entry{"jdk-2", "", fpD}))
			},
			"skipped-jdk-root": func(b *buildCase) {
				set(b, "FAKE_DST_LIST", listing(entry{"wardyn-ca-0", "", fpA}, entry{"wardyn-ca-1", "", fpB}, entry{"jdk-1", "", fpC}))
			},
			"source-list-has-no-fingerprint": func(b *buildCase) { set(b, "FAKE_SRC_LIST", "Keystore type: PKCS12\n") },
			"no-run-fingerprints":            func(b *buildCase) { delete(b.env, "WARDYN_MITM_CA_SHA256") },
			"merge-fails":                    func(b *buildCase) { b.env["FAKE_MERGE_RC"] = "1" },
		}
		for name, mutate := range declines {
			t.Run(sh+"/declines-"+name, func(t *testing.T) {
				b := newBuild(t)
				mutate(b)
				state, errOut := b.run(t, sh)
				if state != "failed r1.c "+bundle {
					t.Fatalf("state %q", state)
				}
				if exists(filepath.Join(b.j, StoreName)) {
					t.Error("a store was published")
				}
				if n := strings.Count(errOut, "could not build the Java trust store"); n != 1 {
					t.Errorf("%d notices: %q", n, errOut)
				}
			})
		}
		t.Run(sh+"/no-keytool", func(t *testing.T) {
			b := newBuild(t)
			b.env["WARDYN_KEYTOOL"] = ""
			b.env["PATH"] = "/usr/bin:/bin"
			if _, err := exec.LookPath("keytool"); err == nil {
				t.Skip("a real keytool is on PATH")
			}
			state, errOut := b.run(t, sh)
			if state != "none r1.c "+bundle || errOut != "" {
				t.Fatalf("state %q stderr %q", state, errOut)
			}
			ents, _ := os.ReadDir(b.j)
			var names []string
			for _, e := range ents {
				names = append(names, e.Name())
			}
			sort.Strings(names)
			if strings.Join(names, ",") != ".lock.r1.c,state" {
				t.Errorf("j holds %v, want only the lock and state", names)
			}
		})
	}
}

func TestShBuild_StuckKeytool(t *testing.T) {
	if testing.Short() {
		t.Skip("takes 15 s")
	}
	b := newBuild(t)
	b.env["FAKE_HANG"] = "1"
	start := time.Now()
	state, errOut := b.run(t, "sh")
	took := time.Since(start)
	if state != "failed r1.c "+base64.StdEncoding.EncodeToString([]byte("p12")) || took > 17*time.Second || took < 14*time.Second {
		t.Fatalf("state %q after %v", state, took)
	}
	if n := strings.Count(errOut, "could not build"); n != 1 {
		t.Errorf("%d notices", n)
	}
	pid, _ := os.ReadFile(b.env["FAKE_PIDFILE"])
	if p := strings.TrimSpace(string(pid)); p == "" || exists("/proc/"+p) {
		t.Errorf("the stuck keytool %q is still running", p)
	}
}

// exportEnv is the environment of an exporting shell for the given state file content (empty: no state).
func exportRun(t *testing.T, sh, state string, mutate func(env map[string]string, j string)) (out, errOut string, took time.Duration) {
	t.Helper()
	root := t.TempDir()
	j := filepath.Join(root, "j")
	if state != "" {
		mustWrite(t, filepath.Join(j, "state"), state+"\n")
		mustWrite(t, filepath.Join(j, StoreName), "store")
	}
	env := map[string]string{"WARDYN_RUN_ID": "r1", "WARDYN_MITM_CA_P12": "QUJD", "WARDYN_JAVA_IDLE": "script"}
	if mutate != nil {
		mutate(env, j)
	}
	start := time.Now()
	out, errOut, _ = run(t, sh, strings.ReplaceAll(ShExport, LinuxDir, j)+`printf %s "${JAVA_TOOL_OPTIONS:-}"`, env)
	return out, errOut, time.Since(start)
}

func TestShExport(t *testing.T) {
	for _, sh := range shells {
		store := func(j string) string { return Option(filepath.Join(j, StoreName)) }
		t.Run(sh+"/ok", func(t *testing.T) {
			var j string
			out, errOut, _ := exportRun(t, sh, "ok r1.c QUJD", func(env map[string]string, jj string) { j = jj; env["JAVA_TOOL_OPTIONS"] = `-Dx="a b"` })
			if out != `-Dx="a b" `+store(j) || errOut != "" {
				t.Errorf("out %q err %q", out, errOut)
			}
		})
		for _, st := range []string{"none r1.c QUJD", "failed r1.c QUJD", "ok r1.c OTHER"} {
			t.Run(sh+"/"+strings.Fields(st)[0]+"-"+strings.Fields(st)[2], func(t *testing.T) {
				out, errOut, took := exportRun(t, sh, st, nil)
				if out != "" || errOut != "" || took > 3*time.Second {
					t.Errorf("out %q err %q after %v", out, errOut, took)
				}
			})
		}
		t.Run(sh+"/no-advertisement-no-wait", func(t *testing.T) {
			out, errOut, took := exportRun(t, sh, "", func(env map[string]string, _ string) { delete(env, "WARDYN_JAVA_IDLE") })
			if out != "" || errOut != "" || took > 3*time.Second {
				t.Errorf("out %q err %q after %v", out, errOut, took)
			}
		})
		t.Run(sh+"/links-refused", func(t *testing.T) {
			root := t.TempDir()
			real := filepath.Join(root, "real")
			mustWrite(t, filepath.Join(real, "state"), "ok r1.c QUJD\n")
			mustWrite(t, filepath.Join(real, StoreName), "x")
			aliased := filepath.Join(root, "aliased")
			mustLink(t, real, aliased)
			env := map[string]string{"WARDYN_RUN_ID": "r1", "WARDYN_MITM_CA_P12": "QUJD", "WARDYN_JAVA_IDLE": "script"}
			out, errOut, _ := run(t, sh, strings.ReplaceAll(ShExport, LinuxDir, aliased)+`printf %s "${JAVA_TOOL_OPTIONS:-}"`, env)
			if out != "" || errOut != "" {
				t.Errorf("aliased j: out %q err %q", out, errOut)
			}
			// A real j whose state is a link.
			j2 := filepath.Join(root, "j2")
			mustLink(t, filepath.Join(real, "state"), filepath.Join(j2, "state"))
			mustWrite(t, filepath.Join(j2, StoreName), "x")
			out, errOut, _ = run(t, sh, strings.ReplaceAll(ShExport, LinuxDir, j2)+`printf %s "${JAVA_TOOL_OPTIONS:-}"`, env)
			if out != "" || errOut != "" {
				t.Errorf("state link: out %q err %q", out, errOut)
			}
			j3 := filepath.Join(root, "j3")
			mustWrite(t, filepath.Join(j3, "state"), "ok r1.c QUJD\n")
			mustLink(t, filepath.Join(real, StoreName), filepath.Join(j3, StoreName))
			out, errOut, _ = run(t, sh, strings.ReplaceAll(ShExport, LinuxDir, j3)+`printf %s "${JAVA_TOOL_OPTIONS:-}"`, env)
			if out != "" || errOut != "" {
				t.Errorf("store link: out %q err %q", out, errOut)
			}
		})
		t.Run(sh+"/own-trust-store-left-alone", func(t *testing.T) {
			for _, name := range []string{"JAVA_TOOL_OPTIONS", "JDK_JAVA_OPTIONS", "_JAVA_OPTIONS"} {
				var base string
				out, errOut, _ := exportRun(t, sh, "ok r1.c QUJD", func(env map[string]string, _ string) {
					env[name] = "-Djavax.net.ssl.trustStore=/mine"
					base = env["JAVA_TOOL_OPTIONS"]
				})
				if errOut != "" || out != base {
					t.Errorf("%s: out %q err %q", name, out, errOut)
				}
			}
		})
		t.Run(sh+"/twice-one-copy", func(t *testing.T) {
			root := t.TempDir()
			j := filepath.Join(root, "j")
			mustWrite(t, filepath.Join(j, "state"), "ok r1.c QUJD\n")
			mustWrite(t, filepath.Join(j, StoreName), "x")
			env := map[string]string{"WARDYN_RUN_ID": "r1", "WARDYN_MITM_CA_P12": "QUJD", "WARDYN_JAVA_IDLE": "script"}
			text := strings.ReplaceAll(ShExport, LinuxDir, j)
			out, _, _ := run(t, sh, text+text+`printf %s "${JAVA_TOOL_OPTIONS:-}"`, env)
			if out != Option(filepath.Join(j, StoreName)) {
				t.Errorf("out %q", out)
			}
		})
		t.Run(sh+"/malformed-nonce", func(t *testing.T) {
			out, errOut, took := exportRun(t, sh, "", func(env map[string]string, _ string) { env["WARDYN_JAVA_BOOT"] = "../x" })
			if out != "" || errOut != "" || took > 3*time.Second {
				t.Errorf("out %q err %q after %v", out, errOut, took)
			}
		})
	}
}

func TestShExport_WaitsThenExports(t *testing.T) {
	root := t.TempDir()
	j := filepath.Join(root, "j")
	env := map[string]string{"WARDYN_RUN_ID": "r1", "WARDYN_MITM_CA_P12": "QUJD", "WARDYN_JAVA_IDLE": "script"}
	go func() {
		time.Sleep(1200 * time.Millisecond)
		_ = os.MkdirAll(filepath.Join(j, ".lock.r1.c"), 0o755)
		_ = os.WriteFile(filepath.Join(j, "state"), []byte("pending r1.c QUJD\n"), 0o644)
		time.Sleep(1200 * time.Millisecond)
		_ = os.WriteFile(filepath.Join(j, StoreName), []byte("x"), 0o644)
		_ = os.WriteFile(filepath.Join(j, "state"), []byte("ok r1.c QUJD\n"), 0o644)
	}()
	start := time.Now()
	out, errOut, _ := run(t, "sh", strings.ReplaceAll(ShExport, LinuxDir, j)+`printf %s "${JAVA_TOOL_OPTIONS:-}"`, env)
	if out != Option(filepath.Join(j, StoreName)) || errOut != "" || time.Since(start) < 2*time.Second {
		t.Errorf("out %q err %q after %v", out, errOut, time.Since(start))
	}
}

func TestShExport_NotReadyAfterBound(t *testing.T) {
	if testing.Short() {
		t.Skip("takes 15 s")
	}
	for _, state := range []string{"", "pending r1.c QUJD"} {
		out, errOut, took := exportRun(t, "sh", state, nil)
		if out != "" || strings.Count(errOut, "was not ready") != 1 || took < 14*time.Second || took > 17*time.Second {
			t.Errorf("state %q: out %q err %q after %v", state, out, errOut, took)
		}
	}
}
