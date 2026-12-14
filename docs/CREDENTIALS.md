# How a credential reaches a run

- A run needs credentials for the services it calls. This page says where each one is while the run works, and why.
- For most kinds the egress proxy adds the credential to the outbound request, and Wardyn places no copy in the sandbox.
- A policy or a component can deliver a secret into the sandbox as an environment variable or a file, and one Git mode places a credential there too.
- Each shape leaves a residual; [Residuals](#residuals) states them and what bounds each.
- How secrets are stored and encrypted is a different question: see [Secrets and keys](operations/secrets-and-keys.md).

## The idea

- A destination checks the credential on the request it receives. It does not check which program wrote it there.
- Wardyn sends a run's outbound traffic through that run's egress proxy (invariant 3 in [`ARCHITECTURE.md`](../ARCHITECTURE.md)).
- So where the proxy can read a request, it can add the credential on the way out, and the workload makes the call without holding the value.
- Where the workload's own program must read the value, or sign with it, the value has to be inside the sandbox.

A credential therefore reaches a destination in one of four shapes:

- **Added at the proxy.** The value stays in the control plane's secret store and the proxy's memory.
- **Minted and added at the proxy.** The control plane creates a short-lived credential for this run, and the proxy adds it. The one exception is a `github_token` grant with no brokered repository set: its minted token goes to the Git credential helper, so it is delivered inside.
- **Delivered inside.** The value is written into the sandbox as a variable or a file (`env_secret`, `file_secret`), or handed to the Git credential helper (`git_pat` with the token broker off). A `github_token` grant with no brokered repository set reaches the helper the same way.
- **Made inside.** The workload derives the credential itself from something else, such as AWS role credentials from a `bedrock_sso` sign-in. With `WARDYN_AWS_SIGV4_AT_PROXY=on` the proxy re-signs the AWS lanes it can, so the role credentials stay out.

For the two inside shapes the workload can read the value, and the proxy checks the host and adds nothing.

<picture><source media="(prefers-color-scheme: dark)" srcset="img/credential-shapes-dark.svg"><img src="img/credential-shapes.svg" alt="Four credential shapes: added at the proxy, minted and added at the proxy, delivered, made inside; the workload can read the last two."></picture>

## Why the proxy can add some credentials and not others

### A credential carried in a request header

- Examples: an API key, an OAuth bearer or subscription token, a brokered Git token, a model-provider key.
- The destination needs to see the value on the HTTP request, and nowhere else.
- The workload's program needs to make the request. It does not need the real value to do that.
- The proxy can add a header only to a request it can read. It reads a request in three places:
  - on its own plain-HTTP routes, which the sandbox is pointed at for model calls and brokered Git ([`internal/egress/proxy/llm_routes.go#Proxy.handleLLMAnthropic`](../internal/egress/proxy/llm_routes.go), [`internal/egress/proxy/git_broker.go#Proxy.handleGitBroker`](../internal/egress/proxy/git_broker.go));
  - inside a TLS connection it terminates with a per-run certificate authority, for the hosts its interception rule admits ([`internal/egress/proxy/mitm.go#Proxy.isMITMHost`](../internal/egress/proxy/mitm.go));
  - on a plain-HTTP forward request to a host that has an injection rule ([`internal/egress/proxy/inject.go#injector.apply`](../internal/egress/proxy/inject.go)).
- An HTTPS connection to any other host is an opaque tunnel: the proxy sees the host name and adds nothing ([`internal/egress/proxy/inject.go#InjectionConfig`](../internal/egress/proxy/inject.go)).
- Before it sets its own header, the proxy removes the credential headers the sandbox put on the request ([`internal/egress/proxy/inject.go#stripSandboxCredentials`](../internal/egress/proxy/inject.go)). Where a rule fills a placeholder instead, the proxy replaces the placeholder in that rule's one header and leaves the request's other headers as the sandbox sent them ([`internal/egress/proxy/inject.go#fillPlaceholder`](../internal/egress/proxy/inject.go)).
- The proxy asks the control plane for the value with the run's token, on a route that has no forward from the sandbox ([`internal/api/injection.go#Server.handleInternalInjection`](../internal/api/injection.go)).
- The sandbox holds an inert placeholder where a tool insists on a value, and otherwise nothing; [the table](#every-kind-side-by-side) says which.

Because the control plane answers each time the proxy asks, it can also renew or replace the credential while the run works:

- On an Azure DevOps `bearer` row, an Entra access token is redeemed from the person's stored refresh token ([`internal/types/secret_sentinels.go#ADOEntraAccessTokenSecret`](../internal/types/secret_sentinels.go)).
- A captured AWS sign-in session is renewed by the control plane, the one party that can store the rotated refresh token ([`internal/api/awssso_refresh.go`](../internal/api/awssso_refresh.go)).
- A GitHub App installation token is minted for the repositories the run was granted ([`internal/broker/github.go#githubMinter.MintInstallationToken`](../internal/broker/github.go)).
- On a kubectl row, a 10-minute token of the row's service account is minted with the cluster's TokenRequest API ([`internal/api/injection_kubectl_cli.go#mintKubectlToken`](../internal/api/injection_kubectl_cli.go)).
- On an Azure DevOps `minted_pat` row, a token is created for the run and revoked on pause and at the run's end ([How a run's token lives](AZURE-DEVOPS.md#how-a-runs-token-lives-minted_pat)).
- A stored key is read again on a short lease ([`internal/api/injection.go#Server.storedKeyExpiry`](../internal/api/injection.go)).
- An approval-gated `api_key` grant is refused when a policy, ceiling, boundary, preset, template or governance overlay save adds or changes it:
  - a launch that carries one, inline or by overlay, runs with the key left out;
  - one saved earlier is never added: Wardyn leaves it off the rules the proxy loads at start ([`internal/api/runs_create_grants.go#Server.persistRunGrants`](../internal/api/runs_create_grants.go), [`internal/egress/proxy/server.go#newServer`](../internal/egress/proxy/server.go)), and its mint answers without the key ([`internal/broker/broker_mint_kinds.go#Broker.mintAPIKey`](../internal/broker/broker_mint_kinds.go)). No run can use that key.
- The proxy asks again from `5m` before the lease ends, on the next request ([`internal/egress/proxy/inject.go#injectRefreshMargin`](../internal/egress/proxy/inject.go)).
- A definitive refusal, such as a key removed from the store, stops the header at the proxy's next ask. A removed key can therefore still be added for up to `5m` after the removal, or `10m` for a provider key, whose lease is `15m` ([`internal/api/injection_provider_key.go#providerKeyRecheck`](../internal/api/injection_provider_key.go)); after a refusal, nothing is added past its lease.
- While the control plane does not answer (a `503` or a transport error), the proxy keeps adding the last good value for up to `15m` past the lease ([`internal/egress/proxy/inject.go#injEntry.lastGood`](../internal/egress/proxy/inject.go)), never past the credential's own expiry. Stored keys, component secrets and model keys state none. `WARDYN_PROXY_STALE_CREDENTIAL_MAX` shortens the `15m` ([ENV.md](ENV.md)).

### Bring your own app, not a harness

- An app that carries its own model SDK, in a custom image or a command run, has no harness to point it at the proxy. Wardyn exports the brokered route in `WARDYN_LLM_BASE_URL`.
- Use the exported value unchanged as the SDK's base URL. It is the supported way for an app to get brokered model access: the proxy adds the provider's credential on that route.
- The value is the brokered base of one model family, the first lane of the run that has a provider:
  - Anthropic: `$WARDYN_PROXY_URL/wardyn/llm/anthropic`;
  - OpenAI: `$WARDYN_PROXY_URL/wardyn/llm/openai/v1` when the provider's gateway has no path prefix, and `$WARDYN_PROXY_URL/wardyn/llm/openai` when the gateway already supplies its own prefix, so the path is not doubled.
- Whether a direct HTTPS call to the gateway host is credentialed depends on whether the proxy terminates TLS for that host and on the run's egress policy, so do not rely on it.
- The key the SDK sends stays the placeholder `wardyn-proxy-injected`. Never put a real key in the image or the run's env.
- It is set in every run that has a model lane: a run's own harness, a command run that carries harnesses, a custom image. A plain command run with no harness has no model lane, so an app-only run needs a harness and a model provider on the run to get it.
  - With several harnesses it holds the first lane that has a configured provider on a brokered route. A lane with no provider counts only when no lane has one, and then the route answers with the proxy's explanation.
  - It is unset in a run with no model lane, and in a run whose lanes are all on a subscription, Bedrock or Azure provider, which have no brokered route.
- Wardyn does not also set `ANTHROPIC_BASE_URL` on a key lane's run for an app: a harness run reads that name from its image, and setting it could change that run's behaviour. Pass the variable to the SDK yourself.

Pick the example for the run's family; they are alternatives.

```python
import os
import anthropic

client = anthropic.Anthropic(base_url=os.environ["WARDYN_LLM_BASE_URL"], api_key="wardyn-proxy-injected")
```

```python
import os
import openai

client = openai.OpenAI(base_url=os.environ["WARDYN_LLM_BASE_URL"], api_key="wardyn-proxy-injected")
```

- Or leave the constructor alone and give the SDK its own name before the app starts, for that one command: `ANTHROPIC_BASE_URL="$WARDYN_LLM_BASE_URL" python app.py`, or `OPENAI_BASE_URL="$WARDYN_LLM_BASE_URL" python app.py`. In a shell script, `export` the assignment first.

### A value the program reads itself

- Examples: a command-line tool that reads `$TOKEN`, or a tool that opens a credentials file.
- The program reads the value into its own memory. It often does something with it the proxy does not see:
  - it signs a request locally;
  - it speaks a protocol that is not HTTP;
  - it calls a host that has no injection rule.
- A value in a process's memory is in the sandbox, and no step at the proxy changes that.
- Wardyn delivers such a value with an `env_secret` or a `file_secret` grant, resolved when the run is dispatched ([`internal/types/types.go#GrantEnvSecret`](../internal/types/types.go), `GrantFileSecret`).

Who may deliver one:

- **On an operator's own run**, the policy may carry either grant; a grant that names a reserved platform secret is not delivered ([`internal/api/runs_dispatch_secrets.go#Server.resolveEnvSecretGrants`](../internal/api/runs_dispatch_secrets.go)).
- An operator is the admin role, the admin token, or any caller where no sign-in is configured ([`internal/api/http.go#Server.isOperator`](../internal/api/http.go)).
- A device, a portal acting for a person and the identity provider's SCIM connector are never operators, even where no sign-in is configured ([`internal/api/delegation.go#neverOperator`](../internal/api/delegation.go)).
- **On anyone else's run**, both grants are dropped from the policy unless the operator sets `WARDYN_ALLOW_USER_ENV_SECRET` ([ENV.md](ENV.md)), whichever route the policy arrives by ([`internal/api/inline_policy_bounds.go#Server.boundEnvSecretPosture`](../internal/api/inline_policy_bounds.go)).
- With that switch set, a member's own inline grant must still match a pairing in the member's ceiling ([`internal/api/inline_policy_secrets.go#Server.filterUserGrants`](../internal/api/inline_policy_secrets.go)).
- **A component** delivers the launching person's own secret: its variable and file grants are `owner_only`, with no fallback to an operator secret of the same name ([`internal/api/components_run.go#componentGrant`](../internal/api/components_run.go)).
- Defining a component of one's own is on by default. Where the `feature` capability is not enforced, everyone may until a deny row names `custom_component`; where it is enforced, a person needs an allow row ([`internal/api/capabilities.go#featureCustomComponent`](../internal/api/capabilities.go)).
- An MCP server that starts from a command ([`WARDYN_MCP_OWN_SANDBOX`](ENV.md#wardyn_mcp_own_sandbox) and the organisation's Local MCP servers setting) delivers its secrets like any component, into its own sandbox and never the agent's. Its variable and file secrets enter that sandbox, and a header secret for one of its hosts is added by that sandbox's own proxy.
- A remote MCP server's header secret is added by the broker and never enters the sandbox.
- An organisation can refuse variable and file delivery by every component with `components.deny_resident_delivery` ([`internal/types/site_config.go#ComponentSettings`](../internal/types/site_config.go)).

What Wardyn does for a delivered value:

- It records the value for output masking before the sandbox is created ([`internal/api/runs_dispatch_files.go#Server.completeMaskManifestWithFileSecrets`](../internal/api/runs_dispatch_files.go)).
- It audits the delivery by variable or file name and by secret name, without the value (`run.env_secret.resolve`, `run.file_secret.resolve`).
- With `detect_secrets` on in the policy's `llm_inspection`, it adds the whole value to the known-secret corpus, so a prompt that quotes it can be refused ([POLICIES.md](POLICIES.md#llm_inspection--llminspectionspec)).
- It writes a file under `/run/wardyn/secrets` ([`internal/runner/managed_files.go#ComponentSecretDir`](../internal/runner/managed_files.go)).
  - On Docker the file is mode `0400`, owned by the workload's user ([`internal/runner/docker/managed_files.go#managedFilesTar`](../internal/runner/docker/managed_files.go)).
  - On Kubernetes an init container running as the workload's user copies it into a memory-backed volume, at mode `0400` and owned by that user. The Secret volume is not mounted in the workload's containers ([`internal/runner/k8s/agent_secrets.go#agentSecretVolumes`](../internal/runner/k8s/agent_secrets.go)).
  - On Kubernetes a `file_secret` or component file is deleted after its first read; a tool that needs it twice must copy it ([`internal/runner/k8s/agent_secrets.go#wipeAfterReadScript`](../internal/runner/k8s/agent_secrets.go)).
- A `file_secret` grant on a runner that cannot deliver a file fails the run ([`internal/api/runs_dispatch_files.go#Server.fileSecretRunnerDelivers`](../internal/api/runs_dispatch_files.go)).
- On Kubernetes, a delivered file beside a shared drive is refused ([`internal/runner/k8s/managed_files.go#errAgentSecretBesideShare`](../internal/runner/k8s/managed_files.go)).
- With `WARDYN_ENV_SECRET_PLACEHOLDERS` or `WARDYN_FILE_SECRET_PLACEHOLDERS` on, a grant whose scope names a `host` puts a placeholder in the sandbox instead of the value, when it meets the limits below. Both are on by default since 0.11.0.
  - One trailing line break is dropped. A value with a line break inside goes in as it is, audited as a `run.secret_placeholder.resolve` failure.
  - So does a value whose host is not an exact allowlist entry or already carries another credential, or whose injection grant or rule failed. The row's `cause` names which ([AUDIT-ACTIONS.md](AUDIT-ACTIONS.md)).
  - The proxy replaces the placeholder with the value in the `Authorization` header of requests to that host ([`internal/api/runs_dispatch_placeholders.go#Server.authorSecretPlaceholder`](../internal/api/runs_dispatch_placeholders.go)).
  - It replaces the placeholder's exact bytes only where they already appear in that header, and adds the value to no request without them. A placeholder in Basic auth's base64, another header, the URL or the body passes unchanged ([`internal/egress/proxy/inject.go#fillPlaceholder`](../internal/egress/proxy/inject.go)).
  - A program that uses a placeholder grant's value any other way, such as signing locally, fails.
  - With `WARDYN_PROXY_RESPONSE_SCRUB` off, a host that echoes the request header back returns the value to the sandbox. The exception is a model gateway route carrying the identity token, which is always scrubbed ([`internal/egress/proxy/gateway_identity.go#Proxy.relayGatewayRoute`](../internal/egress/proxy/gateway_identity.go)).
  - `WARDYN_RUNNER_SECRET_PLACEHOLDERS`, a separate switch also on by default, does the same for a `runner_resident` grant, whatever the other two say: the runner gets the placeholder, and the organisation's egress fills it ([`internal/api/runs_dispatch_placeholders.go#Server.placeResidentEnvSecrets`](../internal/api/runs_dispatch_placeholders.go)).
- It skips a grant it cannot honour, and leaves the variable or file absent; it does not set a blank ([`internal/api/runs_dispatch_files.go#Server.resolveFileSecretGrants`](../internal/api/runs_dispatch_files.go)).

What it does not do:

- There is no mint, no expiry and no revocation. The broker refuses both kinds at its mint route ([`internal/broker/broker.go#Broker.mintKind`](../internal/broker/broker.go)).
- Ending the run stops the process. It does not un-disclose a value the workload already read.

### A Git credential

Git over HTTPS can be brokered, because the proxy can serve the Git request itself:

- **GitHub App lane (`github_token`).** The sandbox's Git is pointed at the proxy's `/wardyn/gh/` route. The proxy mints a repo-scoped installation token and sets it on the outbound request ([`internal/egress/proxy/git_broker.go#Proxy.handleGitBroker`](../internal/egress/proxy/git_broker.go)).
- **Token broker (`git_pat`).** With `WARDYN_GIT_PAT_BROKER=on`, the default, the proxy serves `/wardyn/git/<host>/` and sets Basic auth on the outbound request ([`internal/egress/proxy/pat_broker.go#Proxy.handlePATBroker`](../internal/egress/proxy/pat_broker.go)).
- **Azure DevOps per-person lane.** The proxy adds the person's own credential to Git requests, and on Azure DevOps Services to REST requests ([`internal/egress/proxy/pat_broker_entra.go#Proxy.serveADOGit`](../internal/egress/proxy/pat_broker_entra.go)). The row's `token_mode` picks which credential: see [Choosing how people connect](AZURE-DEVOPS.md#choosing-how-people-connect).
- **SSH key lane (`ssh_key`).** The proxy holds the key and acts as the SSH agent, signing only a sign-in for that key ([`internal/egress/proxy/ssh_agent.go#Proxy.handleSSHAgent`](../internal/egress/proxy/ssh_agent.go)). `ssh` reaches it through a per-command socket ([`cmd/wardyn-git-helper/sshagent.go`](../cmd/wardyn-git-helper/sshagent.go)).
- Its mint route never returns the key, and the broker issues it once per run unless approval-gated ([`internal/egress/proxy/local_routes.go#Proxy.relayControlPlane`](../internal/egress/proxy/local_routes.go), [`internal/broker/mint_prepare.go#Broker.checkedMintRow`](../internal/broker/mint_prepare.go)).
- The `claude-code` image's start script and the stub close the agent after their clones; an image whose start script does not leaves it open for the run ([`deploy/images/common/agent-run-lib.sh#close_ssh_agent`](../deploy/images/common/agent-run-lib.sh), the [threat model](../threatmodel/THREAT-MODEL.md) residual).
- On the first two lanes the proxy refuses a mint request from the sandbox for the same grant ([`internal/egress/proxy/local_routes.go#Proxy.handleBrokerMint`](../internal/egress/proxy/local_routes.go)).

One mode places a Git credential inside the sandbox:

- **`git_pat` with `WARDYN_GIT_PAT_BROKER=off`.** The helper inside the sandbox obtains the token and prints it to Git ([`cmd/wardyn-git-helper/main.go`](../cmd/wardyn-git-helper/main.go)).
  - Since 0.10.0 only an operator's run may hold it: a member's run is refused with `git_pat_broker_off_resident`, and `WARDYN_GIT_PAT_BROKER_OFF_REFUSED`, on by default since 0.11.0, refuses operators' runs too ([`internal/api/runs_dispatch_pat_scope.go#brokerOffPATRefusal`](../internal/api/runs_dispatch_pat_scope.go)).
- For a forge the run holds a `github_token` grant for, a co-declared `ssh_key` or `git_pat` grant is refused when the policy is written and withheld at dispatch ([`internal/api/policy.go#validateGrantLaneExclusivity`](../internal/api/policy.go), [`internal/api/runs_dispatch_gitbroker.go#dropBrokeredGrants`](../internal/api/runs_dispatch_gitbroker.go)).

### A cloud credential made inside

- On a `bedrock_sso` model provider, the AWS SDK inside the sandbox exchanges the sign-in session for short-lived role credentials and signs each request with them.
- The signature is computed in the workload's process, so those role credentials are inside the sandbox on every such run whose lane the proxy does not re-sign ([`internal/api/credential_residency.go#kindResidency`](../internal/api/credential_residency.go)).
- With `WARDYN_AWS_SIGV4_AT_PROXY=on` (on by default since 0.11.0) the role's credentials never enter the sandbox of a lane the proxy re-signs on an organisation's runner. The sandbox's profile gets a placeholder key pair in place of the SSO session, and the proxy signs each request again with role credentials it gets itself ([`internal/egress/proxy/aws_sigv4.go`](../internal/egress/proxy/aws_sigv4.go)).
- On a person's own runner, the run's proxy on that computer re-signs the lane the same way ([`internal/placement/classify.go`](../internal/placement/classify.go)). Not verified end to end on a person's runner.
- It applies to a lane only when the proxy can re-sign every one of its hosts on port 443, Bedrock's AWS-made PrivateLink names included ([ENV.md](ENV.md#wardyn_aws_sigv4_at_proxy)).
  - One host it cannot re-sign keeps the whole lane on its old path, with the role credentials in the sandbox ([`internal/api/runs_dispatch_aws_sigv4.go#Server.awsSigV4Hosts`](../internal/api/runs_dispatch_aws_sigv4.go)).
  - Such a host is a wildcard, another PrivateLink endpoint, a dual-stack host, a port other than 443, GovCloud IAM or a test endpoint.
  - To refuse such a run instead, list its placement in `WARDYN_AWS_SIGV4_REQUIRED` (`remote`, `local` or both): the run is then refused at dispatch and nothing starts ([ENV.md](ENV.md#wardyn_aws_sigv4_required)).
  - A `bedrock_sso` provider with run identity on is the exception: its gateway is signed for as its regional Bedrock host, and a run the proxy cannot sign for is refused ([AI gateway](operations/ai-gateway.md#bedrock-with-sso-sign-in)).
- What the proxy cannot re-sign it refuses with a named reason rather than send: presigned URLs, SigV4a, chunk-signed uploads and event-stream request bodies. It also refuses STS actions other than `GetCallerIdentity`, and IAM actions other than reads (`Get`, `List`, `Simulate`, `Generate`). [ENV.md](ENV.md#wardyn_aws_sigv4_at_proxy) lists them.
- What the role may create or read, the sandbox can obtain through the proxy; the role's own policy bounds that, not this switch.
  - A token API the role may call (for example ECR or CodeArtifact GetAuthorizationToken) returns a usable credential into the sandbox.
  - On a re-signed host the proxy refuses every IAM write, so the sandbox cannot use the role to let an outside identity assume it.
- An AWS CLI component's `aws` gets them the same way, for the account and permission set the component pins. It caches them under `~/.aws/cli/cache`, which is a link onto the sandbox's `/tmp` memory file system, so the cache ends with the sandbox ([`deploy/images/common/agent-run-lib.sh#link_aws_cli_cache_to_tmpfs`](../deploy/images/common/agent-run-lib.sh)).
- Their lifetime is the IAM Identity Center permission set's session duration, set in AWS: `GetRoleCredentials` takes no duration, so Wardyn cannot shorten it. Set the permission set to `PT1H`, the shortest AWS allows, to bound them.
- A Docker sandbox kept after its run ends, on a run Wardyn staged an AWS profile for, has `~/.aws/cli/cache` and `~/.aws/sso/cache` deleted just before it stops ([`internal/runner/docker/aws_cache_wipe.go#Driver.wipeAWSCaches`](../internal/runner/docker/aws_cache_wipe.go)).
- An AWS client still running could write a cache back in the moment between the wipe and the stop.
- A wipe that fails is recorded on the run's `run.ended` row as `aws_cache_wipe: failed`, with its reason, for an end the control plane serves. On an end a remote or offline runner serves, it is in that runner's log only. Every other end removes the container or the pod, and the caches with it.
- The session they come from is a header credential. The proxy adds it and the sandbox's token cache holds a placeholder ([`internal/api/runs_bedrock.go#awsSSOCacheFileContents`](../internal/api/runs_bedrock.go)). `WARDYN_AWS_SSO_PROXY_INJECT=off`, which put the access token in the cache, was removed in 0.10.0 and refuses boot ([`cmd/wardynd/boot_posture.go#refuseAWSSSOProxyInjectOff`](../cmd/wardynd/boot_posture.go)).
- An AWS sign-in `wardynd` runs itself (`WARDYN_AWS_SIGNIN=server`, the default) starts no sandbox. `wardynd` holds the device code and the client secret, and stores the person's AWS session in their own namespace.
- A sign-in sandbox is the other case: its purpose is to obtain a credential that does not exist yet, so there is nothing to add ([`internal/api/provider_signin.go#Server.handleProviderSignIn`](../internal/api/provider_signin.go)).
  - Once the capture is stored, the AWS helper deletes its token caches and clears its pane's history, and the sandbox is stopped seconds later ([`cmd/wardyn-aws-sso/main.go#wipeCapturedCaches`](../cmd/wardyn-aws-sso/main.go), [`internal/api/ssotoken.go#signInCaptureKillGrace`](../internal/api/ssotoken.go)). A Claude paste capture stops its sandbox the same way ([`internal/api/provider_signin.go#Server.handleProviderSignInCapture`](../internal/api/provider_signin.go)).

## Every kind, side by side

- "Masked" means the value's exact bytes are replaced in the output Wardyn relays or stores; [Residuals](#residuals) says where that stops.
- "No copy placed" describes what Wardyn delivers. It is not a promise about what a destination sends back.

| Credential | The real value lives | The sandbox holds | Readable inside by | Masked in output | How it ends | Residual |
|---|---|---|---|---|---|---|
| Model key or endpoint token: provider kinds `anthropic_api_key`, `openai_api_key`, `custom_endpoint`, `bedrock_bearer`, and `local_model` when its `auth` is set (with none, no credential exists) ([`internal/types/model_provider.go`](../internal/types/model_provider.go)) | The person's own row in the secret store, and the proxy's memory ([`internal/api/injection_provider_key.go#Server.resolveProviderKeyInjection`](../internal/api/injection_provider_key.go)) | The placeholder `wardyn-proxy-injected` in the `claude-code` or `codex-cli` key variable; the `none` harness is wired with no model credential ([`internal/api/runs_dispatch_provider.go#Server.applyProviderEnv`](../internal/api/runs_dispatch_provider.go), [`internal/api/provider_bedrock.go#Server.providerBedrockTransport`](../internal/api/provider_bedrock.go)) | Any process reads the placeholder; the proxy strips it from the request ([`internal/egress/proxy/inject.go#stripSandboxCredentials`](../internal/egress/proxy/inject.go)) | Yes, verbatim ([`internal/api/mask_manifest.go#Server.refuseUnmasked`](../internal/api/mask_manifest.go)) | Good for `15m`, then re-checked against the provider record ([`internal/api/injection_provider_key.go#providerKeyRecheck`](../internal/api/injection_provider_key.go)); while the control plane does not answer, the last good value for up to `15m` more ([`internal/egress/proxy/inject.go#injEntry.lastGood`](../internal/egress/proxy/inject.go)) | The destination can echo the header back ([`internal/egress/proxy/local_routes.go#relay`](../internal/egress/proxy/local_routes.go)) |
| AI gateway identity token: a provider's `gateway_identity`, off by default ([`internal/gatewayidentity/signer.go#Signer.Sign`](../internal/gatewayidentity/signer.go)) | The signing key in `wardynd` only; the token in the proxy's memory, on that provider's route only ([`internal/egress/proxy/gateway_identity.go`](../internal/egress/proxy/gateway_identity.go)) | Nothing | Nothing inside reads it; any process can spend it | Yes, and a response on the route is always scrubbed ([`internal/egress/proxy/gateway_identity.go#Proxy.relayGatewayRoute`](../internal/egress/proxy/gateway_identity.go)) | Within one token life of the last mint, 60 to 600 seconds with 600 the default; a kill stops new ones | It names the person to the gateway; see [Residuals](#residuals) |
| Subscription sign-in token: provider kind `anthropic_subscription` ([`internal/types/model_provider.go`](../internal/types/model_provider.go)) | The person's captured sign-in, in their own namespace ([`internal/api/provider_subscription.go#Server.resolveProviderSubscriptionInjection`](../internal/api/provider_subscription.go)) | An inert sentinel credentials file, passed in a variable ([`internal/api/harnesscred.go#managedSentinelCredsB64`](../internal/api/harnesscred.go)) | Any process reads the sentinel, which carries no secret ([`internal/api/harnesscred.go#managedSentinelAccessToken`](../internal/api/harnesscred.go)) | Yes, verbatim ([`internal/api/mask_manifest.go#Server.refuseUnmasked`](../internal/api/mask_manifest.go)) | Read again on the stored-key lease, or at the token's own expiry when that is sooner ([`internal/api/injection.go#Server.subscriptionLease`](../internal/api/injection.go)) | Header echo ([`internal/egress/proxy/local_routes.go#relay`](../internal/egress/proxy/local_routes.go)) |
| Entra sign-in for a model endpoint: provider kind `azure_foundry` ([`internal/types/model_provider.go`](../internal/types/model_provider.go)) | Nowhere: a provider of this kind cannot be saved ([`internal/api/model_providers_azure.go#azureFoundryGateReady`](../internal/api/model_providers_azure.go)) | Nothing ([`internal/api/model_providers_azure.go#azureFoundryGateReady`](../internal/api/model_providers_azure.go)) | Nothing to read ([`internal/api/model_providers_azure.go#azureFoundryGateReady`](../internal/api/model_providers_azure.go)) | Not applicable ([`internal/api/model_providers_azure.go#azureFoundryGateReady`](../internal/api/model_providers_azure.go)) | Not applicable ([`internal/api/model_providers_azure.go#azureFoundryGateReady`](../internal/api/model_providers_azure.go)) | None while the kind is switched off ([`internal/api/model_providers_azure.go#azureFoundryGateReady`](../internal/api/model_providers_azure.go)) |
| AWS sign-in session: provider kind `bedrock_sso` ([`internal/types/model_provider.go`](../internal/types/model_provider.go)) | The person's captured session in the store; the proxy adds it as `x-amz-sso_bearer_token` ([`internal/api/injection_awssso.go#Server.resolveAWSSSOInjection`](../internal/api/injection_awssso.go)) | A generated AWS config, and a token cache with a placeholder ([`internal/api/runs_bedrock.go#awsSSOCacheFileContents`](../internal/api/runs_bedrock.go)) | No one: the `off` mode that placed the token was removed in 0.10.0 ([`cmd/wardynd/boot_posture.go#refuseAWSSSOProxyInjectOff`](../cmd/wardynd/boot_posture.go)) | Yes, verbatim ([`internal/api/mask_manifest.go#Server.refuseUnmasked`](../internal/api/mask_manifest.go)) | Wardyn cannot revoke the session; see the captured-AWS-SSO row in the [threat model](../threatmodel/THREAT-MODEL.md#51a-llm-egress-content-inspection--the-honest-claims-contract) | The role credentials in the next row ([`internal/api/credential_residency.go#kindResidency`](../internal/api/credential_residency.go)) |
| AWS role credentials made from that session, on a `bedrock_sso` run; not on a lane the proxy re-signs, see [A cloud credential made inside](#a-cloud-credential-made-inside) ([`internal/api/credential_residency.go`](../internal/api/credential_residency.go)) | In the workload's own AWS SDK ([`internal/api/credential_residency.go#kindResidency`](../internal/api/credential_residency.go)) | The live role credentials ([`internal/api/credential_residency.go#residencySandbox`](../internal/api/credential_residency.go)) | Code in the sandbox ([`internal/api/runs_dispatch_llm.go#Server.applyBedrockTransport`](../internal/api/runs_dispatch_llm.go)) | No: Wardyn does not see these values ([threat model](../threatmodel/THREAT-MODEL.md#51a-llm-egress-content-inspection--the-honest-claims-contract)) | At their own lifetime, set outside Wardyn ([threat model](../threatmodel/THREAT-MODEL.md#51a-llm-egress-content-inspection--the-honest-claims-contract)) | Bounded by the role's scope and lifetime, both set outside Wardyn ([threat model](../threatmodel/THREAT-MODEL.md#51a-llm-egress-content-inspection--the-honest-claims-contract)) |
| `api_key` grant: a stored key for one host and one header ([POLICIES.md](POLICIES.md#api_key)) | A stored secret: the run owner's row, then the operator's unless `owner_only` ([`internal/api/injection.go#Server.handleInternalInjection`](../internal/api/injection.go)) | No copy placed ([`internal/broker/broker_mint_kinds.go#Broker.mintAPIKey`](../internal/broker/broker_mint_kinds.go)) | No copy placed ([`internal/broker/broker_mint_kinds.go#Broker.mintAPIKey`](../internal/broker/broker_mint_kinds.go)) | Yes, verbatim ([`internal/api/mask_manifest.go#Server.refuseUnmasked`](../internal/api/mask_manifest.go)) | Good for `10m` ([`internal/api/injection.go#Server.storedKeyExpiry`](../internal/api/injection.go)); while the control plane does not answer, the last good value for up to `15m` more ([`internal/egress/proxy/inject.go#injEntry.lastGood`](../internal/egress/proxy/inject.go)). An approval-gated one is never injected and its mint holds no key, so no run can use it ([`internal/api/runs_create_grants.go#Server.persistRunGrants`](../internal/api/runs_create_grants.go)) | Header echo. Added only where the proxy reads the request ([`internal/egress/proxy/inject.go#InjectionConfig`](../internal/egress/proxy/inject.go)) |
| Component secret delivered as a header ([`internal/types/component.go`](../internal/types/component.go)) | The person's own secret, or the operator's for a `shared` one ([`internal/api/runs_scm.go#injectionGrantRead`](../internal/api/runs_scm.go)) | No copy placed ([`internal/types/component.go#ComponentDeliveryHeader`](../internal/types/component.go)) | No copy placed ([`internal/api/components_run.go#componentGrant`](../internal/api/components_run.go)) | Yes, verbatim ([`internal/api/mask_manifest.go#Server.refuseUnmasked`](../internal/api/mask_manifest.go)) | Good for `10m` ([`internal/api/injection.go#Server.storedKeyExpiry`](../internal/api/injection.go)); while the control plane does not answer, the last good value for up to `15m` more ([`internal/egress/proxy/inject.go#injEntry.lastGood`](../internal/egress/proxy/inject.go)) | Header echo; for `shared`, of the operator's value ([`internal/egress/proxy/local_routes.go#relay`](../internal/egress/proxy/local_routes.go)) |
| Secret-backed gateway header (`secret: shared`) | The operator's namespace, bound to the gateway's address | No copy placed | No copy placed | Yes, verbatim | Good for `15m` ([`internal/api/injection_provider_header.go#Server.resolveProviderHeaderInjection`](../internal/api/injection_provider_header.go)) | Header echo; see below |
| `github_token` grant: a GitHub App installation token ([POLICIES.md](POLICIES.md#github_token)) | Minted by the control plane; held in the proxy's memory ([`internal/egress/proxy/git_broker.go#Proxy.handleGitBroker`](../internal/egress/proxy/git_broker.go)) | The grant's id, which the proxy refuses to mint for the sandbox ([`internal/egress/proxy/git_broker.go#Proxy.isBrokeredGitGrant`](../internal/egress/proxy/git_broker.go)) | No copy placed on a run brokered for at least one repository ([`internal/egress/proxy/local_routes.go#Proxy.handleBrokerMint`](../internal/egress/proxy/local_routes.go)) | Yes, verbatim ([`internal/broker/broker.go#Broker.maskMinted`](../internal/broker/broker.go)) | It expires within `1h`; after the run's revoke, a worker hands its sealed copy back to GitHub, retrying until it expires ([`internal/broker/revoke.go#revokeNote`](../internal/broker/revoke.go)). The proxy stops adding it once it has gone 30 minutes without renewing its run token ([`internal/egress/proxy/git_broker.go#Proxy.brokeredToken`](../internal/egress/proxy/git_broker.go)) | A token with no sealed copy (an older mint, a run with no masking manifest, or its owner erased), or one GitHub never takes back, lives to its expiry after the run ends ([`internal/broker/revoke.go#revokeNote`](../internal/broker/revoke.go)) |
| `git_pat` grant: a stored token for another forge ([POLICIES.md](POLICIES.md#git_pat)) | A stored secret; the proxy's memory while the broker is on ([`internal/egress/proxy/pat_broker.go#Proxy.handlePATBroker`](../internal/egress/proxy/pat_broker.go)) | No copy placed while the broker is on; the token itself with `WARDYN_GIT_PAT_BROKER=off`, on an operator's run only and only with `WARDYN_GIT_PAT_BROKER_OFF_REFUSED=false` ([`internal/broker/broker_mint_kinds.go#Broker.mintGitPAT`](../internal/broker/broker_mint_kinds.go), [`internal/api/runs_dispatch_pat_scope.go#brokerOffPATRefusal`](../internal/api/runs_dispatch_pat_scope.go)) | In the `off` mode: Git, and a caller that posts the grant id to the mint route ([threat model](../threatmodel/THREAT-MODEL.md#51a-llm-egress-content-inspection--the-honest-claims-contract)) | Yes, verbatim ([`internal/broker/broker.go#Broker.maskMinted`](../internal/broker/broker.go)) | The operator rotates it at the forge; Wardyn cannot expire it ([`internal/broker/revoke.go#revokeNote`](../internal/broker/revoke.go)). Through the PAT broker, the proxy stops adding it once it has gone 30 minutes without renewing its run token ([`internal/egress/proxy/git_broker.go#Proxy.brokeredToken`](../internal/egress/proxy/git_broker.go)) | The token keeps the scope its forge issued; the broker narrows the run, not the token ([POLICIES.md](POLICIES.md#git_pat)) |
| A person's own GitHub token: a `git_pat` grant for github.com decided by a GitHub row with `credential_source: per_user` ([operations/provider-policy.md](operations/provider-policy.md)) | The person's own namespace, under a sealed name, bound to their numeric GitHub user id; the proxy's memory ([`internal/api/gh_own_pat.go#Server.handlePutGitHubOwnPAT`](../internal/api/gh_own_pat.go), [`internal/broker/broker_mint_kinds.go#Broker.mintGitHubOwnToken`](../internal/broker/broker_mint_kinds.go)) | No copy: the launch is refused while the PAT broker is off or on the person's own runner, and the mint door refuses it while the broker is off ([`internal/api/gh_own_pat_run.go#Server.usableGitHubOwnToken`](../internal/api/gh_own_pat_run.go), [`internal/api/gh_own_pat_run.go#Server.refuseResidentGitHubOwnToken`](../internal/api/gh_own_pat_run.go)) | Nothing inside the sandbox | Yes, verbatim ([`internal/broker/broker.go#Broker.maskMinted`](../internal/broker/broker.go)) | The person removes Wardyn's copy, or it reaches the expiry they entered; Wardyn cannot revoke it at GitHub | Only fine-grained tokens are taken, so it reaches only the repositories the person chose; the expiry is the person's, not checked with GitHub |
| Azure DevOps per-person credential: `minted_pat`, `bearer` or `own_pat` ([AZURE-DEVOPS.md](AZURE-DEVOPS.md#choosing-how-people-connect)) | The person's sign-in or pasted token in the store; the control plane resolves it for the proxy ([`internal/api/injection_ado.go#Server.resolveADOInjection`](../internal/api/injection_ado.go)) | An inert placeholder in `AZURE_DEVOPS_EXT_PAT` ([`internal/api/runs_dispatch_ado_inject.go#adoEntraPlaceholderEnv`](../internal/api/runs_dispatch_ado_inject.go), and on an Azure DevOps Services run an Azure CLI token cache holding a placeholder ([`internal/api/runs_dispatch_ado_azure_cli.go#Server.signInADOAzureCLI`](../internal/api/runs_dispatch_ado_azure_cli.go))) | Any process reads the placeholder ([`internal/api/runs_dispatch_ado_inject.go#adoEntraPlaceholderValue`](../internal/api/runs_dispatch_ado_inject.go)) | Yes, verbatim ([`internal/api/mask_manifest.go#Server.refuseUnmasked`](../internal/api/mask_manifest.go)) | By mode: revoked at the run's end, renewed hourly, or not revocable by Wardyn ([AZURE-DEVOPS.md](AZURE-DEVOPS.md#choosing-how-people-connect)) | On `bearer` the token carries every scope the person consented to; the proxy's own check bounds the run ([`internal/types/secret_sentinels.go#ADOEntraAccessTokenSecret`](../internal/types/secret_sentinels.go)) |
| kubectl row's service-account token, with `WARDYN_KUBECTL_CLI` on ([ENV.md](ENV.md#wardyn_kubectl_cli)) | The token an admin registered, in the operator namespace; the 10-minute token minted from it, in the proxy's memory ([`internal/api/injection_kubectl_cli.go#Server.resolveKubectlCLIInjection`](../internal/api/injection_kubectl_cli.go)) | A `~/.kube/config` with the run's CA and an inert token ([`internal/api/cli_kubectl.go#kubectlCLIFiles`](../internal/api/cli_kubectl.go)) | Any process reads the inert token; the proxy strips it from the request ([`internal/egress/proxy/kube_api_door.go#Proxy.serveKubeAPI`](../internal/egress/proxy/kube_api_door.go)) | Yes, verbatim ([`internal/api/mask_manifest.go#Server.refuseUnmasked`](../internal/api/mask_manifest.go)) | A minted token is replaced on the stored-key lease and is valid at the cluster for `10m` ([`internal/api/cli_kubectl.go#kubectlTokenLifetimeSec`](../internal/api/cli_kubectl.go)); the admin rotates the registered one | The cluster's audit log names the service account, not the person. With `write`, a workload's log is readable, so the door refuses one that mounts a service account token, a Secret or the host ([`internal/egress/proxy/kube_api_door_podspec.go#kubeAPIDoor.admitPodSpec`](../internal/egress/proxy/kube_api_door_podspec.go)). Recipes: [Brokered operations](operations/brokered-operations.md#kubectl-restart-and-approve-each-change) |
| `env_secret` grant, or a component secret delivered as a variable ([POLICIES.md](POLICIES.md#env_secret)) | A stored secret, copied into the sandbox at dispatch ([`internal/api/runs_dispatch_secrets.go#Server.resolveEnvSecretGrants`](../internal/api/runs_dispatch_secrets.go)) | The value, in the variable the grant names ([`internal/api/runs_dispatch_secrets.go#Server.resolveEnvSecretGrants`](../internal/api/runs_dispatch_secrets.go)) | Anything running as the workload's user, for the whole run ([`internal/types/types.go#GrantEnvSecret`](../internal/types/types.go)) | Yes: as stored and without its trailing line break, and, with a line break inside it, with CR LF line ends and each line of at least 8 bytes alone ([`internal/api/runs_dispatch_files.go#envSecretRenderings`](../internal/api/runs_dispatch_files.go)) | It does not: no expiry, nothing to revoke ([`internal/broker/broker.go#Broker.mintKind`](../internal/broker/broker.go)) | Read by any code in the sandbox, and sent wherever the run's policy allows ([`internal/types/types.go#GrantEnvSecret`](../internal/types/types.go)) |
| `file_secret` grant, or a component secret delivered as a file ([`internal/types/types.go`](../internal/types/types.go)) | A stored secret, copied into the sandbox at dispatch ([`internal/api/runs_dispatch_files.go#Server.resolveFileSecretGrants`](../internal/api/runs_dispatch_files.go)) | The value, in a file under `/run/wardyn/secrets` ([`internal/runner/managed_files.go#ComponentSecretDir`](../internal/runner/managed_files.go)) | Docker: the workload's user, mode `0400` ([`internal/runner/docker/managed_files.go#managedFilesTar`](../internal/runner/docker/managed_files.go)). Kubernetes: the workload's user, mode `0400`, until its first read deletes it ([`internal/runner/k8s/agent_secrets.go#agentSecretVolumes`](../internal/runner/k8s/agent_secrets.go)) | Yes: as stored, without its trailing line break, and, with a line break inside it, with CR LF line ends and each line of at least 8 bytes alone ([`internal/api/runs_dispatch_files.go#fileSecretRenderings`](../internal/api/runs_dispatch_files.go)) | It does not: no expiry, nothing to revoke ([`internal/broker/broker.go#Broker.mintKind`](../internal/broker/broker.go)) | Read by any code in the sandbox, and sent wherever the run's policy allows ([`internal/types/types.go#GrantFileSecret`](../internal/types/types.go)) |
| `ssh_key` grant: an SSH private key for Git ([POLICIES.md](POLICIES.md#ssh_key)) | A stored secret; the proxy's memory, for its SSH agent ([`internal/egress/proxy/ssh_agent.go#Proxy.handleSSHAgent`](../internal/egress/proxy/ssh_agent.go)) | No copy placed; the grant id for the whole run ([`deploy/images/claude-code/agent-run#provision_ssh_grants`](../deploy/images/claude-code/agent-run)) | No copy placed; any process can have it signed with until the agent closes ([`internal/egress/proxy/ssh_agent.go#isUserauthRequest`](../internal/egress/proxy/ssh_agent.go)) | Yes, verbatim ([`internal/broker/broker.go#Broker.maskMinted`](../internal/broker/broker.go)) | Dropped when the agent closes; the operator rotates the key at the forge ([`internal/broker/revoke.go#revokeNote`](../internal/broker/revoke.go)) | Signing until the close ([`deploy/images/common/agent-run-lib.sh#close_ssh_agent`](../deploy/images/common/agent-run-lib.sh)) |
| The credential a sign-in sandbox exists to obtain ([`internal/api/provider_signin.go`](../internal/api/provider_signin.go)) | Nowhere yet: the sign-in creates it ([`internal/api/provider_signin.go#Server.handleProviderSignIn`](../internal/api/provider_signin.go)) | The new credential, until the capture is stored; then the sandbox is stopped ([`internal/api/provider_signin.go#Server.handleProviderSignInCapture`](../internal/api/provider_signin.go)) | Code in that sandbox, and the person at its terminal ([`internal/api/harnesscred.go`](../internal/api/harnesscred.go)) | Not applicable: the session is not recorded ([`internal/api/attach_session.go#runIsUnrecordable`](../internal/api/attach_session.go)) | The sandbox stops when idle; the stored capture ends as its row above says ([`internal/api/harnesscred.go`](../internal/api/harnesscred.go)) | There is no cast of what happened inside ([threat model](../threatmodel/THREAT-MODEL.md#51a-llm-egress-content-inspection--the-honest-claims-contract)) |
| A website login made in a desktop sign-in, `WARDYN_DESKTOP_SIGNINS=on` only ([`internal/api/run_desktop_signin.go`](../internal/api/run_desktop_signin.go)) | The website's own cookies, made by the person signing in; Wardyn stores none ([`internal/store/store_desktop_signins.go`](../internal/store/store_desktop_signins.go)) | The person's sign-in browser profile, in a store only the person's uid in the desktop image can open; and, for each site the person shares, that site's cookies in the agent's browser ([`cmd/wardyn-signin/cookies.go`](../cmd/wardyn-signin/cookies.go)) | Before a share: the person's uid, so not the agent's processes, which Wardyn stops for the sign-in; a stop or resume it cannot confirm leaves their state unconfirmed. After a share: the agent, for that site | Not masked: a cookie is not a stored secret Wardyn knows the value of | The store is a tmpfs that goes with the container; a shared site's cookies stay with the agent until the run ends or the site expires them ([`internal/api/run_desktop_signin.go#Server.finishDesktopSignin`](../internal/api/run_desktop_signin.go)) | A uid boundary inside one sandbox, not a sandbox boundary; after a share the agent can use that login within its egress ([threat model](../threatmodel/THREAT-MODEL.md#51a-llm-egress-content-inspection--the-honest-claims-contract)) |
| The tool-approval credential Wardyn mints for a started harness, and the git helper's per-run nonce ([`internal/api/run_harness_credential.go#Server.stampHarnessCredential`](../internal/api/run_harness_credential.go)) | Minted by the control plane for the run | The file `/run/wardyn/secrets/wardyn-toolgate-<harness>`, for the whole run, which the harness reads into its own process environment; the git helper's nonce is a second agent-owned file of the same kind ([`internal/api/run_harness_credential.go`](../internal/api/run_harness_credential.go)) | Any process running as the agent user in the sandbox, attach and exec shells included ([threat model](../threatmodel/THREAT-MODEL.md#b3--sandbox-vs-mcptool-gateway)) | Not placed in sandbox environment variables or secret environment ([`internal/api/run_harness_credential.go`](../internal/api/run_harness_credential.go)) | With the run | It selects which tool rules decide a call, and does not authorize a destination; the tool gate is cooperative, so a uid boundary would not stop a process that skips it ([threat model](../threatmodel/THREAT-MODEL.md#b3--sandbox-vs-mcptool-gateway)) |
| `cloud_sts` grant ([POLICIES.md](POLICIES.md#eligible_grants--grantspec)) | Nowhere: the kind mints nothing ([`internal/broker/broker.go#Broker.mintKind`](../internal/broker/broker.go)) | Nothing ([`internal/broker/broker.go#Broker.mintKind`](../internal/broker/broker.go)) | Nothing to read ([`internal/broker/broker.go#Broker.mintKind`](../internal/broker/broker.go)) | Not applicable ([`internal/api/runs_create_confinement.go#Server.resolveEnforcedConfinement`](../internal/api/runs_create_confinement.go)) | A policy carrying one is refused at run-create with `422` `run_grants_require_spire` ([`internal/api/runs_create_confinement.go#Server.resolveEnforcedConfinement`](../internal/api/runs_create_confinement.go)) | None ([`internal/api/runs_create_confinement.go#Server.resolveEnforcedConfinement`](../internal/api/runs_create_confinement.go)) |
| Assistant token: a `wdn_` token of kind `assistant`, minted from a signed-in console session for the person's own agent ([The assistant](ASSISTANT.md#your-own-agent)) | The person's token row, as a hash; the token itself is shown once, to the person | Nothing: Wardyn places it in no run, and the person sets `WARDYN_ASSISTANT_TOKEN` in their own agent's shell | Whatever runs in that shell | Not applicable: it is not part of a run | Expires in 7 days by default, at most 30 ([`internal/api/assistant_token_scope.go#Server.assistantTokenLifetime`](../internal/api/assistant_token_scope.go)); reaches only the assistant's tool list, one tool call and `GET /me/assistant` ([`internal/api/assistant_token_scope.go#assistantAllowed`](../internal/api/assistant_token_scope.go)) | An agent that also holds a credential able to approve is outside what the token limits ([threat model](../threatmodel/THREAT-MODEL.md)) |

- A model key or endpoint token of a `custom_endpoint` with `path_prefixes` is also added to those paths on `base_url`'s host ([model gateways](operations/model-gateways.md#more-paths-on-the-same-host)). It is also added on each of its `alias_hosts`, under the same rule, over TLS on `base_url`'s port only ([model gateways](operations/model-gateways.md#other-host-names-of-the-gateway)).
- An egress redirect's token and a header-delivering integration are each authored as an `api_key` grant, so that row describes them ([`internal/api/artifact_redirect.go#Server.resolveRedirectToken`](../internal/api/artifact_redirect.go), [Nothing is ambient](operations/integrations.md#nothing-is-ambient)).
- The kubectl door does not see what an admission webhook or a custom resource's controller adds to a pod afterwards, nor what a workload already in the namespace mounts ([ENV.md](ENV.md#wardyn_kubectl_cli)).
- When a run ends, the kill-switch cascade stops further mints and audits each minted credential with what was and was not invalidated: see [the kill-switch cascade](../threatmodel/THREAT-MODEL.md#the-kill-switch-cascade-mechanically).

## Residuals

> [!WARNING]
> **An allowed destination can send an added credential back.** The proxy relays the destination's response to the sandbox as it arrives ([`internal/egress/proxy/local_routes.go#relay`](../internal/egress/proxy/local_routes.go)). A destination that echoes request headers therefore returns the value to the workload.

- This applies to every row above that says "No copy placed" or names a placeholder.
- Not holding the value also does not stop the workload from using it: a request it sends to that host carries the header.
- What bounds it:
  - The header goes to the exact host its rule names, and a host carries one credential ([`internal/egress/proxy/inject.go#buildInjector`](../internal/egress/proxy/inject.go)).
  - A member's inline `api_key` grant that names an operator's secret must match a pairing the operator listed, header and format included ([`internal/api/inline_policy_secrets.go#storedSecretPairingInCeiling`](../internal/api/inline_policy_secrets.go)).
  - A header secret in a component a person defines is sent over TLS only ([`internal/types/component.go#ComponentDefinition.Validate`](../internal/types/component.go)).
  - The value is on the run's masking record, so an echo printed to a masked output is replaced there.
- What does not bound it by default: masking does not remove the bytes from the response the workload receives.
- With `WARDYN_PROXY_RESPONSE_SCRUB` on (on by default since 0.11.0), the proxy replaces a value it added with `<secret-hidden>` in the response's headers and body before the workload receives it ([`internal/egress/proxy/scrub.go#Proxy.scrubbed`](../internal/egress/proxy/scrub.go)). It matches exact bytes, as masking does, so a compressed or re-encoded echo still passes. A model gateway route carrying the identity token is scrubbed whatever this setting says.
  - It covers intercepted and brokered routes on a run's proxy, not an MCP server sandbox's proxy. On a stream, an event's last bytes can arrive with the next.
  - A scrubbed answer keeps its headers masked. A `1xx` or `204`, `HEAD` included, drops the upstream's `Content-Length`; an answer to `HEAD` and a `304` may keep it as the representation's length; any other answer drops it.
  - A runner older than 0.10 cannot scrub. It refuses a run with a credential the organisation knows of, which is most runs since a model credential counts, and operator setup names it (`scrub_refused:<runner>`). Other runs start there unscrubbed when the dispatching replica knows its caps, so that runner's own upstream proxy login is not scrubbed: upgrade it ([`internal/api/runs_dispatch_scrub.go#Server.scrubResponsesFor`](../internal/api/runs_dispatch_scrub.go)).
  - Until upgraded, such a runner refuses a revive of a run stored with the scrub, or of a run with a credential while the switch is on ([`internal/api/runs_dispatch_scrub.go#Server.raiseRevivedScrub`](../internal/api/runs_dispatch_scrub.go)).
  - A restart counts as a revive. A live egress edit that falls back to a revive keeps the run's stored setting, so a narrowing is never refused for it.
  - With the switch off, new dispatches carry no scrub, and a revive leaves a run stored without it as it is.

> [!WARNING]
> **Masking matches exact bytes, and some paths are not masked.** The full statement is [Output masking, and the paths it does not cover](../threatmodel/THREAT-MODEL.md#41-output-masking-and-the-paths-it-does-not-cover).

- Masked: the value as registered. That is the raw secret, the formatted header value, and a file or variable value without its trailing line break ([`internal/egress/proxy/inject.go#registerHeaderCredential`](../internal/egress/proxy/inject.go), [`internal/api/runs_dispatch_files.go#fileSecretRenderings`](../internal/api/runs_dispatch_files.go)).
- Masked: a file or variable value with a line break inside it, also with CR LF line ends and as each line of at least 8 bytes ([`internal/api/runs_dispatch_files.go#envSecretRenderings`](../internal/api/runs_dispatch_files.go)).
- Not masked: a base64, hex, split or otherwise rewritten form of the value ([`internal/secretmask/secretmask.go`](../internal/secretmask/secretmask.go)).
- Not masked: SSH exec, SFTP and direct-tcpip channels ([`internal/api/sshgateway_channels.go`](../internal/api/sshgateway_channels.go)); see [SSH.md](SSH.md#recording).
- Not masked: casts written through the optional recording mount set by `WARDYN_RECORDING_MOUNT` ([ENV.md](ENV.md)).
- Masking covers output Wardyn relays or stores. It does not cover what the workload sends to a destination its policy allows.
- Deleting a stored secret does not revoke a value already delivered to a run or remove its masking copies ([`internal/api/secrets.go#Server.deleteSecretFrom`](../internal/api/secrets.go)).
- The run's masking copies are removed by a later sweep once the run has been over for at least an hour; shared masking copies have their own grace period ([`internal/api/run_secret_sweep.go#Server.SweepRunSecrets`](../internal/api/run_secret_sweep.go), [`internal/secretmask/secretmask.go`](../internal/secretmask/secretmask.go)).
- Revoke or rotate the value at its issuer when needed.

> [!WARNING]
> **A credential delivered inside can be read by anything running in that sandbox.** That includes code the workload downloads and runs.

- A variable is readable by processes running as the workload's user for the whole run ([`internal/types/types.go#GrantEnvSecret`](../internal/types/types.go)).
- A file is mode `0400` and owned by the workload's user on Docker ([`internal/runner/managed_files.go#ComponentSecretFileMode`](../internal/runner/managed_files.go)).
- On Kubernetes it is mode `0400`, owned by the workload's user, and deleted after its first read ([`internal/runner/k8s/agent_secrets.go#agentSecretVolumes`](../internal/runner/k8s/agent_secrets.go)).
- There is no expiry and nothing to revoke, so rotating the secret at its issuer is the remedy after a suspected leak.
- What bounds it:
  - who may deliver one, as [A value the program reads itself](#a-value-the-program-reads-itself) states;
  - the run's egress policy, which limits where the value can be sent;
  - a component's grants being `owner_only`, so the value at risk is the launching person's own.

> [!WARNING]
> **An AI gateway identity token can be spent from the sandbox, and it outlives a kill.** The feature is off by default ([threat model](../threatmodel/THREAT-MODEL.md#ai-gateway-run-identity-opt-in)).

- When an admin turns it on: "When on, each model call to this gateway carries a signed token naming the person, the run and the runner."
- Wardyn places no copy in the sandbox, but any process there can make a call the proxy signs as the person ([`internal/egress/proxy/gateway_identity.go#Proxy.attachGatewayIdentity`](../internal/egress/proxy/gateway_identity.go)).
- A gateway receives this token and the model credential the provider sends. This is a credential reaching a third party, by the admin's choice.
- A gateway cannot learn of a kill, so a token already issued stays valid for its life, 60 to 600 seconds with 600 the default ([`internal/gatewayidentity/signer.go#tokenLifetime`](../internal/gatewayidentity/signer.go)).
- Pausing a run does not stop its proxy asking for tokens. Killing it does.
- A gateway that slices or transforms an echo (re-lining, case, base64) returns a form that is not masked. A truncated echo can still show the claims and part of the signature, and under eight bytes of a held value's start may pass at the end of an answer.
- A run that needs this is refused on an older runner, rather than sending the call unsigned.

**An `ssh_key` grant can be used, not read, while its agent is open.**

- Until the agent closes, any sandbox process can have the proxy sign an SSH sign-in with the key, for any host the egress policy reaches ([`internal/egress/proxy/ssh_agent.go#isUserauthRequest`](../internal/egress/proxy/ssh_agent.go)).
- The `claude-code` image closes it before the agent starts; an image that never closes it leaves it open for the run ([`internal/egress/proxy/ssh_agent.go#Proxy.handleSSHAgentClose`](../internal/egress/proxy/ssh_agent.go)).

> [!WARNING]
> **An organisation's shared component secret is the operator's credential, used by a member's run.** A `shared` secret is read from the operator's namespace and nowhere else ([`internal/api/runs_scm.go#injectionGrantRead`](../internal/api/runs_scm.go)).

- Only an organisation's component can carry one, and only as a header ([`internal/types/component.go#validateComponentDelivery`](../internal/types/component.go)).
- An organisation's component is restricted from its creation: a person may attach it only once an allow row names its id, unless an administrator lifts that restriction ([`internal/api/capabilities.go#capComponent`](../internal/api/capabilities.go)).
- The attach check is [`internal/api/components_authz.go#Server.componentAttachRefusal`](../internal/api/components_authz.go); see [Capabilities](operations/capabilities.md#capabilities-what-one-member-or-one-group-may-do).
- The secret's name is withheld from members at these doors:
  - the component view shows hosts and delivery modes, not secret names ([`internal/api/components_project.go#orgComponentView`](../internal/api/components_project.go));
  - a refusal relayed into the sandbox does not name it ([`internal/api/injection.go#sinkSharedSecretRefused`](../internal/api/injection.go));
  - its `secret.read` audit row names the grant, not the secret ([`internal/api/injection.go#injectionRead.auditTarget`](../internal/api/injection.go)).
- The residual: the member's workload can send requests that carry the operator's credential to the component's host, and an echoing host returns the operator's value into the member's sandbox.

> [!WARNING]
> **A secret-backed gateway header is the operator's credential, sent by a member's run**, only where the provider's credential goes. An echoing gateway returns it into the sandbox unless the response scrub catches it.

## Which should I use?

1. Prefer a credential the proxy adds: a model provider, an `api_key` grant, a header-delivery component, or a brokered Git lane.
2. Use variable or file delivery only when the program must hold the value itself.
3. For Git, choose a brokered lane before `ssh_key`: `github_token`, `git_pat` with its broker on, or the Azure DevOps lane.

Before delivering a secret inside a sandbox, check:

- Can the tool be pointed at a host and a header instead? If so, use `api_key` ([POLICIES.md](POLICIES.md#api_key)).
- Is the secret scoped to this one use, and can you rotate it at its issuer?
- Does the run's egress policy list only destinations you would trust with the value?
- Is the secret the launching person's own? Mark a policy grant `owner_only` so an operator secret of the same name is not used ([POLICIES.md](POLICIES.md#owner_only)).
- Does the workload run code you have not reviewed? If so, treat the secret as disclosed to that code.

Before adding a credential at the proxy, check:

- Does the destination have an endpoint that returns request headers? If so, treat the credential as readable by the workload.
- Is the credential scoped to what this run should do at that host? The workload can send any request the run's policy allows there.

## Related pages

- The exceptions, row by row, with their bounds: [threat model, section 5.1a](../threatmodel/THREAT-MODEL.md#51a-llm-egress-content-inspection--the-honest-claims-contract).
- What masking covers and what it does not: [threat model, section 4.1](../threatmodel/THREAT-MODEL.md#41-output-masking-and-the-paths-it-does-not-cover).
- Grant kinds, scopes and write-time rules: [POLICIES.md](POLICIES.md#eligible_grants--grantspec).
- The switches named on this page: [ENV.md](ENV.md).
- How secrets are stored, encrypted and rotated: [Secrets and keys](operations/secrets-and-keys.md).
- Each person's own Azure DevOps access: [AZURE-DEVOPS.md](AZURE-DEVOPS.md).
- SSH into a run, and what that path records and masks: [SSH.md](SSH.md#bounds).
