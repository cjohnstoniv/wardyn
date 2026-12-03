// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// With WARDYN_AWS_SIGV4_AT_PROXY on, each AWS sign-in lane dispatches a placeholder key pair
// and hands its session grant to the proxy's re-signer: no ~/.aws, no route to the sign-in
// hosts, no injection rule or MITM entry on the portal. The config loads in this tree's proxy.
func TestAWSSigV4On_LanesDispatchThePlaceholder(t *testing.T) {
	on := func(c *Config) { c.AWSSigV4AtProxy = true }
	for _, tc := range []struct {
		name, portal, region string
		dispatch             func(*testing.T, func(*Config)) runner.SandboxSpec
		account, role        string
		hosts                []string
	}{
		{"bedrock_sso", "portal.sso.us-east-1.amazonaws.com", "", dispatchBedrockSSORun,
			createRenewalBlob().AccountID, createRenewalBlob().RoleName,
			[]string{"bedrock-runtime.us-east-1.amazonaws.com", "bedrock.us-east-1.amazonaws.com"}},
		{"aws_cli", "portal.sso." + cliAWSRow().SSORegion + ".amazonaws.com", cliAWSRow().Region, dispatchAWSCLIRun,
			cliAWSRow().AccountID, cliAWSRow().RoleName, []string{"sts.eu-west-2.amazonaws.com"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := tc.dispatch(t, on)
			pc := spec.ProxyConfig
			g := pc.AWSSigV4
			if g == nil {
				t.Fatal("no aws_sigv4 grant with the switch on")
			}
			if g.GrantID == uuid.Nil || g.PortalHost != tc.portal || g.AccountID != tc.account || g.RoleName != tc.role || !slices.Equal(g.Hosts, tc.hosts) {
				t.Fatalf("aws_sigv4 = %+v, want portal %s account %s role %s hosts %v", *g, tc.portal, tc.account, tc.role, tc.hosts)
			}
			for _, in := range pc.Injection {
				if in.GrantID == g.GrantID || strings.HasPrefix(in.Rule.Host, "portal.sso.") {
					t.Fatalf("the session grant is also an injection rule on %s: the sandbox could redeem it", in.Rule.Host)
				}
			}
			for _, h := range append(slices.Clone(pc.MITMHosts), pc.Policy.AllowedDomains...) {
				if strings.Contains(h, "portal.sso.") || strings.Contains(h, "oidc.") {
					t.Fatalf("a sign-in host is reachable or terminated: %q", h)
				}
			}
			if spec.Env[envAWSProfile] != awsSSOProfileName {
				t.Fatalf("AWS_PROFILE = %q, want %q", spec.Env[envAWSProfile], awsSSOProfileName)
			}
			files := decodeSSOFiles(t, spec.Env[awsSSOConfigEnvVar])
			if len(files) != 2 || files[".aws/config"] != awsSigV4ConfigFileContents(tc.region) ||
				files[".aws/"+awsSigV4CredentialFile] != awsSigV4CredentialFileContents() {
				t.Fatalf("staged ~/.aws = %q, want only the placeholder profile and its credential file", files)
			}
			cfg := files[".aws/config"]
			if !strings.Contains(cfg, "credential_process = cat "+sandboxAWSDir+"/"+awsSigV4CredentialFile+"\n") ||
				strings.Contains(cfg, "sso_") || (tc.region != "" && !strings.Contains(cfg, "region = "+tc.region+"\n")) {
				t.Fatalf("~/.aws/config does not hold just the placeholder profile:\n%s", cfg)
			}
			pc.ControlPlaneURL = "http://127.0.0.1:8080" // the fixture's in-cluster name is refused as plain http
			raw, err := runner.BuildProxyConfig(spec.RunID, pc, runner.ProxyListenPort)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := proxy.LoadConfigBytes(raw); err != nil {
				t.Fatalf("the dispatched config does not load in this proxy: %v", err)
			}
		})
	}
}

// The switch applies only where it can: off, with the session in the sandbox, against a test
// endpoint, or with a host the proxy cannot re-sign, the lane keeps its old path.
func TestAWSSigV4Hosts(t *testing.T) {
	on := Config{AWSSigV4AtProxy: true, AWSSSOProxyInject: true}
	for _, tc := range []struct {
		name  string
		cfg   Config
		hosts []string
		want  []string
	}{
		{"on", on, []string{"bedrock-runtime.us-east-1.amazonaws.com", "Bedrock.us-east-1.amazonaws.com:443", "bedrock-runtime.us-east-1.amazonaws.com."},
			[]string{"bedrock-runtime.us-east-1.amazonaws.com", "bedrock.us-east-1.amazonaws.com"}},
		{"switch off", Config{AWSSSOProxyInject: true}, []string{"sts.amazonaws.com"}, nil},
		{"session in the sandbox", Config{AWSSigV4AtProxy: true}, []string{"sts.amazonaws.com"}, nil},
		{"test endpoint", Config{AWSSigV4AtProxy: true, AWSSSOProxyInject: true, AWSSSOEndpointOverride: "http://fake:8090"}, []string{"sts.amazonaws.com"}, nil},
		{"wildcard", on, []string{"sts.amazonaws.com", "*.s3.us-east-1.amazonaws.com"}, nil},
		{"another port", on, []string{"s3.us-east-1.amazonaws.com:8443"}, nil},
		{"private endpoint", on, []string{"vpce-1.bedrock-runtime.us-east-1.vpce.amazonaws.com"}, nil},
		{"bedrock PrivateLink endpoint", on, []string{"bedrock.us-east-1.amazonaws.com", "vpce-0123456789abcdef0-lj2wisx3.bedrock-runtime.us-east-1.vpce.amazonaws.com"},
			[]string{"bedrock.us-east-1.amazonaws.com", "vpce-0123456789abcdef0-lj2wisx3.bedrock-runtime.us-east-1.vpce.amazonaws.com"}},
		{"GovCloud PrivateLink endpoint keeps the lane", on, []string{"bedrock.us-east-1.amazonaws.com", "vpce-0123456789abcdef0.bedrock-runtime.us-gov-west-1.vpce.amazonaws.com"}, nil},
		{"sts private endpoint", on, []string{"sts.us-east-1.amazonaws.com", "vpce-1a2b-c3d4.sts.us-east-1.vpce.amazonaws.com"}, nil},
		{"sts dual-stack", on, []string{"sts.us-east-1.api.aws"}, nil},
		{"sts fips", on, []string{"sts-fips.us-east-1.amazonaws.com"}, []string{"sts-fips.us-east-1.amazonaws.com"}},
		{"no hosts", on, nil, nil},
	} {
		s := &Server{cfg: tc.cfg}
		got, ok := s.awsSigV4Hosts(tc.hosts)
		if ok != (tc.want != nil) || !slices.Equal(got, tc.want) {
			t.Errorf("%s: awsSigV4Hosts = %v %v, want %v", tc.name, got, ok, tc.want)
		}
	}
}

func TestResolveAWSSigV4AtProxy(t *testing.T) {
	for raw, want := range map[string]bool{"": true, "off": false, " OFF ": false, "false": false, "0": false, "no": false, " No ": false,
		"nonsense": true, "on": true, " ON ": true, "true": true, "1": true, "yes": true} {
		if got := ResolveAWSSigV4AtProxy(raw); got != want {
			t.Errorf("ResolveAWSSigV4AtProxy(%q) = %v, want %v", raw, got, want)
		}
	}
	for raw, want := range map[string]bool{"": true, " Off ": true, "no": true, "YES": true, "1": true, "nonsense": false, "of": false, "disabled": false} {
		if got := AWSSigV4AtProxyKnown(raw); got != want {
			t.Errorf("AWSSigV4AtProxyKnown(%q) = %v, want %v", raw, got, want)
		}
	}
	if AWSSigV4AtProxyFlagDefault != "on" || !ResolveAWSSigV4AtProxy(AWSSigV4AtProxyFlagDefault) {
		t.Fatal("the switch's default must be on")
	}
}

// The profile's credential_process, run by a shell as the AWS SDKs and the CLI run it over the
// staged files, prints the placeholder pair in the process-credential shape.
func TestAWSSigV4ConfigFile_ProcessPrintsThePlaceholder(t *testing.T) {
	cfg := awsSigV4ConfigFileContents("eu-west-2")
	_, rest, ok := strings.Cut(cfg, "credential_process = ")
	if !ok {
		t.Fatalf("no credential_process:\n%s", cfg)
	}
	cmd, _, _ := strings.Cut(rest, "\n")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, awsSigV4CredentialFile), []byte(awsSigV4CredentialFileContents()), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("sh", "-c", strings.ReplaceAll(cmd, sandboxAWSDir, dir)).Output()
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Version         int
		AccessKeyID     string `json:"AccessKeyId"`
		SecretAccessKey string
	}
	if err := json.Unmarshal(out, &got); err != nil || got.Version != 1 ||
		got.AccessKeyID != proxy.AWSSigV4PlaceholderAccessKeyID || got.SecretAccessKey != proxy.AWSSigV4PlaceholderSecretAccessKey {
		t.Fatalf("credential_process printed %q (%v)", out, err)
	}
}

// With the switch on, setup warns of each AWS sign-in provider whose lane is not re-signed and
// says why; a re-signed one, a key provider and the switch off say nothing.
func TestAWSSigV4FallbackChecks(t *testing.T) {
	public, private, generated, key := brSSOProvider(), brSSOProvider(), brSSOProvider(), brBearerProvider()
	private.ID, private.Name, private.Bedrock.BaseURL = "bedrock-glued", "Glued endpoint", brBaseURL
	generated.ID, generated.Bedrock.BaseURL = "bedrock-vpce", "https://vpce-0123456789abcdef0-lj2wisx3.bedrock-runtime.us-west-2.vpce.amazonaws.com"
	sc := types.SiteConfig{ModelProviders: &types.ModelProviders{Providers: []types.ModelProvider{public, private, generated, key}}}
	var mp []SetupModelProvider
	for _, p := range sc.ModelProviders.Providers {
		mp = append(mp, SetupModelProvider{ID: p.ID, Kind: string(p.Kind)})
	}
	s := &Server{cfg: Config{AWSSigV4AtProxy: true, AWSSSOProxyInject: true}}
	got := s.awsSigV4FallbackChecks(sc, mp)
	if len(got) != 1 || got[0].ID != "aws_sigv4_fallback:bedrock-glued" || got[0].Status != "warn" ||
		got[0].Label != "AWS signing at the proxy: Glued endpoint" ||
		!strings.HasSuffix(got[0].Detail, "the proxy cannot sign for vpce-1.bedrock-runtime.us-west-2.vpce.amazonaws.com.") {
		t.Fatalf("checks = %+v, want one warn for the glued endpoint naming its host", got)
	}
	s.cfg.AWSSSOEndpointOverride = "http://fake:8090"
	if got := s.awsSigV4FallbackChecks(sc, mp); len(got) != 3 || !strings.HasSuffix(got[0].Detail, "WARDYN_AWS_SSO_ENDPOINT_OVERRIDE is set.") {
		t.Fatalf("with the test endpoint, checks = %+v, want the three sign-in providers and the reason", got)
	}
	s.cfg = Config{AWSSSOProxyInject: true}
	if got := s.awsSigV4FallbackChecks(sc, mp); len(got) != 0 {
		t.Fatalf("switch off: checks = %+v, want none", got)
	}
}

// Each AWS sign-in lane's audit row says how dispatch set this run up, at the proxy or with role
// credentials in the sandbox, and why not at the proxy: run.bedrock.configure and run.aws_cli.configure,
// whose target is the component.
func TestAWSSigV4LanesAuditTheirSigning(t *testing.T) {
	for _, lane := range []struct {
		action, target string
		dispatch       func(*testing.T, func(*Config)) runner.SandboxSpec
	}{{"run.bedrock.configure", "", dispatchBedrockSSORun}, {"run.aws_cli.configure", cliAWSID, dispatchAWSCLIRun}} {
		for _, tc := range []struct {
			name    string
			on      bool
			signing string
			reason  any
		}{{"on", true, "proxy", nil}, {"off", false, "sandbox", awsSigV4WhyOff}} {
			t.Run(lane.action+"/"+tc.name, func(t *testing.T) {
				rec := &recRecorder{}
				lane.dispatch(t, func(c *Config) { c.AWSSigV4AtProxy, c.Audit = tc.on, rec })
				var rows []map[string]any
				for _, ev := range rec.snapshot() {
					if ev.Action != lane.action {
						continue
					}
					if lane.target != "" && ev.Target != lane.target {
						t.Errorf("%s target = %q, want %q", lane.action, ev.Target, lane.target)
					}
					var d map[string]any
					if err := json.Unmarshal(ev.Data, &d); err != nil {
						t.Fatal(err)
					}
					rows = append(rows, d)
				}
				if len(rows) != 1 || rows[0]["aws_signing"] != tc.signing || rows[0]["aws_signing_reason"] != tc.reason {
					t.Fatalf("%s rows = %v, want one with aws_signing %s, reason %v", lane.action, rows, tc.signing, tc.reason)
				}
			})
		}
	}
}

// The reason a lane keeps its old path is a code and the host it is about; setup says it in words.
func TestAWSSigV4LaneReasons(t *testing.T) {
	on := Config{AWSSigV4AtProxy: true, AWSSSOProxyInject: true}
	for _, tc := range []struct {
		cfg   Config
		hosts []string
		want  awsSigV4Why
		text  string
	}{
		{on, []string{"sts.amazonaws.com"}, awsSigV4Why{}, ""},
		{Config{AWSSSOProxyInject: true}, []string{"sts.amazonaws.com"}, awsSigV4Why{Code: awsSigV4WhyOff}, "WARDYN_AWS_SIGV4_AT_PROXY is off"},
		{Config{AWSSigV4AtProxy: true}, []string{"sts.amazonaws.com"}, awsSigV4Why{Code: awsSigV4WhySSOProxyInjectOff}, "WARDYN_AWS_SSO_PROXY_INJECT is off"},
		{Config{AWSSigV4AtProxy: true, AWSSSOProxyInject: true, AWSSSOEndpointOverride: "http://fake:8090"}, []string{"sts.amazonaws.com"},
			awsSigV4Why{Code: awsSigV4WhyEndpointOverride}, "WARDYN_AWS_SSO_ENDPOINT_OVERRIDE is set"},
		{on, nil, awsSigV4Why{Code: awsSigV4WhyNoAWSHost}, "the lane names no AWS host"},
		{on, []string{"s3.us-east-1.amazonaws.com:8443"}, awsSigV4Why{Code: awsSigV4WhyPort, Host: "s3.us-east-1.amazonaws.com:8443"},
			"s3.us-east-1.amazonaws.com:8443 is not on port 443"},
		{on, []string{"sts.amazonaws.com", "Bedrock.Corp.Example.com"}, awsSigV4Why{Code: awsSigV4WhyUnsignedHost, Host: "bedrock.corp.example.com"},
			"the proxy cannot sign for bedrock.corp.example.com"},
	} {
		s := &Server{cfg: tc.cfg}
		if _, got := s.awsSigV4Lane(tc.hosts); got != tc.want || got.String() != tc.text {
			t.Errorf("awsSigV4Lane(%v) = %+v %q, want %+v %q", tc.hosts, got, got.String(), tc.want, tc.text)
		}
		data := map[string]any{}
		awsSigningAudit(data, tc.want)
		want := map[string]any{"aws_signing": "proxy"}
		if tc.want.Code != "" {
			want = map[string]any{"aws_signing": "sandbox", "aws_signing_reason": tc.want.Code}
			if tc.want.Host != "" {
				want["aws_signing_host"] = tc.want.Host
			}
		}
		if !maps.Equal(data, want) {
			t.Errorf("awsSigningAudit(%+v) = %v, want %v", tc.want, data, want)
		}
	}
}
