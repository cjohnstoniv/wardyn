// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// localDispatchFields pins authoring metadata as well as the actual wire spec.
// Nil/empty child carriers are inspected too. A new provider, grant, config or
// control field therefore needs an explicit classification before local use.
var localDispatchFields = map[reflect.Type][]string{
	reflect.TypeFor[providerGrantSnapshot](): strings.Fields("ProviderUID OwnerSubject Harness AddressDigest ScopeDigest ServiceGrantDigest"),
	reflect.TypeFor[azureGrantSnapshot]():    strings.Fields("ProviderUID OwnerSubject Audience"),
	reflect.TypeFor[awsSSOScopeSnapshot]():   strings.Fields("OwnerSubject CredentialSource Mechanism SSOAccountID SSORoleName Region ProviderUID ComponentID SSOStartURL"),
	reflect.TypeFor[adoEntraScopeSnapshot](): strings.Fields("ProviderRowID Organisation OwnerSubject CredentialSource TenantID ClientID TokenMode Capabilities"),

	reflect.TypeFor[time.Time]():             nil, // opaque timestamp, not credential authority
	reflect.TypeFor[adoEntraGrade]():         strings.Fields("graded rowID org tokenMode"),
	reflect.TypeFor[adoEntraRun]():           strings.Fields("rowID org owner tenantID clientID tokenMode credentialSource caps capsFromPolicy ceiling patHours serverHost residentOptIn viaOrgOptIn"),
	reflect.TypeFor[adoStandingBound]():      strings.Fields("operator governance"),
	reflect.TypeFor[bedrockAuth]():           strings.Fields("env egressHosts ready bearer runtimeHost runtimePort region model ssoInject ssoAccountID ssoRoleName ssoRegion ssoProxyInject sigv4Hosts sigv4Why sigv4Gateway residentGrant maskErr"),
	reflect.TypeFor[bedrockCredGrade]():      strings.Fields("graded host"),
	reflect.TypeFor[bedrockTransportAudit](): strings.Fields("region model endpoint mode detail hosts signing gateway"), // gateway: the gateway's host name for the audit row, no credential
	reflect.TypeFor[chosenProvider]():        strings.Fields("provider owner"),
	reflect.TypeFor[componentConfig]():       strings.Fields("ordinal source selfDefined env"),
	// componentMCP Launch/EnvNames: a self-defined row's command is the person's own; an org row's MCP server that runs in the sandbox is refused on a local runner (localMCPOrgServerMsg); values are judged as componentConfig env
	// GatewayAudience/GatewayUID name the org MCP server's gateway destination, never a token.
	// Headers names a local server's header hosts and secrets, as EnvNames names its variables; never a value.
	// ToolPins maps each tool name to the SHA-256 digest of its pinned descriptor: names and digests, no credential.
	reflect.TypeFor[componentMCP]():       strings.Fields("Ordinal Key URL Host Harnesses Credentialed Launch EnvNames Headers GatewayAudience GatewayUID ToolPins"),
	reflect.TypeFor[mcpHeaderSecret]():    strings.Fields("Host SecretName"),
	reflect.TypeFor[componentDispatch]():  strings.Fields("HeaderHosts MITMHosts Config GitHubAPI AWSCLI AzureCLI KubectlCLI MCP"),
	reflect.TypeFor[awsCLIDispatch]():     strings.Fields("ComponentID AWS Hosts"),
	reflect.TypeFor[awsSigV4Why]():        strings.Fields("Code Host"),
	reflect.TypeFor[azureCLIDispatch]():   strings.Fields("ComponentID Azure"),
	reflect.TypeFor[kubectlCLIDispatch](): strings.Fields("ComponentID Kubectl"),
	reflect.TypeFor[types.CLIAzure]():     strings.Fields("Subscriptions Access"),
	reflect.TypeFor[types.CLIAWS]():       strings.Fields("StartURL SSORegion AccountID RoleName Region"),
	reflect.TypeFor[types.CLIKubectl]():   strings.Fields("Server CAPEM ServiceAccount Namespaces Access ApproveEach"), // ApproveEach: a bool holding each write for a person's yes; no credential
	reflect.TypeFor[dispatchCeiling]():    strings.Fields("localSelfDefinedComponents resolved deny profile maxEphemeralDiskMiB maxCPUMillis maxMemoryMiB adoEntra bedrock adoStanding agentGuardrailLocks denyPlacements recording recordingOutput recordingBound modelLimit modelBudget reasonLayers listRevisions"),
	reflect.TypeFor[dispatchParams](): strings.Fields("TrustedOutput RunToken Image Policy FirstGitHubGrantID GitGrants PATBroker PATAPI GitPATGrants SSHGrants Injections Interactive TaskMode " +
		"InteractiveStart SeedAutoTools ToolApprovals ApprovalExpiryAfter ExtraEnv Toolchains UserMounts EphemeralDirs Drives MemberDrives PortalDrives MainDrive Components " +
		"GitPushWithheld PolicyOverridden Provenance PushRuleSets HarnessToolRules Harnesses ADOLaneRepo RedirectProbe " +
		"SigninImageUngranted DesktopWindowAtStart Machine modelLimit modelBudget LocalFolderLayers HoldImposed"), // DesktopWindowAtStart: a bool asking for a window on the person's own Mac; LocalFolderLayers: which policy layer set each folder wall; no credential
	// dispatchParams.HoldImposed: the cause token of a tool-approval hold governance imposed (a fixed word such as
	// policy_tool_rules or agent_rules_claude_code), no credential.
	// keptMachinePlan: which kept machine dispatch inserts or claims, on which Mac, from which base; names and ids, no credential.
	reflect.TypeFor[keptMachinePlan]():            strings.Fields("mode id name owner runner mac base prepared limit idleDays"),
	reflect.TypeFor[modelBudgetLimit]():           strings.Fields("tokens rpm"),               // the run's token budget and calls per minute; no credential
	reflect.TypeFor[allowedModelsLimit]():         strings.Fields("models profileID profile"), // the run's model list and the profile that set it; no credential
	reflect.TypeFor[domainReasonLayer]():          strings.Fields("layer unitID reasons"),     // a governance layer, its unit id and its written reason per allowlist entry, read only for the run.policy.resolve record; no credential
	reflect.TypeFor[mainDriveDecision]():          strings.Fields("MiB Soft Basis DefaultSource"),
	reflect.TypeFor[dispatchListRevision]():       strings.Fields("Layer UnitID Knob Source Revision"), // a governance layer, its unit id, the knob, the list source's name and the digest of the list its stamp named, read only for the run.policy.resolve record; no credential
	reflect.TypeFor[llmTransport]():               strings.Fields("bedrock bedrockReady injectBedrockBearer injectBedrockSSO azure provider secretEnvKeys bedrockAudit"),
	reflect.TypeFor[providerAzureLane]():          strings.Fields("provider owner harness endpoint host route audience model fast"),
	reflect.TypeFor[toolchainNeeds]():             strings.Fields("goTools jvmTools"),
	reflect.TypeFor[userMountPosture]():           strings.Fields("Roots Sources Writable Bound"),
	reflect.TypeFor[policyref.Contact]():          strings.Fields("Owner Email RequestURL RequestText"),
	reflect.TypeFor[policyref.Provenance]():       strings.Fields("Layer Name Contact Locked RestrictionID"), // RestrictionID: a restriction's id, beside its name; no credential
	reflect.TypeFor[types.ADOEntraConfig]():       strings.Fields("TenantID ClientID CapabilityCeiling DefaultProfile TokenMode PATMaxHours PATMaxDays RESTAPI RunnerResident RunnerResidentSandbox RunnerViaOrg"),
	reflect.TypeFor[types.AgentProvider]():        strings.Fields("ID Disabled DefaultProvider DesktopSignInsOff"),
	reflect.TypeFor[types.AgentProviders]():       strings.Fields("Agents"),
	reflect.TypeFor[types.AzureSettings]():        strings.Fields("Endpoint Route"),
	reflect.TypeFor[types.BedrockSettings]():      strings.Fields("Region BaseURL SSOStartURL SSOAccountID SSORoleName"),
	reflect.TypeFor[types.CLIServiceAccount]():    strings.Fields("Namespace Name"),
	reflect.TypeFor[types.ComponentSettings]():    strings.Fields("RequireVaultForCredentials DenyResidentDelivery AutonomyCap LocalMCPServers"),
	reflect.TypeFor[types.ComponentMCPLaunch]():   strings.Fields("Command Args"),
	reflect.TypeFor[types.EgressRedirect]():       strings.Fields("From To TokenSecretRef TokenIntegrationRef Ecosystem GoChecksumDBOff"),
	reflect.TypeFor[types.EphemeralProvider]():    strings.Fields("DefaultDiskMiB MaxDiskMiB"),
	reflect.TypeFor[types.GitProvider]():          strings.Fields("ID Kind Disabled BaseURLs Lanes GitHubAppInstallURL CredentialSource Entra"),
	reflect.TypeFor[types.Integration]():          strings.Fields("ID Name Kind Disabled Secrets Egress Config Docs DisabledCapabilities CreatedAt UpdatedAt legacyTopology"),
	reflect.TypeFor[types.IntegrationDelivery]():  strings.Fields("Mode Header Format Path Var"),
	reflect.TypeFor[types.IntegrationSecret]():    strings.Fields("Role SecretName Delivery"),
	reflect.TypeFor[types.LocalFolderWallLayer](): strings.Fields("Layer Name Locked"),
	reflect.TypeFor[types.MemberDrivePolicy]():    strings.Fields("Enabled KeepMainDrive MaxPerPerson SizeMiB StorageClass TeamDrives"),
	// ModelProvider: AliasHosts are more host names of base_url's own gateway, no credential.
	reflect.TypeFor[types.ModelProvider]():           strings.Fields("ID UID Name Kind Disabled BaseURL Auth Bedrock Azure Local GatewayIdentity AllowPersonCredentialOnLaptopRunners Harnesses OIDC ExtraHeaders Models PathPrefixes AliasHosts InferencePaths Deployments DeploymentRoutes"),
	reflect.TypeFor[types.ProviderOIDC]():            strings.Fields("Issuer AuthorizeURL TokenURL ClientID ClientSecretRef Scopes IdentityBinding RequireIDToken ServiceGrant"),           // ClientSecretRef names an operator secret, never its value
	reflect.TypeFor[types.ProviderServiceGrant]():    strings.Fields("GrantType TokenURL ClientID Scope Audience ClientAuth ClientAssertionAudience ClientAssertionTyp ServiceIdentities"), // the client secret and the signing key are never part of it
	reflect.TypeFor[types.SiteImages]():              strings.Fields("RequireDigest Admission"),
	reflect.TypeFor[types.SiteImageAdmission]():      strings.Fields("Mode Scope TrustedRoots Signers"),
	reflect.TypeFor[types.ImageTrustedRoot]():        strings.Fields("Name Path"),
	reflect.TypeFor[types.ImageSigner]():             strings.Fields("Name Images Keyless PublicKey TransparencyLog RequireAttestations SignaturePredicates"), // PublicKey is a public key, never a credential
	reflect.TypeFor[types.ImageKeyless]():            strings.Fields("Issuer Identity IdentityRegexp SourceRepository TrustedRoot"),
	reflect.TypeFor[types.LocalModelSettings]():      strings.Fields("Models MaxContext MaxOutput KeepAliveSeconds AllowOnLaptopRunners"),
	reflect.TypeFor[types.ModelProviders]():          strings.Fields("Providers"),
	reflect.TypeFor[types.ProviderAuth]():            strings.Fields("Header Format"),
	reflect.TypeFor[types.ProviderHeader]():          strings.Fields("Name Value Secret"), // Value is non-secret by validation (proxy.ReservedExtraHeader, ExtraHeaderValueRefusal), and "" with Secret, which names where the value lives, never the value
	reflect.TypeFor[types.ProviderHarness]():         strings.Fields("Harness Model FastModel Path AuthHeader AuthFormat"),
	reflect.TypeFor[types.ProviderModel]():           strings.Fields("ID ContextWindow"), // a model id and its context window, no credential
	reflect.TypeFor[types.ProviderInferencePath]():   strings.Fields("Path Shape"),       // a route path and the usage dialect its answers are in, no credential
	reflect.TypeFor[types.ProviderDeployment]():      strings.Fields("ID Model"),         // a deployment id and the listed model it serves, no credential
	reflect.TypeFor[types.ProviderDeploymentRoute](): strings.Fields("Path Shape"),       // a route template and the usage dialect its answers are in, no credential
	reflect.TypeFor[types.RunHarness]():              strings.Fields("Harness ModelProviderID Starts Task"),
	// RunnerSettings: RequireManagedDevice is a bool refusing personal-trust runners. MDMDevice* are a public CA bundle, CRL URLs, a
	// switch and certificate subject names: no credential, and not sent to runners. MachineKindDenials are trust class and kind pairs:
	// no credential, judged by the server and not sent to runners either.
	reflect.TypeFor[types.RunnerSettings]():     strings.Fields("Enabled RequireManagedDevice MDMDeviceCAPEM MDMDeviceCRLURL MDMDeviceCRLURLs MDMDeviceCertRequired MDMDeviceCertMatch MachineKindDenials"),
	reflect.TypeFor[types.MDMDeviceCertMatch](): strings.Fields("ClientAuthRequired SubjectO SubjectOU"), // a switch and certificate subject names; no credential
	reflect.TypeFor[types.MachineKindDenial]():  strings.Fields("Trust MachineKind SiteID"),              // a trust class, a machine kind and a site id; no credential
	reflect.TypeFor[types.SiteBranding]():       strings.Fields("LogoPath"),
	reflect.TypeFor[types.SiteConfig](): strings.Fields("Runners Assistant UpstreamProxySecretRef UpstreamProxyURL UpstreamProxyNoProxy EgressRedirects ScmHosts Integrations InternalHosts Egress " +
		"WorkspaceProviders AgentProviders ModelProviders SignInHelpText SignInHelpURL PolicyHelp GovernanceMaxDepth Branding Components Recording EffectiveScmHosts WithheldScmHosts OnboardingCompletedAt MacOSVM Images Sessions FeatureSwitches DesktopWatermark OutageAllowanceMinutes"),
	reflect.TypeFor[types.SiteEgress](): strings.Fields("BaselineHosts TLS"),
	// egress.tls.post_quantum, report or require: a policy word that only makes the run's proxy refuse origins, rides to a runner as the proxy's tls_post_quantum setting; no credential
	reflect.TypeFor[types.SiteEgressTLS]():                strings.Fields("PostQuantum"),
	reflect.TypeFor[types.SiteMacOSVM]():                  strings.Fields("MaxBaseAgeDays AllowBackgroundWatch AllowAttendedWindow AllowKeptMachines KeptMachineIdleDays MaxKeptMachinesPerPerson"),                                         // a placement limit, three switches and two kept-machine limits, no credential
	reflect.TypeFor[types.SiteDesktopWatermark]():         strings.Fields("Required"),                                                                                                                                                       // a switch, no credential
	reflect.TypeFor[types.SiteFeatureSwitches]():          strings.Fields("OrgSites WindowsVM RunMove MachineSnapshots LocalWindow PreviewURLs ComponentRequestRules OrgRunnerDrives GuestKernelSensor RunInputs RunTracing GvisorMonitor"), // the features block: switches and limits, no credential
	reflect.TypeFor[types.OrgSitesFeature]():              strings.Fields("Enabled"),
	reflect.TypeFor[types.WindowsVMFeature]():             strings.Fields("Enabled"),
	reflect.TypeFor[types.RunMoveFeature]():               strings.Fields("Enabled ToPersonalRunners MaxCarriedGiB"),
	reflect.TypeFor[types.MachineSnapshotsFeature]():      strings.Fields("Enabled WarmPool SleepAfterDisconnectSec MaxPerPerson IdleDays"),
	reflect.TypeFor[types.WarmPoolTarget]():               strings.Fields("Image Count"), // an image reference and a count
	reflect.TypeFor[types.LocalWindowFeature]():           strings.Fields("Enabled"),
	reflect.TypeFor[types.PreviewURLsFeature]():           strings.Fields("Enabled MaxVisibility"),
	reflect.TypeFor[types.ComponentRequestRulesFeature](): strings.Fields("Enabled"),
	reflect.TypeFor[types.OrgRunnerDrivesFeature]():       strings.Fields("Enabled"),
	reflect.TypeFor[types.GuestKernelSensorFeature]():     strings.Fields("Enabled"),
	reflect.TypeFor[types.RunInputsFeature]():             strings.Fields("Enabled"),
	reflect.TypeFor[types.RunTracingFeature]():            strings.Fields("Enabled"),
	reflect.TypeFor[types.GvisorMonitorFeature]():         strings.Fields("Enabled"),
	reflect.TypeFor[types.SiteRecording]():                strings.Fields("Level Locked"),
	reflect.TypeFor[types.SiteSessions]():                 strings.Fields("UnconfirmedBudgetSec"), // a duration in seconds, no credential
	reflect.TypeFor[types.StorageProviders]():             strings.Fields("Ephemeral UserDrive"),
	reflect.TypeFor[types.UserDriveProvider]():            strings.Fields("Disabled MaxSizeMiB MemberCreate NoAgentConfig TeamDrives"),
	reflect.TypeFor[types.WithheldScmHost]():              strings.Fields("Host ProviderID ProviderKind"),
	reflect.TypeFor[types.WorkspaceProviders]():           strings.Fields("Git Storage GitPatBrokerEnabled"),

	reflect.TypeFor[types.ModelProviderGatewayIdentity](): strings.Fields("Audience TokenLifetimeSeconds Inspection"),
	reflect.TypeFor[types.AssistantSettings]():            strings.Fields("Compose Review RunHistoryCounts NeverSentKinds Providers"),
	reflect.TypeFor[types.AssistantProviderMark]():        strings.Fields("ProviderID Compose Review Models"),
}

// localDispatchOpaque names the non-data interface values of the private
// metadata, as "Type.Field", each with why it carries no credential.
var localDispatchOpaque = map[string]string{
	"bedrockAuth.maskErr": "an error value, never delivered",
	"Integration.Config":  "non-secret, kind-validated integration configuration; credentials are the Secrets roles",
}

func localDispatchUnclassified() []string {
	return slices.Concat(
		placement.SchemaUnclassified(reflect.TypeFor[providerGrantSnapshot](), "providerGrantSnapshot", localDispatchFields, localDispatchOpaque),
		placement.SchemaUnclassified(reflect.TypeFor[azureGrantSnapshot](), "azureGrantSnapshot", localDispatchFields, localDispatchOpaque),
		placement.SchemaUnclassified(reflect.TypeFor[awsSSOScopeSnapshot](), "awsSSOScopeSnapshot", localDispatchFields, localDispatchOpaque),
		placement.SchemaUnclassified(reflect.TypeFor[adoEntraScopeSnapshot](), "adoEntraScopeSnapshot", localDispatchFields, localDispatchOpaque),
		placement.SchemaUnclassified(reflect.TypeFor[dispatchParams](), "dispatchParams", localDispatchFields, localDispatchOpaque),
		placement.SchemaUnclassified(reflect.TypeFor[dispatchCeiling](), "dispatchCeiling", localDispatchFields, localDispatchOpaque),
		placement.SchemaUnclassified(reflect.TypeFor[llmTransport](), "llmTransport", localDispatchFields, localDispatchOpaque),
		placement.SchemaUnclassified(reflect.TypeFor[adoEntraRun](), "adoEntraRun", localDispatchFields, localDispatchOpaque),
		placement.SchemaUnclassified(reflect.TypeFor[types.SiteConfig](), "SiteConfig", localDispatchFields, localDispatchOpaque),
	)
}
