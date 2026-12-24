// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"strings"
	"testing"
	"time"
)

func k8sEnvFixture(extra ...string) []string {
	return append([]string{
		"POD_IP=10.244.0.12",
		"WARDYN_RUNNERD_RELAY_PORT=8443",
		"WARDYN_RUNNERD_RELAY_SERVICE_PORT=8443",
		"WARDYN_RUNNERD_SINK_PORT=9443",
		"WARDYN_RUNNERD_CLUSTER_DOMAIN=cluster.local",
		`WARDYN_RUNNERD_POD_SELECTOR={"app.kubernetes.io/name":"wardyn-runnerd"}`,
		"PATH=/usr/bin",
	}, extra...)
}

// Startup warns only when neither hard-deny setting is there.
func TestHardDenyWarning(t *testing.T) {
	for _, tc := range []struct {
		extra []string
		warns bool
	}{
		{nil, true},
		{[]string{`WARDYN_RUNNERD_APISERVER_PEERS=[{"ipBlock":{"cidr":"172.20.0.1/32"}}]`}, false},
		{[]string{"WARDYN_RUNNERD_HARD_DENY_CIDRS=10.96.0.0/12"}, false},
	} {
		e, err := readK8sEnv(k8sEnvFixture(tc.extra...))
		if err != nil {
			t.Fatal(err)
		}
		if w := e.hardDenyWarning(); (w != "") != tc.warns {
			t.Errorf("%v: warning %q, want one: %v", tc.extra, w, tc.warns)
		}
	}
}

func TestReadK8sEnv(t *testing.T) {
	e, err := readK8sEnv(k8sEnvFixture(
		`WARDYN_RUNNERD_APISERVER_PEERS=[{"ipBlock":{"cidr":"172.20.0.1/32"}}]`,
		"WARDYN_RUNNERD_HARD_DENY_CIDRS=10.96.0.0/12, 10.244.0.0/16",
		"WARDYN_CONFINEMENT_MAP=CC2=runsc;CC3=kata-qemu",
		"WARDYN_RUNNERD_ARCH=arm64",
		"WARDYN_RUNNER_LINUX_VM=1",
	))
	if err != nil {
		t.Fatal(err)
	}
	if off, err := readK8sEnv(k8sEnvFixture()); err != nil || off.linuxVM {
		t.Fatalf("Linux VMs without the switch: on=%v err=%v, want off", off.linuxVM, err)
	}
	if e.podIP.String() != "10.244.0.12" || e.relayPort != 8443 || e.sink != 9443 || e.clusterDomain != "cluster.local" || !e.linuxVM ||
		len(e.apiserverPeers) != 1 || len(e.hardDenyCIDRs) != 2 || e.podSelector["app.kubernetes.io/name"] != "wardyn-runnerd" || e.confinement["CC3"] != "kata-qemu" {
		t.Fatalf("env %+v", e)
	}
	for _, bad := range []struct{ name, kv, want string }{
		{"unknown runnerd name", "WARDYN_RUNNERD_RELAY_PROT=8443", "WARDYN_RUNNERD_RELAY_PROT is not a setting"},
		{"peer without ipBlock", `WARDYN_RUNNERD_APISERVER_PEERS=[{"namespaceSelector":{}}]`, "has no ipBlock"},
		{"peers not JSON", "WARDYN_RUNNERD_APISERVER_PEERS=10.0.0.1", "WARDYN_RUNNERD_APISERVER_PEERS"},
		{"bad CIDR", "WARDYN_RUNNERD_HARD_DENY_CIDRS=10.96.0.0/12,nope", "WARDYN_RUNNERD_HARD_DENY_CIDRS"},
		{"bad port", "WARDYN_RUNNERD_SINK_PORT=0", "WARDYN_RUNNERD_SINK_PORT"},
		{"bad class", "WARDYN_CONFINEMENT_MAP=CC9=runsc", "unknown confinement class"},
		{"empty selector", "WARDYN_RUNNERD_POD_SELECTOR={}", "WARDYN_RUNNERD_POD_SELECTOR"},
		{"bad arch", "WARDYN_RUNNERD_ARCH=x86_64", "WARDYN_RUNNERD_ARCH"},
		{"empty arch", "WARDYN_RUNNERD_ARCH=", "WARDYN_RUNNERD_ARCH"},
		{"unenforced netpol override", "WARDYN_K8S_ALLOW_UNENFORCED_NETPOL=1", "WARDYN_K8S_ALLOW_UNENFORCED_NETPOL is set"},
		{"unenforced netpol override off", "WARDYN_K8S_ALLOW_UNENFORCED_NETPOL=false", "WARDYN_K8S_ALLOW_UNENFORCED_NETPOL is set"},
		{"Linux VM switch not 1", "WARDYN_RUNNER_LINUX_VM=true", "WARDYN_RUNNER_LINUX_VM"},
		{"empty workload namespace", "WARDYN_RUNNERD_WORKLOAD_NAMESPACES=team-a,", "WARDYN_RUNNERD_WORKLOAD_NAMESPACES"},
		{"workload namespace not a name", "WARDYN_RUNNERD_WORKLOAD_NAMESPACES=Team_A", "WARDYN_RUNNERD_WORKLOAD_NAMESPACES"},
		{"workload namespace twice", "WARDYN_RUNNERD_WORKLOAD_NAMESPACES=team-a,team-a", "named twice"},
		{"ambient deny override", "WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY=true", "WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY is set"},
	} {
		t.Run(bad.name, func(t *testing.T) {
			if _, err := readK8sEnv(k8sEnvFixture(bad.kv)); err == nil || !strings.Contains(err.Error(), bad.want) {
				t.Fatalf("readK8sEnv = %v, want an error naming %q", err, bad.want)
			}
		})
	}
	if _, err := readK8sEnv([]string{"PATH=/usr/bin"}); err == nil {
		t.Fatal("missing settings accepted")
	}
}

// TestReadK8sEnv_Drives: drives are off unless the chart says WARDYN_RUNNERD_DRIVES=1; any other value
// refuses startup naming the variable.
func TestReadK8sEnv_Drives(t *testing.T) {
	for _, tc := range []struct {
		kv   string
		want bool
	}{{"", false}, {"WARDYN_RUNNERD_DRIVES=", false}, {"WARDYN_RUNNERD_DRIVES=1", true}} {
		var extra []string
		if tc.kv != "" {
			extra = append(extra, tc.kv)
		}
		if e, err := readK8sEnv(k8sEnvFixture(extra...)); err != nil || e.drives != tc.want {
			t.Errorf("%q: drives=%v err=%v, want %v", tc.kv, e.drives, err, tc.want)
		}
	}
	if _, err := readK8sEnv(k8sEnvFixture("WARDYN_RUNNERD_DRIVES=true")); err == nil || !strings.Contains(err.Error(), "WARDYN_RUNNERD_DRIVES") {
		t.Fatalf("readK8sEnv = %v, want an error naming WARDYN_RUNNERD_DRIVES", err)
	}
}

func TestReadK8sEnvWorkloadNamespaces(t *testing.T) {
	off, err := readK8sEnv(k8sEnvFixture())
	if err != nil || len(off.workloadNamespaces) != 0 {
		t.Fatalf("no setting: %v, %v, want the workload path off", off.workloadNamespaces, err)
	}
	on, err := readK8sEnv(k8sEnvFixture("WARDYN_RUNNERD_WORKLOAD_NAMESPACES=team-a, team-b"))
	if err != nil || strings.Join(on.workloadNamespaces, ",") != "team-a,team-b" {
		t.Fatalf("two namespaces: %v, %v", on.workloadNamespaces, err)
	}
}

func TestSubstrateFlagChecks(t *testing.T) {
	changed := func(set ...string) func(string) bool {
		return func(f string) bool { return strings.Contains(" "+strings.Join(set, " ")+" ", " "+f+" ") }
	}
	if err := checkSubstrateFlags("docker", changed()); err != nil {
		t.Fatal(err)
	}
	if err := checkSubstrateFlags("docker", changed("runs-namespace")); err == nil {
		t.Fatal("docker took a k8s flag")
	}
	if err := checkSubstrateFlags("k8s", changed("internal-network")); err == nil {
		t.Fatal("k8s took a docker flag")
	}
	if err := checkSubstrateFlags("podman", changed()); err == nil {
		t.Fatal("unknown substrate accepted")
	}
	// Folder-only mode holds no sandbox: no relay, no network, no cluster flag, and --folder-root is its alone.
	if err := checkSubstrateFlags("folders", changed("folder-root")); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"relay-listen", "internal-network", "runs-namespace"} {
		if err := checkSubstrateFlags("folders", changed(f)); err == nil {
			t.Fatalf("folders took --%s", f)
		}
	}
	if err := checkSubstrateFlags("docker", changed("folder-root")); err == nil {
		t.Fatal("docker took --folder-root")
	}
	if checkArch("amd64") != nil || checkArch("") == nil || checkArch("arm64") != nil || checkArch("x86_64") == nil {
		t.Fatal("arch check")
	}
	if checkMaxPodLifetime(168*time.Hour) != nil || checkMaxPodLifetime(0) == nil || checkMaxPodLifetime(1500*time.Millisecond+time.Minute) == nil {
		t.Fatal("max pod lifetime check")
	}
}

// TestRunsNamespacesCheck: every --runs-namespace is dedicated and named once (design T5 §2.7).
func TestRunsNamespacesCheck(t *testing.T) {
	if err := checkRunsNamespaces([]string{"team-a", "team-b"}, "wardyn-runner"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		runs []string
		own  string
	}{
		{[]string{"team-a", "wardyn-runner"}, "wardyn-runner"},
		{[]string{"team-a", "team-a"}, "wardyn-runner"},
		{[]string{"team-a", ""}, "wardyn-runner"},
		{[]string{"team-a"}, ""},
	} {
		if err := checkRunsNamespaces(tc.runs, tc.own); err == nil {
			t.Errorf("--runs-namespace %q with runnerd in %q accepted", tc.runs, tc.own)
		}
	}
}

func TestOrgHTTPClientTrustsBundle(t *testing.T) {
	if c, err := orgHTTPClient(""); c != nil || err != nil {
		t.Fatalf("no bundle: %v %v", c, err)
	}
	if _, err := orgHTTPClient("not a certificate"); err == nil {
		t.Fatal("a bundle with no certificate accepted")
	}
}

// TestServeArchEnvRefusedOnDocker: WARDYN_RUNNERD_ARCH counts as --arch, so a Docker serve refuses it
// before reading any identity, as it refuses the flag.
func TestServeArchEnvRefusedOnDocker(t *testing.T) {
	t.Setenv(archEnv, "amd64")
	cmd := newServeCommand(nil)
	cmd.SetArgs([]string{"--org", "https://wardyn.example.com", "--state-dir", t.TempDir()})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), archEnv+" in the environment) applies only to --substrate=k8s") {
		t.Fatalf("docker serve with %s = %v, want the k8s-only refusal", archEnv, err)
	}
}

// TestDriveRootOnlyOnDocker: --drive-root binds drives through the docker driver,
// so another substrate refuses it rather than ignoring it.
func TestDriveRootOnlyOnDocker(t *testing.T) {
	changed := func(name string) bool { return name == "drive-root" }
	if err := checkSubstrateFlags("docker", changed); err != nil {
		t.Fatalf("docker refused --drive-root: %v", err)
	}
	for _, sub := range []string{"k8s", "folders"} {
		if err := checkSubstrateFlags(sub, changed); err == nil {
			t.Errorf("--substrate %s took --drive-root", sub)
		}
	}
}

// The org-session transport trusts the system roots plus the bundle, on TLS 1.2 or later.
func TestOrgHTTPClientRoots(t *testing.T) {
	ca := testCAPEM(t, "org-ca")
	want, err := x509.SystemCertPool()
	if err != nil {
		t.Fatal(err)
	}
	want.AppendCertsFromPEM([]byte(ca))
	c, err := orgHTTPClient(ca)
	if err != nil {
		t.Fatal(err)
	}
	tc := c.Transport.(*http.Transport).TLSClientConfig
	if !tc.RootCAs.Equal(want) || tc.MinVersion != tls.VersionTLS12 {
		t.Fatalf("org transport TLS = %+v; want the system roots plus the bundle and TLS 1.2", tc)
	}
}
