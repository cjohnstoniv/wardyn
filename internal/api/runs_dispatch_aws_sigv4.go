// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// AWS SigV4 re-signing at the proxy (WARDYN_AWS_SIGV4_AT_PROXY, on by default since 0.11.0).
//
// Off, both AWS sign-in lanes dispatch exactly what they did before it existed: the sandbox's
// SDK redeems the proxy-injected session for role credentials and signs with them itself, so
// the role credentials are resident. On, a lane whose AWS hosts the proxy can all re-sign
// (proxy.AWSSigV4Scope) dispatches a profile whose credential_process prints a placeholder key
// pair instead of the SSO profile and token cache, and no route to the sign-in hosts; the run's session grant is authored as before but handed to the proxy's
// re-signer (proxy.Config.AWSSigV4), never to the injector, so nothing in the sandbox can
// redeem it. A lane with a host the proxy cannot re-sign (a wildcard, a private endpoint, a
// test endpoint) stays on the path it had.

// ResolveAWSSigV4AtProxy reads WARDYN_AWS_SIGV4_AT_PROXY as the bool switches read theirs: off, false, 0 or no
// turns re-signing off, on, true, 1 or yes turns it on (trimmed, any case), and anything else, unset included,
// takes the default, on. Boot warns of a value it does not know (AWSSigV4AtProxyKnown).
func ResolveAWSSigV4AtProxy(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "off", "false", "0", "no":
		return false
	case "on", "true", "1", "yes":
		return true
	}
	return AWSSigV4AtProxyFlagDefault == "on"
}

// AWSSigV4AtProxyKnown is whether ResolveAWSSigV4AtProxy reads raw as written rather than taking the default
// for a value it does not know. Empty is known: it is the default.
func AWSSigV4AtProxyKnown(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "off", "false", "0", "no", "on", "true", "1", "yes":
		return true
	}
	return false
}

// AWSSigV4AtProxyFlagDefault is the default the boot flag advertises, and what an unrecognised value takes.
const AWSSigV4AtProxyFlagDefault = "on"

// ParseAWSSigV4Required reads WARDYN_AWS_SIGV4_REQUIRED: a comma list of placements, remote and local (trimmed,
// any case, blank items skipped), whose AWS lanes must be re-signed at the proxy. Empty is none. An item that is
// neither placement is an error naming it, so a mistyped list never boots as no list.
func ParseAWSSigV4Required(raw string) ([]types.Placement, error) {
	var out []types.Placement
	for item := range strings.SplitSeq(raw, ",") {
		item = strings.ToLower(strings.TrimSpace(item))
		if item == "" {
			continue
		}
		p := types.Placement(item)
		if !p.Valid() {
			return nil, fmt.Errorf("WARDYN_AWS_SIGV4_REQUIRED names %q, which is not a placement: use remote, local or remote,local", item)
		}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out, nil
}

// awsSigV4RequiredReason is the reason a run's refusal under WARDYN_AWS_SIGV4_REQUIRED carries on its run.create row.
const awsSigV4RequiredReason = "aws_sigv4_required"

// awsSigV4RequiredRefusal is the sentence refusing a run whose placement WARDYN_AWS_SIGV4_REQUIRED lists and
// whose AWS lane the proxy does not re-sign (why), or "" when the run may go on: the lane is re-signed, or the
// placement is not listed. A run with no placement is a remote one, as remotePlacement reads it.
func (s *Server) awsSigV4RequiredRefusal(run types.AgentRun, why awsSigV4Why) string {
	placement := run.Placement
	if placement == "" {
		placement = types.PlacementRemote
	}
	if why.Code == "" || !slices.Contains(s.cfg.AWSSigV4Required, placement) {
		return ""
	}
	return fmt.Sprintf("Runs on the %s placement must have their AWS requests signed at the proxy (WARDYN_AWS_SIGV4_REQUIRED), "+
		"and this run's AWS lane cannot be: %s. Nothing was started.", placement, why)
}

// awsSigV4RequiredAudit is the fields a refusal's run.create row carries beside its error.
func awsSigV4RequiredAudit(why awsSigV4Why) map[string]any {
	data := map[string]any{"reason": awsSigV4RequiredReason, "aws_signing_reason": why.Code}
	if why.Host != "" {
		data["aws_signing_host"] = why.Host
	}
	return data
}

// awsSigV4Hosts is the lane's hosts as the proxy re-signs them, and whether re-signing applies:
// the switch is on (with the proxy-side session it builds on, and no test endpoint), and every
// host is an exact AWS service host on port 443 the proxy can re-sign. One host it cannot
// re-sign keeps the whole lane on its old path: a lane is signed one way.
func (s *Server) awsSigV4Hosts(hosts []string) ([]string, bool) {
	out, why := s.awsSigV4Lane(hosts)
	return out, why.Code == ""
}

// awsSigV4Why is why a lane keeps its old path: a code a run's audit row records (run.bedrock.configure,
// run.aws_cli.configure), and the host it is about, if any. The zero value is a re-signed lane.
type awsSigV4Why struct{ Code, Host string }

const (
	awsSigV4WhyOff               = "off"
	awsSigV4WhySSOProxyInjectOff = "sso_proxy_inject_off"
	awsSigV4WhyEndpointOverride  = "endpoint_override"
	awsSigV4WhyNoAWSHost         = "no_aws_host"
	awsSigV4WhyPort              = "port"
	awsSigV4WhyUnsignedHost      = "unsigned_host"
)

// String is the reason as setup's operator warning says it.
func (w awsSigV4Why) String() string {
	switch w.Code {
	case awsSigV4WhyOff:
		return "WARDYN_AWS_SIGV4_AT_PROXY is off"
	case awsSigV4WhySSOProxyInjectOff:
		return "WARDYN_AWS_SSO_PROXY_INJECT is off"
	case awsSigV4WhyEndpointOverride:
		return "WARDYN_AWS_SSO_ENDPOINT_OVERRIDE is set"
	case awsSigV4WhyNoAWSHost:
		return "the lane names no AWS host"
	case awsSigV4WhyPort:
		return w.Host + " is not on port 443"
	case awsSigV4WhyUnsignedHost:
		return "the proxy cannot sign for " + w.Host
	}
	return ""
}

// awsSigningAudit is the fields a run's audit row carries for the lane's choice: whether dispatch set it
// up to sign at the proxy or to get role credentials in the sandbox, and why not at the proxy. Recorded
// from the decision that staged the files, so the row says how this run was set up, never what today's
// settings would do.
func awsSigningAudit(data map[string]any, why awsSigV4Why) {
	if why.Code == "" {
		data["aws_signing"] = "proxy"
		return
	}
	data["aws_signing"] = "sandbox"
	data["aws_signing_reason"] = why.Code
	if why.Host != "" {
		data["aws_signing_host"] = why.Host
	}
}

// awsSigV4Lane is awsSigV4Hosts with the reason a lane keeps its old path: the zero awsSigV4Why
// when it is re-signed, else the first thing that keeps it.
func (s *Server) awsSigV4Lane(hosts []string) ([]string, awsSigV4Why) {
	switch {
	case !s.cfg.AWSSigV4AtProxy:
		return nil, awsSigV4Why{Code: awsSigV4WhyOff}
	case !s.cfg.AWSSSOProxyInject:
		return nil, awsSigV4Why{Code: awsSigV4WhySSOProxyInjectOff}
	case s.cfg.AWSSSOEndpointOverride != "":
		return nil, awsSigV4Why{Code: awsSigV4WhyEndpointOverride}
	case len(hosts) == 0:
		return nil, awsSigV4Why{Code: awsSigV4WhyNoAWSHost}
	}
	out := make([]string, 0, len(hosts))
	for _, h := range hosts {
		host := strings.ToLower(strings.TrimSpace(h))
		if hh, port, err := net.SplitHostPort(host); err == nil {
			if port != "443" {
				return nil, awsSigV4Why{Code: awsSigV4WhyPort, Host: h}
			}
			host = hh
		}
		host = strings.TrimSuffix(host, ".")
		if _, _, ok := proxy.AWSSigV4Scope(host); !ok {
			return nil, awsSigV4Why{Code: awsSigV4WhyUnsignedHost, Host: host}
		}
		if !slices.Contains(out, host) {
			out = append(out, host)
		}
	}
	return out, awsSigV4Why{}
}

// awsSigV4CredentialFile is the file, beside ~/.aws/config, that holds the placeholder pair in
// the process-credential shape.
const awsSigV4CredentialFile = "wardyn-placeholder-credentials.json"

// awsSigV4ConfigFileContents is a re-signed lane's ~/.aws/config: the one profile, whose
// credential_process prints the placeholder pair the SDK signs with (the proxy replaces the
// signature on every request), and the Region when the lane names one. A process credential
// rather than environment keys, so the profile still decides, as it does on the SSO lane.
func awsSigV4ConfigFileContents(region string) string {
	cfg := fmt.Sprintf("[profile %s]\ncredential_process = cat %s/%s\noutput = json\n", awsSSOProfileName, sandboxAWSDir, awsSigV4CredentialFile)
	if region != "" {
		cfg += "region = " + region + "\n"
	}
	return cfg
}

// awsSigV4CredentialFileContents is the placeholder pair as a credential_process prints it.
func awsSigV4CredentialFileContents() string {
	b, _ := json.Marshal(map[string]any{"Version": 1,
		"AccessKeyId": proxy.AWSSigV4PlaceholderAccessKeyID, "SecretAccessKey": proxy.AWSSigV4PlaceholderSecretAccessKey})
	return string(b)
}

// stageAWSSigV4Files is the sandbox side of a re-signed lane: stageAWSSSOFiles's profile with
// the placeholder in place of the SSO session, and no token cache.
func stageAWSSigV4Files(env map[string]string, region string) {
	env[envAWSConfigFile] = sandboxAWSDir + "/config"
	env[envAWSSharedCredsFile] = sandboxAWSDir + "/credentials"
	env[envAWSProfile] = awsSSOProfileName
	env[awsSSOConfigEnvVar] = encodeArtifactConfig(map[string]string{".aws/config": awsSigV4ConfigFileContents(region),
		".aws/" + awsSigV4CredentialFile: awsSigV4CredentialFileContents()})
}
