> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# Kernel enforcement on Kubernetes

Opt-in, off by default. A run whose policy says `kernel.enforce: on` gets its own Tetragon policy, scoped to that run's agent pod, that refuses a call in the kernel before it happens. Wardyn checks that the policy enforces before anything of the run starts, and stops the run if enforcement goes away, within the limits under [The attach check](#the-attach-check).

- Scope: tested on Kubernetes 1.37.0 with Tetragon v1.8.0, amd64 nodes only. The loss stop assumes the agent cannot trace its gate: the gate refuses a trace by its own user, and the agent must not hold `CAP_SYS_PTRACE`. The qualification does not test that. Where you cannot verify that no agent gets that capability, the loss stop is not assured there: leave `kernel.enforce` off.
- Wardyn installs no Tetragon and no CRD. It needs your Tetragon serving `tracingpoliciesnamespaced.cilium.io`. Tested with Tetragon v1.8.0; other versions are untested.
- Kubernetes: tested on 1.37.0; 1.30.0 refuses the CRDs (it reads their `return` field as a reserved word); other versions are untested.
- It needs the [ground-truth sensor](kubernetes-ground-truth.md), so what the policy enforced is recorded on the run.
- One action ships: **direct loader exec denied**. It is listed below with what it does not do.

## Turn it on

```sh
helm upgrade wardyn deploy/helm/wardyn --reuse-values \
  --set groundtruth.k8s.enabled=true \
  --set k8s.kernelEnforce.enabled=true
```

`k8s.kernelEnforce.enabled` sets `WARDYN_K8S_KERNEL_ENFORCE` ([ENV.md](../ENV.md)) and grants the runs Role `create` and `get` on `tracingpoliciesnamespaced.cilium.io`. The chart refuses to render it without `groundtruth.k8s.enabled`. Boot refuses it when the cluster does not serve the CRD, or when wardynd may not create the policy in a runs namespace. `wardyn-runnerd` refuses to boot with it.

Then a policy asks for it, as any other policy field ([POLICIES.md](../POLICIES.md)):

```yaml
kernel:
  enforce: on
```

- `off` or omitted asks for none; any other value is refused at write.
- It only narrows. A ceiling that sets `on` raises a policy under it to `on`, with a warning where the policy said `off`. An overlay without `on` over a base with it is a widening, and the base's `on` stands.
- The proxy is never sent it.

## Which runs it applies to

Only where Tetragon's selector scopes to one run: a CC1 run on the server's own cluster, by a `podSelector` on that run's id label. Every other case is refused at dispatch with `kernel_enforce_refused` before anything of the run exists:

- the switch is off, or the ground-truth sensor is off;
- the run's kernel sensor is blind (CC2 gVisor, CC3 Kata, and every VM): `kernel.enforce: on` is refused whenever the run would get a `kernel.sensor.bypass` row;
- the run is not CC1, is not on the server's Kubernetes cluster (Docker, a runner, a runner pool);
- the run has run inputs.

The Kubernetes substrate also refuses, when it would create the sandbox and before anything of the run exists, an interactive run, a run with extra containers, a held start and the agent-sandbox backend. Those refusals are the substrate's own error (`k8s: kernel.enforce: on is refused: ...`), not `kernel_enforce_refused`.

A neighbouring pod, in the same namespace, is never selected.

## The attach check

Tetragon reports no status for a policy, so Wardyn checks the outcome. The run's Secret carries a sentinel file, projected read-only at `/run/wardyn-enforce/wardyn-enforce-sentinel`, and the run's policy refuses its exec without posting an event. Every check runs Wardyn's own verifier, `wardyn-enforce`, which ships in the wardyn-proxy image. No check runs the run's image or its shell, and each reports by exit code.

- The check proves that something denies that exec with `EPERM` in this container. It does not prove the denial is Wardyn's policy: a second enforcer on the node that denies it the same way would pass without the policy's own action loaded.
- The agent pod's first init container, `wardyn-enforce-check`, runs the verifier from the wardyn-proxy image until the sentinel's exec is refused with `EPERM`. If it is not refused within 120 seconds the init container fails, and the run fails before anything from the run's image starts. It then copies the verifier into the pod.
- The agent runs under that copy, `wardyn-enforce gate`, as PID 1 of the agent's container, with the agent as its child. The gate runs the same check for that container before the agent starts, so the agent never starts while the sentinel's exec is allowed (the limit above applies), in an image with no shell too.
- KILL and STOP from inside the container never reach PID 1, and when it exits everything left in the container goes with it. A gate that finds itself not PID 1 refuses the run before the agent starts. A signal that crashes a Go program (SIGSEGV and its kind) ends the gate with exit 2, and the container with it, so the run fails closed.
- The gate marks itself non-dumpable before the agent starts, so the kernel refuses a trace of it by another process of its user, whatever the node's `kernel.yama.ptrace_scope`. An agent that holds `CAP_SYS_PTRACE` can still freeze the gate. Then only the runner's read of the policy acts on a loss, and it sees a deleted policy, not Tetragon stopped or restarted. Never grant the agent `CAP_SYS_PTRACE` (Wardyn drops every capability from it). Keeping `kernel.yama.ptrace_scope` at 1 or above on these nodes is a second guard.
- While the agent runs, the gate tries the sentinel every 2 seconds. When the exec stops being refused (the policy deleted, Tetragon stopped or restarted with its sensors unloaded), it kills the agent and the container exits 99. An agent's own exit 99 is reported as 1.
- Exit 99 is fail-closed evidence that the check was lost. On its own it does not confirm the policy was removed: a check that cannot run counts as a loss, and it can be provoked. For example, an agent of the same user that lowers PID 1's open-file limit with `prlimit` makes the check fail, and the run ends as lost with its pod deleted. That fails closed.
- The runner acts on a loss as well: while the run waits it reads the run's policy each second, and when the agent exits 99 or the policy is gone it deletes the agent pod. The run ends with `reason` `kernel_enforce_lost` on its `run.complete` row when the runner sees the teardown through (next point). While wardynd is down, the gate's own stop still holds.
- The `kernel_enforce_lost` reason is recorded only when the runner observes the loss and reports the teardown. The runner reports it only after the pod is gone. If its wait ends first (wardynd stopping), the next wait acts on the loss only while the pod still exists. When the delete completes in between, the run ends with no `kernel_enforce_lost` reason.
- When the agent exits 99 and the run's sandbox spec record, which says whether `kernel.enforce` was on, cannot be read, the run ends with `reason` `kernel_enforce_unknown` and no exit code: Wardyn cannot tell a lost check from the agent's own exit 99.
- A terminal session or exec runs only in the agent's container while it runs. Into the pod's main container, before the agent starts or after it ends, it is refused.
- A run under `kernel.enforce: on` is never moved (`move_kernel_enforce`).

The policy is owned by the agent pod, so Kubernetes deletes it with the pod. A policy of the same name left by an earlier attempt is waited out for up to 10 seconds, never replaced.

## Architecture

The action is qualified on x86_64 (`amd64`) only. An enforced pod carries a required node selector for `kubernetes.io/arch: amd64`, so on a cluster with nodes of several architectures it is placed on an amd64 node or not at all. A run whose image does not run on amd64 is refused before anything of it exists when the image's architectures are known. Otherwise the pod is pinned to amd64 and fails at start. The verifier refuses on any other architecture.

## Direct loader exec denied

An exec of a dynamic loader at its usual name (`/ld-linux-x86-64.so.2` or `/ld-musl-x86_64.so.1` at the end of the path) is refused with `EPERM` at `security_bprm_check`. The run's audit gets a `kernel.enforce.blocked` row with the path and the policy.

What it does not do:

- It does not prevent loader use. Running a dynamically linked program loads the loader without that exec, and a copy of the loader under another name, or a loader mapped by hand, is not matched.
- It names x86_64 loaders only, and an enforced pod runs only on an amd64 node (above).
- It matches the loader names glibc 2.34 and later install. An image with an older glibc, whose loader is `ld-2.xx.so` with `ld-linux-x86-64.so.2` a link to it, is not matched: the exec resolves to the older name.

## Recording

- `kernel.enforce.blocked`: Tetragon applied an Override; the call did not happen.
- `kernel.enforce.killed_after`: a kill-only action; the call may have taken effect before the kill. It is never recorded as blocked. No kill-only action ships today. A kill of a process connecting to the metadata address was considered and cut: a cloud SDK probes that address routinely, so the kill would end ordinary runs.

See [AUDIT-ACTIONS.md](../AUDIT-ACTIONS.md).

## Kernel and Tetragon

- x86_64 nodes with BTF. The Override on a `security_` hook needs kernel 5.7 or later (BPF `fmod_ret`), or `CONFIG_BPF_KPROBE_OVERRIDE`. Tetragon refuses to load a policy it cannot honour, and the attach check then fails the run.
- The policy sets Tetragon's `policy-mode=enforce` and `disable-kprobe-multi=true`.
- Turn on Tetragon's runtime hooks (`rthooks.enabled=true` in its chart). Without them Tetragon applies a policy to a new container once it learns the container's cgroup, so the agent pod's main container may run for a moment before it is covered. The agent's own check proves only that the sentinel's exec is refused, with the limit stated under "The attach check".
- With Tetragon's `enableKeepSensorsOnExit` on, enforcement survives a Tetragon restart and the run goes on; with it off (the default), a restart stops enforced runs.

## Qualification

Each action ships only when `scripts/kind-tetragon-enforce-qual.sh` passes on the free hosted runner's kernel: a kind cluster with Tetragon v1.8.0, the driver's own policy, verifier and gate, the outcome checked in the selected pod, and a neighbouring pod unaffected. It runs in `nightly.yml` and, on a lane branch, as `lane-check.yml -f tetragon_qual=true`. The evidence bundle records the kernel, its config and Tetragon's probe output.

Qualified in lane-check run 47266961730: 17 of 17 checks passed, on kind with Kubernetes v1.37.0 on the hosted runner's kernel.
