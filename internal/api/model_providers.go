// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Model providers: the admin-written records that say which kinds of model
// credential this deployment supports, where each one sends requests and which
// harnesses may use it. This file owns the write boundary every door runs —
// normalization, validation and the server-owned UID. Configuration ONLY: no
// credential is ever read or written here, and nothing at run create or
// dispatch reads these records yet, so a nil block changes nothing.
package api

import (
	"cmp"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// mp400* — the refusal bodies this file writes, held
// as constants for the reason agent_providers.go gives for its own.
const (
	mp400ID           = "model_providers[%d].id: %q is not a provider id — lowercase letters, digits and ._- , at most 64 characters"
	mp400DupID        = "model_providers: id %q is not unique"
	mp400Kind         = "model_providers[%d].kind: %q is not a model-provider kind — want one of: %s"
	mp400Name         = "model_providers: %q: name must be at most %d characters, with no control characters"
	mp400BaseURLNeed  = "model_providers: %q: base_url is required for a custom_endpoint provider — it is where every request goes"
	mp400BaseURLBR    = "model_providers: %q: a Bedrock provider's address is bedrock.base_url, not base_url"
	mp400BaseURL      = "model_providers: %q: base_url: %w"
	mp400AuthUnused   = "model_providers: %q: auth applies only to a custom_endpoint provider — every other kind sends each person's credential the vendor's own way"
	mp400Header       = "model_providers: %q: %s: %q is not a valid HTTP header name"
	mp400Format       = "model_providers: %q: %s: %w"
	mp400BRNeed       = "model_providers: %q: a %s provider needs bedrock.region"
	mp400BRUnused     = "model_providers: %q: bedrock applies only to the bedrock_sso and bedrock_bearer kinds"
	mp400Region       = "model_providers: %q: bedrock.region %q is not an AWS region"
	mp400BRBaseURL    = "model_providers: %q: bedrock.base_url: %w"
	mp400StartURLNeed = "model_providers: %q: bedrock.sso_start_url is required for a bedrock_sso provider — it is what makes each person's sign-in one click"
	mp400StartURL     = "model_providers: %q: bedrock.sso_start_url: %w"
	mp400SSOUnused    = "model_providers: %q: bedrock.sso_start_url, sso_account_id and sso_role_name apply only to a bedrock_sso provider"
	mp400PinPair      = "model_providers: %q: bedrock.sso_account_id and sso_role_name are set together or not at all — pinning the account alone still leaves the role picked for whoever signs in"
	mp400AccountID    = "model_providers: %q: bedrock.sso_account_id must be a 12-digit AWS account id"
	mp400RoleName     = "model_providers: %q: bedrock.sso_role_name must be an IAM role name — letters, digits and +=,.@_- , at most 64 characters"
	mp400Incompatible = "model_providers: %q: %s"
	mp400Harness      = "model_providers: %q: %q is not an agent Wardyn can wire a model provider for — want one of: %s"
	mp400HarnessDup   = "model_providers: %q: %q is listed twice under harnesses"
	mp400ModelNeed    = "model_providers: %q: %s: model is required on a Bedrock provider — an inference profile id"
	mp400Model        = "model_providers: %q: %s: model %q is not a model id — letters, digits and ._:/@+[]- , at most 256 characters"
	mp400EndpointOnly = "model_providers: %q: %s: path, auth_header and auth_format apply only to a custom_endpoint provider"
	mp400Path         = "model_providers: %q: %s: path %q must start with a single / and carry no query, fragment, backslash, whitespace or .. segment"
	mp400SignInImage  = "model_providers: %q: Claude subscriptions need the Claude Code sign-in image, which this install hasn't built yet. See Operations → Claude sign-in image."
	// The local_model rules (#2957).
	mp400LocalBaseURLNeed = "model_providers: %q: base_url is required for a local_model provider — the model server's address, such as http://host.docker.internal:11434"
	mp400LocalPath        = "model_providers: %q: a local_model base_url is the server's root, scheme://host:port with no path — runs reach only the server's own inference routes"
	mp400LocalLoopback    = "model_providers: %q: base_url %q names the proxy's own loopback, not the machine the model server runs on — use host.docker.internal on a laptop, or the node's address"
	mp400LocalNeed        = "model_providers: %q: a local_model provider needs local.models — the exact model names its runs may use"
	mp400LocalUnused      = "model_providers: %q: local applies only to a local_model provider"
	mp400LocalCleartext   = "model_providers: %q: base_url %q would send the token unencrypted — use https:// to send a token off this machine (plain http with auth is for host.docker.internal, gateway.docker.internal or a 10/8, 172.16/12, 192.168/16 or 100.64/10 address)"
	mp400LocalModels      = "model_providers: %q: local.models may list at most %d models"
	mp400LocalModel       = "model_providers: %q: local.models: %q is not a model name a run may use — letters, digits and ._:@+[]- , no \"/\" (a registry or namespace) and no cloud tag"
	mp400LocalModelDup    = "model_providers: %q: local.models lists %q twice"
	mp400LocalBound       = "model_providers: %q: local.%s must be between 0 (the default, %d) and %d"
	mp400LocalLaptopHost  = "model_providers: %q: local.allow_on_laptop_runners needs base_url on " + types.LaptopModelHost + " — the model server on the runner's own computer"
	mp400LocalHarness     = "model_providers: %q: %s: model must be one of local.models — it is the model this agent asks for"
	// The laptop gateway rules.
	mp400LaptopGatewayKind     = "model_providers: %q: allow_person_credential_on_laptop_runners is for anthropic_api_key, openai_api_key and custom_endpoint providers, not %s (a local_model provider has local.allow_on_laptop_runners)"
	mp400LaptopGatewayBaseURL  = "model_providers: %q: allow_person_credential_on_laptop_runners needs a base_url: it allows the organisation's gateway, not the vendor"
	mp400LaptopGatewayIdentity = "model_providers: %q: allow_person_credential_on_laptop_runners cannot be set with gateway_identity: the run identity is never sent to a person's runner"
	// The gateway identity rules.
	mp400GatewayKind          = "model_providers: %q: gateway_identity is not available for %s providers"
	mp400GatewayBaseURL       = "model_providers: %q: gateway_identity needs a base_url, or the token would go to the vendor"
	mp400GatewayAddress       = "model_providers: %q: gateway_identity needs a base_url with a valid port and no dot segment in its path"
	mp400GatewayAudience      = "model_providers: %q: gateway_identity: audience is required"
	mp400GatewayAudienceForm  = "model_providers: %q: gateway_identity: audience must be at most %d bytes, with no control characters"
	mp400GatewayLifetime      = "model_providers: %q: gateway_identity: token_lifetime_seconds must be between %d and %d"
	mp400GatewayInspection    = "model_providers: %q: gateway_identity: inspection must be empty (Wardyn checks prompts) or %q (this gateway checks them)"
	mp400GatewayInspectionBR  = "model_providers: %q: gateway_identity: inspection is not available for a Bedrock provider; the run's policy alone decides how Wardyn checks its prompts"
	mp400GatewayAudienceDup   = "model_providers: %q: gateway_identity.audience %q is already used by provider %q for a different address; use a different one for each"
	mp400GatewayAudienceMoved = "model_providers: %q: moved to a new address, so gateway_identity.audience can't stay the same: use a different one, or save with identity off first"
)

// maxLocalModels bounds a local_model provider's allowlist; maxLocalBound
// bounds each of its request caps.
const (
	maxLocalModels    = 64
	maxLocalBound     = 1 << 20
	maxLocalKeepAlive = 24 * 60 * 60
)

// Name is the one free-text field on a record a member reads; bounded so a
// picker row stays a row.
const maxModelProviderName = 100

// Default header scheme of a custom endpoint when the admin names none — the
// editor's own defaults, written onto the record so a later explicit
// "Authorization" is not mistaken for an address or scheme change.
const (
	defaultEndpointAuthHeader = "Authorization"
	defaultEndpointAuthFormat = "Bearer %s"
)

// modelProviderIDPattern is a provider id's grammar. No ":" (which an
// integration id may carry): the audit writes a provider id into
// "<harness>:<id>" and "<id>:<account>/<role>", which a colon would make
// ambiguous.
var modelProviderIDPattern = regexp.MustCompile(`^[a-z0-9._-]{1,64}$`)

// iamRoleName is a pinned role's real grammar; the account half is awssso_pin.go's
// awsAccountID. Both fields are baked VERBATIM into every Bedrock SSO run's
// generated ~/.aws/config INI (awsSSOConfigFileContents), so the write boundary
// holds them to what AWS actually accepts rather than merely to "non-empty" — a
// newline in either would otherwise smuggle extra keys into that file.
var iamRoleName = regexp.MustCompile(`^[A-Za-z0-9+=,.@_-]{1,64}$`)

// modelIDPattern admits every model id shape the two harnesses take: vendor ids
// ("claude-sonnet-4-5[1m]", "gpt-5-codex"), Bedrock inference-profile ids and
// ARNs (":" and "/"). It excludes quotes, whitespace and control characters
// because the value is written into an environment variable and into Codex's
// config.toml at prep.
var modelIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:/@+\[\]-]{1,256}$`)

// providerPublicHosts is the vendor host each kind's base URL re-points — rule
// 5's "must not equal the public provider host". A custom endpoint serves both
// dialects, so it is held against both.
func providerPublicHosts(k types.ModelProviderKind) []string {
	switch k {
	case types.ModelProviderAnthropicSubscription, types.ModelProviderAnthropicAPIKey:
		return []string{"api.anthropic.com"}
	case types.ModelProviderOpenAIAPIKey:
		return []string{"api.openai.com"}
	case types.ModelProviderCustomEndpoint, types.ModelProviderLocalModel:
		return []string{"api.anthropic.com", "api.openai.com"}
	}
	return nil
}

// modelProviderRows is the stored providers, or nil.
func modelProviderRows(sc types.SiteConfig) []types.ModelProvider {
	if sc.ModelProviders == nil {
		return nil
	}
	return sc.ModelProviders.Providers
}

// modelProviderByID returns the provider named id, and whether one exists.
func modelProviderByID(block *types.ModelProviders, id string) (types.ModelProvider, bool) {
	if block != nil {
		for _, p := range block.Providers {
			if p.ID == id {
				return p, true
			}
		}
	}
	return types.ModelProvider{}, false
}

// enabledModelProviderCount is site_config.write's count of providers that are
// not turned off.
func enabledModelProviderCount(sc types.SiteConfig) int {
	n := 0
	for _, p := range modelProviderRows(sc) {
		if !p.Disabled {
			n++
		}
	}
	return n
}

// normalizeModelProviders canonicalizes a block on its way to storage and
// returns nil for an EMPTY one, which is what makes {} the clear form. Only
// whitespace and a trailing "/" are trimmed — ids and kinds have exact grammars
// and an off-case value is refused, never rewritten — and a custom endpoint with
// no header scheme is given the default one.
func normalizeModelProviders(p *types.ModelProviders) *types.ModelProviders {
	if p == nil {
		return nil
	}
	for i := range p.Providers {
		mp := &p.Providers[i]
		mp.ID, mp.Name = strings.TrimSpace(mp.ID), strings.TrimSpace(mp.Name)
		mp.BaseURL = strings.TrimSuffix(strings.TrimSpace(mp.BaseURL), "/")
		if mp.Bedrock != nil {
			b := mp.Bedrock
			b.Region, b.SSOStartURL = strings.TrimSpace(b.Region), strings.TrimSpace(b.SSOStartURL)
			b.BaseURL = strings.TrimSuffix(strings.TrimSpace(b.BaseURL), "/")
			b.SSOAccountID, b.SSORoleName = strings.TrimSpace(b.SSOAccountID), strings.TrimSpace(b.SSORoleName)
		}
		if mp.Azure != nil {
			mp.Azure.Endpoint, mp.Azure.Route = normalizeAzureEndpoint(mp.Azure.Endpoint), strings.TrimSpace(mp.Azure.Route)
		}
		normalizeProviderOIDC(mp.OIDC)
		normalizeProviderHeaders(mp)
		normalizeProviderPathPrefixes(mp)
		normalizeProviderAliasHosts(mp)
		normalizeProviderInferencePaths(mp)
		if mp.Kind == types.ModelProviderCustomEndpoint {
			if mp.Auth == nil {
				mp.Auth = &types.ProviderAuth{}
			}
			mp.Auth.Header = cmp.Or(strings.TrimSpace(mp.Auth.Header), defaultEndpointAuthHeader)
			mp.Auth.Format = cmp.Or(strings.TrimSpace(mp.Auth.Format), defaultEndpointAuthFormat)
		}
		// A local model server takes no token unless the admin says how to send one.
		if mp.Kind == types.ModelProviderLocalModel && mp.Auth != nil {
			mp.Auth.Header = cmp.Or(strings.TrimSpace(mp.Auth.Header), defaultEndpointAuthHeader)
			mp.Auth.Format = cmp.Or(strings.TrimSpace(mp.Auth.Format), defaultEndpointAuthFormat)
		}
		if mp.GatewayIdentity != nil {
			mp.GatewayIdentity.Audience = strings.TrimSpace(mp.GatewayIdentity.Audience)
		}
		if mp.Local != nil {
			for j := range mp.Local.Models {
				mp.Local.Models[j] = strings.TrimSpace(mp.Local.Models[j])
			}
		}
		normalizeProviderModels(mp)
		normalizeProviderDeployments(mp)
		for j := range mp.Harnesses {
			h := &mp.Harnesses[j]
			h.Harness, h.Model, h.Path = strings.TrimSpace(h.Harness), strings.TrimSpace(h.Model), strings.TrimSpace(h.Path)
			h.FastModel = strings.TrimSpace(h.FastModel)
			h.AuthHeader, h.AuthFormat = strings.TrimSpace(h.AuthHeader), strings.TrimSpace(h.AuthFormat)
		}
	}
	if p.Empty() {
		return nil
	}
	return p
}

// assignModelProviderUIDs gives each provider the UID its id holds in the stored
// block, or a freshly minted one. The UID is server-owned because every person's
// credential for the provider will be stored under it: a client that could
// choose one could aim a new provider at credentials given for another. Minted
// at random, so a deleted provider's UID is never reissued.
//
// A KIND change mints a fresh UID too: a credential was given for one kind of
// destination, and keeping the UID would let an anthropic_api_key provider
// become a custom_endpoint and send people's stored keys somewhere new. The old
// UID's credentials then belong to no provider.
func assignModelProviderUIDs(block, stored *types.ModelProviders) {
	if block == nil {
		return
	}
	held := map[string]types.ModelProvider{}
	if stored != nil {
		for _, p := range stored.Providers {
			held[p.ID] = p
		}
	}
	for i := range block.Providers {
		p := &block.Providers[i]
		p.UID = ""
		if old, ok := held[p.ID]; ok && old.Kind == p.Kind {
			p.UID = old.UID
		}
		p.UID = cmp.Or(p.UID, uuid.NewString())
	}
}

// validateModelProviders is the ONE write-boundary gate every door runs. A nil
// block is valid (today's behaviour), so the unconfigured case costs nothing.
// env is the server state it reads: validateProviderBedrock's test-endpoint
// switch, and the azure_foundry rules' Entra login, InternalHosts and resolver.
// The warnings are advisories the door reports beside its success response
// (model_provider_warnings); they come back only for a valid block.
func validateModelProviders(p *types.ModelProviders, env providerWriteEnv) ([]string, error) {
	if p == nil {
		return nil, nil
	}
	seen := map[string]bool{}
	for i, mp := range p.Providers {
		if !modelProviderIDPattern.MatchString(mp.ID) {
			return nil, fmt.Errorf(mp400ID, i, mp.ID)
		}
		if seen[mp.ID] {
			return nil, fmt.Errorf(mp400DupID, mp.ID)
		}
		seen[mp.ID] = true
		if !mp.Kind.Valid() {
			return nil, fmt.Errorf(mp400Kind, i, string(mp.Kind), strings.Join(types.ClosedModelProviderKindList(), ", "))
		}
		if utf8.RuneCountInString(mp.Name) > maxModelProviderName || strings.ContainsFunc(mp.Name, unicode.IsControl) {
			return nil, fmt.Errorf(mp400Name, mp.ID, maxModelProviderName)
		}
		if err := validateProviderAzure(mp, env); err != nil {
			return nil, err
		}
		headersCheck := validateProviderHeaders
		if env.SkipHeaders {
			headersCheck = func(types.ModelProvider) error { return nil }
		}
		for _, check := range []func(types.ModelProvider) error{
			validateProviderAddress, validateProviderAuth, validateProviderLocal, validateProviderHarnesses, validateProviderGatewayIdentity, validateProviderLaptopGateway, headersCheck,
			validateProviderModels,
			validateProviderPathPrefixes,
			validateProviderAliasHosts,
			validateProviderInferencePaths,
			validateProviderDeployments,
		} {
			if err := check(mp); err != nil {
				return nil, err
			}
		}
		if err := validateProviderBedrock(mp, env.AllowTestEndpoints); err != nil {
			return nil, err
		}
		if err := validateProviderOIDC(mp, env.AllowTestEndpoints); err != nil {
			return nil, err
		}
	}
	if err := validateGatewayAudiences(p, nil); err != nil {
		return nil, err
	}
	if err := validateProviderAliasHostOverlaps(p); err != nil {
		return nil, err
	}
	return azureEndpointWarnings(p, env), nil
}

// validateModelProviderImagePrereqs is the E4 refusal (multi-provider design
// 2.2, 5.2 E4): a write that introduces an anthropic_subscription provider is
// refused while the Claude sign-in image does not resolve
// (setup_claude_signin_image.go). Only introducing one is refused — see
// introducedSubscription. Kept OUT of validateModelProviders, which stays pure
// and needs no server state: this check needs the stored block and the image
// answer, which each door takes itself (Server.claudeSignInImageOK).
func validateModelProviderImagePrereqs(block, stored *types.ModelProviders, imageResolves bool) error {
	if id := introducedSubscription(block, stored); id != "" && !imageResolves {
		//lint:ignore ST1005 E4's member-facing sentence, pointing at the Operations section; it ends the way the doc writes it
		return fmt.Errorf(mp400SignInImage, id)
	}
	return nil
}

// introducedSubscription names the first anthropic_subscription provider in
// block that is on and was not already stored on with that kind; "" when there
// is none. Turning a stored-off one back on adds it. A provider that is off, and
// one already stored on, are never E4's: turning one off is the incident switch,
// and a stored one must not wedge every later
// save of this document (an edit to another provider, a console save, the MDM
// file deploy/desktop re-applies on every boot) once the image goes missing.
func introducedSubscription(block, stored *types.ModelProviders) string {
	if block == nil {
		return ""
	}
	for _, p := range block.Providers {
		if p.Kind != types.ModelProviderAnthropicSubscription || p.Disabled {
			continue
		}
		if prior, ok := modelProviderByID(stored, p.ID); !ok || prior.Kind != p.Kind || prior.Disabled {
			return p.ID
		}
	}
	return ""
}

// validateProviderAddress holds BaseURL to the seven rules the boot gateway
// knobs already pass (validateOneLLMGateway), against the vendor host the kind
// would otherwise reach.
func validateProviderAddress(mp types.ModelProvider) error {
	switch {
	case mp.Kind.IsBedrock() && mp.BaseURL != "":
		return fmt.Errorf(mp400BaseURLBR, mp.ID)
	case mp.Kind == types.ModelProviderCustomEndpoint && mp.BaseURL == "":
		return fmt.Errorf(mp400BaseURLNeed, mp.ID)
	case mp.Kind == types.ModelProviderLocalModel && mp.BaseURL == "":
		return fmt.Errorf(mp400LocalBaseURLNeed, mp.ID)
	case mp.BaseURL == "":
		return nil
	}
	// A local model server speaks plain HTTP on the machine it runs on; the
	// proxy dials it for its own route alone (proxy local_model.go).
	local := mp.Kind == types.ModelProviderLocalModel
	if local {
		if u, err := url.Parse(mp.BaseURL); err == nil {
			host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
			if host == "localhost" || strings.HasSuffix(host, ".localhost") {
				return fmt.Errorf(mp400LocalLoopback, mp.ID, mp.BaseURL)
			}
			if u.Path != "" {
				return fmt.Errorf(mp400LocalPath, mp.ID)
			}
			if mp.Auth != nil && u.Scheme == "http" && !localPlainHTTPHost(host) {
				return fmt.Errorf(mp400LocalCleartext, mp.ID, mp.BaseURL)
			}
		}
	}
	for _, public := range providerPublicHosts(mp.Kind) {
		if err := validateProviderGateway(public, mp.BaseURL, local); err != nil {
			return fmt.Errorf(mp400BaseURL, mp.ID, err)
		}
	}
	return nil
}

// validateProviderGateway is validateOneLLMGateway for a base URL the run's proxy dials, whose host is
// also held to the rule the proxy's config load holds it to (proxy.ValidConfigHost).
func validateProviderGateway(publicHost, raw string, allowPlainHTTP bool) error {
	if _, err := validateOneLLMGateway(publicHost, raw, allowPlainHTTP); err != nil {
		return err
	}
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	return proxy.ValidConfigHost(u.Hostname())
}

// localPlainHTTPHost reports whether a token may cross plain http to host: the
// Docker host's own names, or a private IPv4 literal (RFC1918 or 100.64/10).
// host is lower-cased with any trailing dot trimmed.
func localPlainHTTPHost(host string) bool {
	if host == "host.docker.internal" || host == "gateway.docker.internal" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Is4() && (ip.IsPrivate() || netip.MustParsePrefix("100.64.0.0/10").Contains(ip))
}

// validateProviderAuth: the header scheme is a custom endpoint's or a local
// model's alone, and its two halves pass the same gates the boot gateway
// header/format knobs do.
func validateProviderAuth(mp types.ModelProvider) error {
	if mp.Kind != types.ModelProviderCustomEndpoint && mp.Kind != types.ModelProviderLocalModel {
		if mp.Auth != nil {
			return fmt.Errorf(mp400AuthUnused, mp.ID)
		}
		return nil
	}
	if mp.Auth == nil {
		return nil
	}
	return validateHeaderScheme(mp.ID, "auth", mp.Auth.Header, mp.Auth.Format)
}

func validateHeaderScheme(id, where, header, format string) error {
	if header != "" && !egress.ValidHeaderName(header) {
		return fmt.Errorf(mp400Header, id, where, header)
	}
	if err := validInjectionFormat(format); err != nil {
		return fmt.Errorf(mp400Format, id, where, err)
	}
	return nil
}

// validateProviderBedrock: a Bedrock kind needs a region (it names the hosts a
// run reaches); bedrock_sso alone needs the start URL and may carry the pin.
// A provider that is turned off may leave the region and start URL unset —
// migration 0100 creates one from a Bedrock lane whose region and model came
// only from the boot environment — and has to be completed before it is turned
// on; whatever it does set is still held to its grammar. The base URL takes
// ValidateBedrockBaseURL's rule — the seven gateway rules, plain http:// only
// under WARDYN_ALLOW_TEST_ENDPOINTS — with this door's own refusal wording.
func validateProviderBedrock(mp types.ModelProvider, allowTestEndpoints bool) error {
	b := mp.Bedrock
	if !mp.Kind.IsBedrock() {
		if b != nil {
			return fmt.Errorf(mp400BRUnused, mp.ID)
		}
		return nil
	}
	if b == nil {
		if mp.Disabled {
			return nil
		}
		b = &types.BedrockSettings{}
	}
	switch {
	case b.Region == "" && !mp.Disabled:
		return fmt.Errorf(mp400BRNeed, mp.ID, string(mp.Kind))
	case b.Region != "" && !awsSSORegionPattern.MatchString(b.Region):
		return fmt.Errorf(mp400Region, mp.ID, b.Region)
	}
	if b.BaseURL != "" {
		if err := validateProviderGateway(bedrockRuntimeHost(b.Region), b.BaseURL, allowTestEndpoints); err != nil {
			return fmt.Errorf(mp400BRBaseURL, mp.ID, err)
		}
	}
	if mp.Kind != types.ModelProviderBedrockSSO {
		if b.SSOStartURL != "" || b.SSOAccountID != "" || b.SSORoleName != "" {
			return fmt.Errorf(mp400SSOUnused, mp.ID)
		}
		return nil
	}
	if b.SSOStartURL == "" {
		if mp.Disabled {
			return validateProviderPin(mp.ID, b)
		}
		return fmt.Errorf(mp400StartURLNeed, mp.ID)
	}
	if err := validateSSOStartURL(b.SSOStartURL); err != nil {
		return fmt.Errorf(mp400StartURL, mp.ID, err)
	}
	return validateProviderPin(mp.ID, b)
}

func validateProviderPin(id string, b *types.BedrockSettings) error {
	switch {
	case b.SSOAccountID == "" && b.SSORoleName == "":
		return nil
	case b.SSOAccountID == "" || b.SSORoleName == "":
		return fmt.Errorf(mp400PinPair, id)
	case !awsAccountID.MatchString(b.SSOAccountID):
		return fmt.Errorf(mp400AccountID, id)
	case !iamRoleName.MatchString(b.SSORoleName):
		return fmt.Errorf(mp400RoleName, id)
	}
	return nil
}

// providerHarnessIDs is the catalog harnesses a provider may name: every row
// Wardyn wires a model credential for. "none" and custom image keys take no
// provider — the image brings its own.
func providerHarnessIDs() []string {
	var out []string
	for _, d := range harnessCatalog {
		if !d.NoManagedAuth {
			out = append(out, d.ID)
		}
	}
	return out
}

// validateProviderHarnesses: each entry names a harness a provider can serve, at
// most once, that the kind can actually drive — refused with the catalog's own
// verbatim protocol fact (harnessDef.ProviderTypes), never a second opinion.
func validateProviderHarnesses(mp types.ModelProvider) error {
	seen := map[string]bool{}
	for _, h := range mp.Harnesses {
		def, ok := harnessByID(h.Harness)
		if !ok || def.NoManagedAuth {
			return fmt.Errorf(mp400Harness, mp.ID, h.Harness, strings.Join(providerHarnessIDs(), ", "))
		}
		if seen[h.Harness] {
			return fmt.Errorf(mp400HarnessDup, mp.ID, h.Harness)
		}
		seen[h.Harness] = true
		if reason := def.ProviderTypes[string(mp.Kind)]; reason != "" {
			return fmt.Errorf(mp400Incompatible, mp.ID, reason)
		}
		if err := validateProviderHarness(mp, h); err != nil {
			return err
		}
	}
	return nil
}

func validateProviderHarness(mp types.ModelProvider, h types.ProviderHarness) error {
	switch {
	case h.Model == "" && mp.Kind.IsBedrock() && !mp.Disabled:
		return fmt.Errorf(mp400ModelNeed, mp.ID, h.Harness)
	case h.Model != "" && !modelIDPattern.MatchString(h.Model):
		return fmt.Errorf(mp400Model, mp.ID, h.Harness, h.Model)
	case mp.Kind == types.ModelProviderLocalModel && (mp.Local == nil || !slices.Contains(mp.Local.Models, h.Model)):
		return fmt.Errorf(mp400LocalHarness, mp.ID, h.Harness)
	}
	if mp.Kind != types.ModelProviderCustomEndpoint {
		if h.Path != "" || h.AuthHeader != "" || h.AuthFormat != "" {
			return fmt.Errorf(mp400EndpointOnly, mp.ID, h.Harness)
		}
		return nil
	}
	if !validProviderPath(mp.BaseURL, h.Path) {
		return fmt.Errorf(mp400Path, mp.ID, h.Harness, h.Path)
	}
	return validateHeaderScheme(mp.ID, h.Harness, h.AuthHeader, h.AuthFormat)
}

// validateProviderLocal holds a local_model provider's allowlist to exact model
// names a run may use (types.LocalModelNameRefused names the ones none may) and
// its request caps to a sane range; local is a local_model provider's alone.
func validateProviderLocal(mp types.ModelProvider) error {
	l := mp.Local
	if mp.Kind != types.ModelProviderLocalModel {
		if l != nil {
			return fmt.Errorf(mp400LocalUnused, mp.ID)
		}
		return nil
	}
	if l == nil || len(l.Models) == 0 {
		return fmt.Errorf(mp400LocalNeed, mp.ID)
	}
	if len(l.Models) > maxLocalModels {
		return fmt.Errorf(mp400LocalModels, mp.ID, maxLocalModels)
	}
	for i, m := range l.Models {
		if !modelIDPattern.MatchString(m) || types.LocalModelNameRefused(m) {
			return fmt.Errorf(mp400LocalModel, mp.ID, m)
		}
		if slices.Contains(l.Models[:i], m) {
			return fmt.Errorf(mp400LocalModelDup, mp.ID, m)
		}
	}
	for _, b := range []struct {
		name     string
		v, d, hi int
	}{
		{"max_context", l.MaxContext, types.DefaultLocalMaxContext, maxLocalBound},
		{"max_output", l.MaxOutput, types.DefaultLocalMaxOutput, maxLocalBound},
		{"keep_alive_seconds", l.KeepAliveSeconds, types.DefaultLocalKeepAliveSeconds, maxLocalKeepAlive},
	} {
		if b.v < 0 || b.v > b.hi {
			return fmt.Errorf(mp400LocalBound, mp.ID, b.name, b.d, b.hi)
		}
	}
	if l.AllowOnLaptopRunners {
		if u, err := url.Parse(mp.BaseURL); err != nil || strings.ToLower(strings.TrimSuffix(u.Hostname(), ".")) != types.LaptopModelHost {
			return fmt.Errorf(mp400LocalLaptopHost, mp.ID)
		}
	}
	return nil
}

// validateProviderLaptopGateway holds AllowPersonCredentialOnLaptopRunners to a provider a person's own credential
// reaches through the organisation's gateway: a key or custom_endpoint kind with a base_url, and no run identity,
// which is never sent to a person's runner.
func validateProviderLaptopGateway(mp types.ModelProvider) error {
	if !mp.AllowPersonCredentialOnLaptopRunners {
		return nil
	}
	switch {
	case mp.Kind != types.ModelProviderAnthropicAPIKey && mp.Kind != types.ModelProviderOpenAIAPIKey && mp.Kind != types.ModelProviderCustomEndpoint:
		return fmt.Errorf(mp400LaptopGatewayKind, mp.ID, mp.Kind)
	case mp.BaseURL == "":
		return fmt.Errorf(mp400LaptopGatewayBaseURL, mp.ID)
	case mp.GatewayIdentity != nil:
		return fmt.Errorf(mp400LaptopGatewayIdentity, mp.ID)
	}
	return nil
}

// validProviderPath: a Path extends BaseURL's path and may not change the host
// ("one provider, one egress host"). Empty means BaseURL itself.
func validProviderPath(base, path string) bool {
	if path == "" {
		return true
	}
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") ||
		strings.ContainsAny(path, "?#\\") || strings.ContainsFunc(path, unicode.IsSpace) ||
		strings.ContainsFunc(path, unicode.IsControl) || slices.Contains(strings.Split(path, "/"), "..") {
		return false
	}
	b, errB := url.Parse(base)
	j, errJ := url.Parse(base + path)
	return errB == nil && errJ == nil && j.Host == b.Host
}
