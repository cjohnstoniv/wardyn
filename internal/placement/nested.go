// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package placement

import (
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// nestedFields pins every inspected dispatch carrier. A parent exemption never
// exempts a newly added child: both the table and this closed schema must cover it.
var nestedFields = map[reflect.Type][]string{
	reflect.TypeFor[proxy.Config](): strings.Fields("RunID ControlPlaneURL ControlPlaneCAPEM ControlPlanePeerID RunToken Policy Injection Listen DecisionBufferSize SelfLapse DecisionSink HardDeny MITMCACertPEM MITMCAKeyPEM MITMHosts GitGrants GitReadRefs GitPushWithheld PATGrants " +
		"BrokeredPATGrantIDs ResidentMints ADOGrant AzureGates GitHubAPI AzureARM AWSSigV4 KubeAPI MITMLLM UpstreamProxyURL UpstreamProxyNoProxy AllowedPeers " +
		"TrustedCAPEM InternalHosts LLMUpstreams LLMChannelHosts LLMHeaders LLMSecretHeaders LLMLaptopGateways LLMUnavailableDetail LocalModels GatewayIdentity RunnerLocalModels Unattended ScrubResponses CanonicalPushRepos PushHoldRemovals Attribution DecisionSpoolDir " +
		"PushRuleSets PushRuleBase ForgeHosts ActivityIgnoreHosts HarnessToolRules AllowedModels BedrockRoutes ProviderModels InferencePaths ProviderDeployments ProviderNames AliasOrigins " +
		"HarnessCredentials ViaOrgRoutes MCPServers MCPBindings MCPApproveEach ExtraRoutes DisableModelUsage GuestSensorToken GuestSensorProxyKey ReserveMustRecord ModelBudget " +
		// ExtraRoutes is each proxied extra container's name, in-cluster address and ports; no credential.
		// SigninListen is ProxyConfig.DesktopSignins as stored (localStoredSpec), refused by its row.
		// LiveDenies is the hosts a live egress edit denied: it only narrows egress and carries no credential.
		// ControlPlaneAudience and MCPRelayInbound are an MCP sandbox's proxy's: its token's audience, and its relay
		// listener with the relay token's digest, never the token. Neither is a credential. RelayScrubValues is the
		// same proxy's list of its MCP server's own secret values, to scrub from answers; a run's proxy is refused it.
		// EgressCandidate is the unit's candidate allowlist: it labels allowed requests and carries no credential.
		// TLSPostQuantum is the organisation's egress.tls.post_quantum: it only refuses origins and carries no credential.
		// ReserveMustRecord has the proxy keep the control plane's record of a must-record send before it sends: it only
		// refuses sends and carries no credential. wardynd sets it only for a run this server starts.
		"VM PortRule SigninListen NoNetwork LiveDenies Outage ControlPlaneAudience MCPRelayInbound RelayScrubValues EgressCandidate RunInputs Trace TLSPostQuantum"),
	reflect.TypeFor[proxy.ModelBudgetConfig]():         strings.Fields("MaxTokens RequestsPerMinute SpentTokens"),
	reflect.TypeFor[proxy.OutageConfig]():              strings.Fields("AllowanceS Strict"),
	reflect.TypeFor[proxy.TraceConfig]():               strings.Fields("TraceID ExportSpans SpoolCalls"),
	reflect.TypeFor[proxy.EgressCandidateConfig]():     strings.Fields("Revision AllowedDomains"),
	reflect.TypeFor[proxy.InjectionConfig]():           strings.Fields("InjectionRule GrantID"),
	reflect.TypeFor[proxy.DecisionSinkConfig]():        strings.Fields("URL SPKISHA256 Key"),
	reflect.TypeFor[proxy.HardDenyConfig]():            strings.Fields("Suffixes Hosts CIDRs"),
	reflect.TypeFor[proxy.ViaOrgRoute]():               strings.Fields("GrantID Host"),
	reflect.TypeFor[proxy.MCPApproveEachConfig]():      strings.Fields("Windows SendOnce"),
	reflect.TypeFor[proxy.GatewayIdentityRoute]():      strings.Fields("Host Port PathPrefix ProviderID MCPKey Audience ProviderUID InspectionDeferred"),
	reflect.TypeFor[proxy.ResidentMint]():              strings.Fields("GrantID Kind Username KnownHosts Token ExpiresAt Host"),
	reflect.TypeFor[proxy.MCPServerConfig]():           strings.Fields("Key URL GrantID Ordinal Relay ToolPins"),
	reflect.TypeFor[proxy.MCPRelayTarget]():            strings.Fields("Addr Token"),
	reflect.TypeFor[proxy.MCPRelayInboundConfig]():     strings.Fields("Listen TokenSHA256 Upstream"),
	reflect.TypeFor[proxy.MCPBinding]():                strings.Fields("Harness SHA256 Servers"),
	reflect.TypeFor[proxy.ExtraRoute]():                strings.Fields("Name Addr Ports"),
	reflect.TypeFor[types.LocalModelSettings]():        strings.Fields("Models MaxContext MaxOutput KeepAliveSeconds AllowOnLaptopRunners"),
	reflect.TypeFor[types.ProviderInferencePath]():     strings.Fields("Path Shape"),
	reflect.TypeFor[runner.ProviderDeployments]():      strings.Fields("Map Routes"),
	reflect.TypeFor[runner.DeploymentRoute]():          strings.Fields("Path Shape"),
	reflect.TypeFor[proxy.ProviderDeploymentsConfig](): strings.Fields("Map Routes"),
	reflect.TypeFor[proxy.DeploymentRouteConfig]():     strings.Fields("Path Shape"),
	reflect.TypeFor[LocalPlan](): strings.Fields("Spec Origins CredentialIntents OrgConfigKeys VerifiedLocalPaths UpstreamProxySecretRef TrustedOutput SelfDefinedComponents LocalSelfDefinedComponents Delivery Posture PostureLater ConfinementFloor Trust OwnerKind RequireManagedDevice MachineKind MachineKindDenials MacOSHostGateLater " +
		"SiteID SiteName"),
	reflect.TypeFor[types.MachineKindDenial]():    strings.Fields("Trust MachineKind SiteID"),
	reflect.TypeFor[CredentialOrigin]():           strings.Fields("Class Delivery GrantKind Stored OwnNamespace OwnerOnly ResidentOptIn ViaOrgOptIn"),
	reflect.TypeFor[CredentialIntent]():           strings.Fields("Field Origin"),
	reflect.TypeFor[DeliveryPolicy]():             strings.Fields("Classes ByTrust"),
	reflect.TypeFor[TrustPolicy]():                strings.Fields("Classes"),
	reflect.TypeFor[ClassPolicy]():                strings.Fields("Mode RequirePosture"),
	reflect.TypeFor[PostureRequirement]():         strings.Fields("MDMManaged DiskEncrypted OSMin"),
	reflect.TypeFor[types.RunnerPosture]():        strings.Fields("MDMManaged DiskEncrypted OS OSVersion Evidence"),
	reflect.TypeFor[egress.InjectionRule]():       strings.Fields("Host Header SecretName Format RequireTLS PinPath PinQuery PinRoutes PathPrefixes Port AliasHosts Placeholder"),
	reflect.TypeFor[egress.PinRoute]():            strings.Fields("Method Path"),
	reflect.TypeFor[policyref.Ref]():              strings.Fields("Source Name Owner Email RequestURL RequestText Overridden Layer Locked"),
	reflect.TypeFor[proxy.ADOGrantConfig]():       strings.Fields("Organization Capabilities Hosts CLITenantID"),
	reflect.TypeFor[proxy.AzureGateConfig]():      strings.Fields("Host Route Models BodyCap"),
	reflect.TypeFor[proxy.GitHubAPIGrant]():       strings.Fields("Capabilities Repos Grants"),
	reflect.TypeFor[proxy.AzureARMGrant]():        strings.Fields("TenantID Subscriptions Write"),
	reflect.TypeFor[proxy.AWSSigV4Config]():       strings.Fields("GrantID PortalHost AccountID RoleName Hosts Gateways"),
	reflect.TypeFor[proxy.AWSSigV4Gateway]():      strings.Fields("Host Port PathPrefix SigningHost"),
	reflect.TypeFor[proxy.KubeAPIGrant]():         strings.Fields("Host Port CAPEM Namespaces Write Restart ApproveEach"),
	reflect.TypeFor[proxy.PATGrant]():             strings.Fields("GrantID Username Repos Access Forge API"),
	reflect.TypeFor[runner.InjectionGrant]():      strings.Fields("GrantID Rule"),
	reflect.TypeFor[runner.ManagedFile]():         strings.Fields("Path Mode AgentOwned WipeAfterRead Content"),
	reflect.TypeFor[runner.ExtraContainer]():      strings.Fields("Name Image Command Ports CPUMillis MemoryMiB Network ImageArches"),
	reflect.TypeFor[runner.PodAdoption]():         strings.Fields("Namespace TicketSHA256 Containers"),
	reflect.TypeFor[runner.AdoptedContainer]():    strings.Fields("Name Image CPUMillis MemoryMiB"),
	reflect.TypeFor[runner.ModelLimit]():          strings.Fields("Models BedrockRoutes"),
	reflect.TypeFor[runner.Mount]():               strings.Fields("Source Target ReadOnly MemberAuthored DriveAuthored BoundRunner"),
	reflect.TypeFor[runner.KeptMachineSpec]():     strings.Fields("ID Mode OwnerHash IdleDays Name"),
	reflect.TypeFor[runner.SnapshotSource]():      strings.Fields("ID ImageID BaseStamp"),
	reflect.TypeFor[runner.UserWritableCeiling](): strings.Fields("Roots Deny"),
	reflect.TypeFor[runner.Resources]():           strings.Fields("CPUMillis MemoryMiB CPURequestMillis MemoryRequestMiB PidsLimit DiskMiB DiskMiBSoft GPU LifetimeCap ProxyAzure ConfinementClass ProxiedExtras"),
	reflect.TypeFor[types.DriveMount]():           strings.Fields("DriveID Backend ObjectName HostRoot DriveName StorageClass HomeName SubjectHash Target ReadOnly SizeMiB Enforcement Team RunnerID Namespace"),
	reflect.TypeFor[types.GrantSpec]():            strings.Fields("Kind Scope TTLSeconds RequiresApproval OwnerOnly OwnerOnlyRefs"),
	reflect.TypeFor[types.InternalHost]():         strings.Fields("HostSuffix CIDRs Baseline"),
	reflect.TypeFor[types.LLMInspectionSpec]():    strings.Fields("Mode WorkspaceSecretNames WorkspaceSecretValues DetectSecrets DetectSecretPatterns DetectEntropy DetectPII DetectorSidecarURL DetectorSidecarFormat ClassifiedMarkers ScanAttachments InspectForwardEgress MaxScanBytes OnScannerError RequireInspectableLLM InterceptTLS BlockMinSeverity"),
	reflect.TypeFor[types.LocalFolderRules]():     strings.Fields("DenyRemote DenyPull MaxPushMiB MaxPullMiB Deny"),
	reflect.TypeFor[types.PushRulesSpec]():        strings.Fields("DenyPaths MaxInspectPackMiB RequireReviewPaths HoldSeconds DenyNewExecutables MaxFileSizeMiB DenyAll HoldUnattended"),
	reflect.TypeFor[types.ResourceLimits]():       strings.Fields("CPUMillis MemoryMiB PidsLimit DiskMiB"),
	reflect.TypeFor[types.RunPolicySpec](): strings.Fields("AllowedDomains DeniedDomains AllowAllEgress RefuseIPLiterals FirstUseApproval FirstUseHoldSeconds MaxHolds AllowedMethods HostRules MinConfinementClass EligibleGrants AutoStopAfterSec " +
		"WorkspaceMounts WorkspaceRepos LLMInspection UIApps Resources ToolRules ToolArgRules GitPushAnyBranch PushRules AzureDevOpsCapabilities GitHubCapabilities HarnessInnerWalls Desktop Recording DataOut Outage LocalFolders Kernel RecordingOutput"),
	reflect.TypeFor[types.ToolRule]():          strings.Fields("Tool Effect"),
	reflect.TypeFor[types.ToolArgRule]():       strings.Fields("Tool When"),
	reflect.TypeFor[types.ArgPredicate]():      strings.Fields("Arg Op Value"),
	reflect.TypeFor[types.HostRuleSet]():       strings.Fields("Rules"),
	reflect.TypeFor[types.HostRule]():          strings.Fields("Host Methods Paths Effect"),
	reflect.TypeFor[types.PushRuleSet]():       strings.Fields("Provider Host Org BasePath Rules"),
	reflect.TypeFor[types.HarnessToolRules]():  strings.Fields("Harness Default Rules"),
	reflect.TypeFor[types.HarnessCredential](): strings.Fields("Harness SHA256"),
	reflect.TypeFor[types.HarnessInnerWalls](): strings.Fields("SandboxMode Approvals"),
	reflect.TypeFor[types.DesktopControls]():   strings.Fields("PasteIn CopyOut Upload Download"),
	reflect.TypeFor[types.OutageControls]():    strings.Fields("AllowanceMinutes Strict Unattended"),
	reflect.TypeFor[types.KernelControls]():    strings.Fields("Enforce"),
	reflect.TypeFor[types.UIApp]():             strings.Fields("Name Port Path Inbound Callers Kind"),
	reflect.TypeFor[types.WorkspaceMount]():    strings.Fields("Source Target ReadOnly"),
	reflect.TypeFor[types.WorkspaceRepo]():     strings.Fields("Repo Target Ref"),
}

// NestedUnclassified checks types even when the current value is nil or empty.
func NestedUnclassified() []string {
	return slices.Concat(
		nestedUnclassified(reflect.TypeFor[runner.SandboxSpec](), StructSandboxSpec, 0),
		nestedUnclassified(reflect.TypeFor[proxy.Config](), "StoredProxyConfig", 0),
		nestedUnclassified(reflect.TypeFor[CredentialOrigin](), "CredentialOrigin", 0),
		nestedUnclassified(reflect.TypeFor[CredentialIntent](), "CredentialIntent", 0),
		nestedUnclassified(reflect.TypeFor[DeliveryPolicy](), "DeliveryPolicy", 0),
		nestedUnclassified(reflect.TypeFor[LocalPlan](), "LocalPlan", 0),
	)
}

// SchemaUnclassified shares the closed schema with private control-plane
// dispatch metadata. The additional entries are explicitly reviewed field
// manifests; nil marks an opaque scalar such as time.Time, never a parent
// exemption for future fields.
func SchemaUnclassified(t reflect.Type, path string, additional map[reflect.Type][]string, opaque map[string]string) []string {
	return schemaUnclassified(t, path, 0, additional, mergeOpaque(opaque))
}

func nestedUnclassified(t reflect.Type, path string, depth int) []string {
	return schemaUnclassified(t, path, depth, nil, opaqueFields)
}

func schemaUnclassified(t reflect.Type, path string, depth int, additional map[reflect.Type][]string, opaque map[string]string) []string {
	if depth > 32 {
		return []string{path}
	}
	var out []string
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array || t.Kind() == reflect.Map {
		if t.Kind() == reflect.Map {
			out = append(out, schemaUnclassified(t.Key(), path+"[key]", depth+1, additional, opaque)...)
		}
		t = t.Elem()
	}
	// A value of unknown dynamic type cannot be walked; opaqueFields names the
	// few fields that are not data, checked where the field is declared.
	if t.Kind() == reflect.Interface || t.Kind() == reflect.Func {
		return append(out, path)
	}
	if t.Kind() != reflect.Struct {
		return out
	}
	fields, known := nestedFields[t]
	if explicit, ok := additional[t]; ok {
		fields, known = explicit, true
		if explicit == nil {
			return out
		}
	}
	root := tableRoots[t]
	if !root && !known {
		return append(out, path)
	}
	for i := range t.NumField() {
		f := t.Field(i)
		// An unexported embedded struct still promotes its exported fields to JSON.
		if !f.IsExported() && !f.Anonymous && additional == nil {
			continue
		}
		child := path + "." + f.Name
		if _, ok := opaque[t.Name()+"."+f.Name]; ok {
			continue
		}
		if !slices.Contains(fields, f.Name) && (!root || (!f.IsExported() && f.Anonymous)) {
			out = append(out, child)
			continue
		}
		out = append(out, schemaUnclassified(f.Type, child, depth+1, additional, opaque)...)
	}
	return out
}

// tableRoots are the structs whose fields the table classifies one by one; a
// child of anything else must also be listed in a manifest.
var tableRoots = map[reflect.Type]bool{reflect.TypeFor[runner.SandboxSpec](): true, reflect.TypeFor[runner.ProxyConfig](): true}

// opaqueFields names the interface and func fields that are not data, as
// "Type.Field", with why. Nothing else of such a kind passes.
var opaqueFields = map[string]string{
	"SandboxSpec.OnWaiting":  "a callback, tagged json:\"-\"; waiting events replace it",
	"SandboxSpec.ExecOutput": "a writer, tagged json:\"-\"; the output stream replaces it",
	"ResidentMint.ExpiresAt": "a time.Time, an opaque scalar: the instant the proxy stops answering the grant",
	"Config.AllowedPeers":    "netip.Prefix values, opaque scalars: the source networks the proxy serves",
}

func mergeOpaque(extra map[string]string) map[string]string {
	all := maps.Clone(opaqueFields)
	maps.Copy(all, extra)
	return all
}
