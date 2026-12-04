> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# Kernel enforcement on Kubernetes

Opt-in, off by default. A run whose policy says `kernel.enforce: on` gets its own Tetragon policy, scoped to that run's agent pod, that refuses a call in the kernel before it happens. Wardyn checks that the policy enforces before anything of the run starts, and stops the run if enforcement goes away.

- Wardyn installs no Tetragon and no CRD. It needs your Tetragon, v1.8.0 or later, serving `tracingpoliciesnamespaced.cilium.io`.
- It needs the [ground-truth sensor](kubernetes-ground-truth.md), so what the policy enforced is recorded on the run.
- One action ships: **direct loader exec denied**. It is listed below with what it does not do.

## Turn it on

```sh
helm upgrade wardyn deploy/helm/wardyn --reuse-values \
  --set groundtruth.k8s.enabled=true \
  --set k8s.kernelEnforce.enabled=true
```

`k8s.kernelEnforce.enabled` sets `WARDYN_K8S_KERNEL_ENFORCE` ([ENV.md](../ENV.md)) and grants the runs Role `create` on `tracingpoliciesnamespaced.cilium.io`. The chart refuses to render it without `groundtruth.k8s.enabled`. Boot refuses it when the cluster does not serve the CRD, or when wardynd may not create the policy in a runs namespace. `wardyn-runnerd` refuses to boot with it.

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
- the run's kernel sensor is blind (CC2 gVisor, CC3 Kata, and macOS and Windows VMs): `kernel.enforce: on` is refused whenever the run would get a `kernel.sensor.bypass` row;
- the run is not CC1, is not on the server's Kubernetes cluster (Docker, a runner, a runner pool);
- the Kubernetes executor also refuses an interactive run, a run with extra containers, a held start and the agent-sandbox backend.

A neighbouring pod, in the same namespace, is never selected.

## The attach check

Tetragon reports no status for a policy, so Wardyn checks the outcome. The run's Secret carries a small script, projected read-only at `/run/wardyn-enforce/wardyn-enforce-sentinel`, and the run's policy refuses its exec without posting an event.

- The agent pod's first init container, `wardyn-enforce-check`, runs the sentinel until the exec is refused. If it is not refused within 120 seconds the init container fails, and the run fails before its main container starts.
- The agent's own container runs the same check before the agent starts, so the agent never starts unenforced.
- While the agent runs, a watchdog tries the sentinel every 2 seconds. When the exec stops being refused (the policy deleted, Tetragon stopped or restarted with its sensors unloaded), the watchdog kills the agent and the container exits 99, which ends the run.

The policy is owned by the agent pod, so Kubernetes deletes it with the pod.

## Direct loader exec denied

An exec of a dynamic loader at its usual name (`/ld-linux-x86-64.so.2` or `/ld-musl-x86_64.so.1` at the end of the path) is refused with `EPERM` at `security_bprm_check`. The run's audit gets a `kernel.enforce.blocked` row with the path and the policy.

What it does not do:

- It does not prevent loader use. Running a dynamically linked program loads the loader without that exec, and a copy of the loader under another name, or a loader mapped by hand, is not matched.
- It names x86_64 loaders only. On an arm64 node it refuses nothing, since no qualification runs on an arm64 kernel.

## Recording

- `kernel.enforce.blocked`: Tetragon applied an Override; the call did not happen.
- `kernel.enforce.killed_after`: a kill-only action; the call may have taken effect before the kill. It is never recorded as blocked. No kill-only action ships today. A kill of a process connecting to the metadata address was considered and cut: a cloud SDK probes that address routinely, so the kill would end ordinary runs.

See [AUDIT-ACTIONS.md](../AUDIT-ACTIONS.md).

## Kernel and Tetragon

- x86_64 nodes with BTF. The Override on a `security_` hook needs kernel 5.7 or later (BPF `fmod_ret`), or `CONFIG_BPF_KPROBE_OVERRIDE`. Tetragon refuses to load a policy it cannot honour, and the attach check then fails the run.
- The policy sets Tetragon's `policy-mode=enforce` and `disable-kprobe-multi=true`.
- Turn on Tetragon's runtime hooks (`rthooks.enabled=true` in its chart). Without them Tetragon applies a policy to a new container once it learns the container's cgroup, so the agent pod's main container may run for a moment before it is covered. The agent itself is covered by its own check.
- With Tetragon's `enableKeepSensorsOnExit` on, enforcement survives a Tetragon restart and the run goes on; with it off (the default), a restart stops enforced runs.

## Qualification

Each action ships only when `scripts/kind-tetragon-enforce-qual.sh` passes on the free hosted runner's kernel: a kind cluster with Tetragon v1.8.0, the driver's own policy, attach check and agent wrapper, the outcome checked in the selected pod, and a neighbouring pod unaffected. It runs in `nightly.yml` and, on a lane branch, as `lane-check.yml -f tetragon_qual=true`. The evidence bundle records the kernel, its config and Tetragon's probe output.
