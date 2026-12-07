# Which barrier for which agent

- A barrier decides how far a sandbox escape reaches: Fence (`CC1`), Wall (`CC2`) or Vault (`CC3`).
- Pick it by what the agent runs inside the sandbox. This page is guidance, not enforcement.
- An agent that must run outside a sandbox is out of scope for 0.10.x. The [last section](#a-tool-only-agent-with-the-thinnest-sandbox) gives the smallest sandbox instead.

## What a barrier changes

| Same at every barrier | Differs by barrier |
|---|---|
| Egress filtering, short-lived brokered credentials, human approvals and full audit are set by policy | How strongly the sandbox is walled off from your machine |

| Barrier | Class | Does not protect against | How it works | Where it runs |
|---|---|---|---|---|
| Fence | `CC1` | A kernel exploit or container escape: it shares your machine's kernel | Hardened runc container | Any host |
| Wall | `CC2` | A flaw in the sandbox software itself (rare); it is not a separate machine | gVisor intercepts system calls | A Docker host with the `runsc` runtime installed, or a Kubernetes runner whose `k8s.runtimeClasses.CC2` names gVisor |
| Vault | `CC3` | A flaw in the virtualization layer itself (very rare) | Kata microVM with its own guest kernel | A Docker host with a Kata or krun runtime and KVM (`/dev/kvm`), or a Kubernetes runner whose `k8s.runtimeClasses.CC3` names Kata |

## Pick by agent shape

| Agent shape | Runs code it chose, in the sandbox? | Recommended `min_confinement_class` | Why |
|---|---|---|---|
| No shell: model and tool or MCP calls only; nothing the model writes is executed in the sandbox | No | `CC1` | No code to escape with. Egress, the MCP broker and tool rules matter, and they are the same at every barrier |
| Tool-calling with fixed local tools you vetted: no package installs, no arbitrary scripts | Only your tools | `CC1`; `CC2` if a tool parses untrusted files (documents, archives, images) | A parser bug is the realistic way in, and gVisor shrinks the kernel surface a bug reaches |
| Code and shell: installs packages, builds and runs tests | Yes, anything | `CC2` where the host offers it; `CC1` only for code you trust on your own machine | Arbitrary code is the kernel-exploit case Fence leaves open |
| Any shape holding a write-capable credential, or working on untrusted code on a shared host | Either | `CC3` | Wardyn raises it only for a write or admin GitHub token, `cloud_sts` and a non-baseline `api_key`. For `git_pat`, `ssh_key` and untrusted code, set a floor in a profile or policy |

The shipped example policies use `CC1` because it needs nothing beyond Docker, not because it fits every agent ([examples/policies/README.md](../examples/policies/README.md)).

## Where the barrier is set

| Case | What happens | Where |
|---|---|---|
| A `github_token` grant with a `write` or `admin` permission | The run is raised to `CC3` | [`RequiredConfinementFloor`](../internal/composer/risk.go) |
| A `cloud_sts` grant | It counts for the floor, but the embedded identity provider refuses it at run creation (`422` `run_grants_require_spire`), so no run launches with it at any barrier | [Credentials](CREDENTIALS.md#every-kind-side-by-side) |
| An `api_key` grant to a host outside the coding-agent baseline | The run is raised to `CC3` | Same function |
| `git_pat` and `ssh_key` grants | No floor of their own, so clones still work on a host without KVM; set one in a profile or policy if you want it | Same file |
| A component's header credential | Raises the run to `CC3` only when `require_vault_for_credentials` is on; it is `false` by default | [Custom components](operations/custom-components.md) |
| A governance profile's `min_confinement_class` | A run under the profile below it is raised to it | [`clamp.go`](../internal/composer/clamp.go) |
| A governance profile's `confinement_floors` | A run with a named trait (`own_image`, `self_defined_component`, `data_out_open`) is raised to that trait's class; `strongest_offered` raises every run to the strongest class its placement offers | [`TraitFloor`](../internal/composer/confinement_floors.go) |
| A policy's `min_confinement_class` | The run refuses to launch below it | [POLICIES.md](POLICIES.md) |
| The pool cannot offer the barrier | The pool list's `barrier_options` gives each barrier as `available` or one `reason_code`, and the launch is refused | [Runner pools](operations/runner-pools.md#barriers) |
| A virtual machine run | Its own kernel is a `CC3`-family boundary: a floor its runner's container runtimes cannot meet is met by the VM, and the run is recorded `CC3` with `confinement_boundary: vm`. [`ignore_vm_boundary`](POLICIES.md#confinement_floors) (a profile) or `WARDYN_CONFINEMENT_IGNORE_VM_BOUNDARY` (the deployment) turns this off | [New run](NEW-RUN.md) |

Every run can run code: Wardyn's tool gate checks a harness's own tools only in a background Claude Code run, and an interactive run or a `task_mode: exec` run is a shell. So a floor for runs that execute code is the profile's or the policy's `min_confinement_class`.

## What a kernel sensor can see

A stronger barrier hides more of the agent from the host kernel. Any host eBPF agent, tracing agents included, is limited the same way as Wardyn's own sensor.

| Run | What a host kernel sensor can see | A sensor inside the sandbox | `kernel.sensor.bypass` row |
|---|---|---|---|
| Fence (`CC1`) | The agent's processes, connections and file writes: they run on the host kernel | Not needed | None |
| Wall (`CC2`) | gVisor's own processes, not the agent's: gVisor answers the agent's system calls itself | On Docker, gVisor's runtime monitoring when features.gvisor_monitor is on and the host registers `runsc-trace` ([gVisor runtime monitoring](operations/gvisor-runtime-monitoring.md)); none on Kubernetes | `cc2-gvisor-host-ebpf-blind` when the control plane runs the Kubernetes sensor or the run asks for gVisor runtime monitoring, wherever the run runs; otherwise none |
| Vault (`CC3`), Kata or krun | The microVM's monitor process, not the guest kernel or its processes | None | `cc3-kata-host-ebpf-blind`, on every install |
| Linux VM (`linux_vm`) | QEMU on a Docker runner, or the Kata pod on Kubernetes; never the guest | On a Docker runner, Tetragon in the guest when features.guest_kernel_sensor is on and the image carries it ([Kernel sensor in a VM guest](operations/vm-guest-sensor.md)); none on Kubernetes | `linux-vm-host-ebpf-blind`, on every install |
| Windows VM (`windows_vm`) | QEMU, not the guest | None | `windows-vm-host-ebpf-blind`, on every install |
| macOS VM (`macos_vm`) | The virtual machine process, not the guest. Wardyn has no host sensor for a Mac | None | `macos-vm-host-ebpf-blind`, on every install |

> [!NOTE]
> The bypass row follows the run's class and the control plane's settings, not where the run runs. A run on a registered runner can get the row although no Wardyn sensor watches that runner. A `CC1` run there gets none, although none does.

| Where the run runs | Wardyn's host sensor |
|---|---|
| The server's own Docker host | With the Compose `groundtruth` profile on |
| A Kubernetes install | With the chart's sensor on and your own Tetragon ([Ground truth on Kubernetes](operations/kubernetes-ground-truth.md)) |
| A registered runner, a laptop or an organization runner | None. The sensor's upload is not carried for runners, so no VM run has one |

- Where Wardyn's sensor runs, it records three kinds of event: process starts, outbound TCP connects and writes to sensitive paths. It is not a full record of the host.
- It keeps only the events it can tie to a run's container or pod. It drops the rest and counts them, unless you opt in to keeping them without a run (`WARDYN_GROUNDTRUTH_FORWARD_UNMAPPED_HOST_EVENTS`).

Whatever the barrier, the run still records these:

- Every egress decision at the run's proxy.
- The DNS queries the sandbox asks (`run.dns.query`), within the limits in [DNS queries](operations/kubernetes-ground-truth.md#dns-queries).
- Each brokered credential mint and each human approval.
- On a Linux VM on a Docker runner, what the network relay refuses, and the names it answers (`via` `vm_relay`). A Linux VM on Kubernetes keeps the pod's own network and proxy, so it records what any container run does.

> [!NOTE]
> On a Linux host the run's proxy is a container on the default runtime at every barrier, so a host eBPF agent sees the proxy's outbound connections. It does not see which process in the sandbox asked for them.

## A tool-only agent with the thinnest sandbox

Wardyn has no gateway-only mode in 0.10.x: no endpoint that serves an agent's MCP calls with no sandbox. Policy, approvals and audit belong to a run, and a run is a sandbox.

- The broker is a route on a run's own egress proxy, at `http://<proxy>/wardyn/mcp/<token>/<server key>`. The token is minted at dispatch for one harness.
- An external AI gateway can receive a signed `X-Wardyn-Identity` token naming the run ([AI gateway](operations/ai-gateway.md)). The run it names still starts in a Wardyn sandbox.
- This changes when two or more deployments have agent runtimes that cannot run in a container and still need Wardyn's approvals and audit.

The smallest sandbox that keeps run-bound audit for a no-shell agent:

1. Run on Fence (`CC1`) with `allowed_domains` empty and `first_use_approval` set to `always_deny`.
2. Attach the MCP server as a component. Its host list names only the server.
3. Turn the server on for the harness that calls it, with `components[].mcp_harnesses`. Left out, it is on for every harness that can take it.
4. The agent reaches the server only at the broker address. The broker adds the server's credential, strips the credential headers the sandbox sent (`Authorization`, `X-Api-Key` and the other common ones), and sends the call itself.
5. A `tool_rules` entry with effect `deny` is refused by the broker, and the call is never sent. `approve_each` makes a person approve each call with its exact arguments ([POLICIES.md](POLICIES.md#tool_rules--toolrule)). A `hold` is not enforced by the broker: the harness asks before it calls.
6. Every other host is refused, and so is the server's own host on the plain or `CONNECT` lane. Every request leaves a decision record for the run.

> [!NOTE]
> Steps 1 to 6 are proven by a proxy-level test, `TestMCPBroker_ThinSandboxEmptyAllowlist` ([`mcp_thin_sandbox_test.go`](../internal/egress/proxy/mcp_thin_sandbox_test.go)), and an API test that an MCP-only run keeps an empty allowlist. No end-to-end run in a real container has been done.

> [!WARNING]
> An empty allowlist leaves the harness no model host unless its model traffic uses a brokered lane. That case was not tested.
