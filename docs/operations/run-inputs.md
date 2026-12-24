> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# Run inputs: give a run a file by reference

- Upload bytes once, name them in `POST /runs`, and the task reads them as files before it starts. A run's input is then not held to the task's 32,000-character cap.
- Docker and Kubernetes sandboxes, on this server or on a registered runner that supports them, take inputs. Other placements do not.

## Turn it on

The feature is off until an admin sets `features.run_inputs.enabled` to `true` in the site config. Off, an upload is `403` `run_inputs_off` and a create naming inputs is `422` `run_inputs_off`. Deleting an input, staging for a run that already has inputs, and the one-hour expiry all carry on while it is off.

## Upload, create and read

1. Upload: `curl -X POST --data-binary @history.json -H 'Content-Type: application/octet-stream' "$WARDYN_URL/api/v1/run-inputs?name=history.json"`. The `201` answer holds `id`, `name`, `size`, `sha256` and `expires_at`.
2. Create: send `"inputs": ["<id>"]` in `POST /api/v1/runs`, or `POST /api/v1/runs/preflight` to check it. The run binds the input in its own insert, so two creates cannot share one.
3. Read: the task finds each input at `$WARDYN_INPUTS_DIR/<id>`, and `$WARDYN_INPUTS_DIR/inputs.tsv` maps ids to names (`id`, size, sha256, name, tab separated).

From the SDK, `client.UploadRunInput` and `CreateRunRequest.Inputs`. From the CLI, `wardyn run --input ./history.json --task ...`, repeatable up to four times; `--input path=name` picks the name. `--input` is refused with `--dry-run`, and with `--idempotency-key`: each launch uploads its files anew, so a re-run would be a different request.

## Where the files are

| Fact | Value |
|---|---|
| Folder | `/run/wardyn-inputs/<run id>`, in a memory volume made for the run, mode `0700` |
| Files | named by input id, mode `0400`, checked against their size and sha256 |
| Gone | with the sandbox; no copy is kept on the work folder or the drive |
| Staged by | the server (or the runner, on its call), before the task's first process starts, through the run's own proxy |

- The image needs `/bin/sh`, `curl` and `sha256sum`.
- The sandbox gets a memory volume of the inputs' size plus 1 MiB at `/run/wardyn-inputs`: tmpfs with `noexec` on Docker, an in-memory `emptyDir` on Kubernetes.
- A registered runner takes the run only if it advertises `stage_inputs` and its proxy image is provably its release's own: `ghcr.io/cjohnstoniv/wardyn-proxy` at that release, or a copy named by its digest ([A proxy image mirror](../runner-registration.md#a-proxy-image-mirror)). Others are not offered it.
- A BYOI image is staged after its selftest. A failed staging ends the run `FAILED` before the task, and its sentence names the step.
- A run with inputs cannot be moved: `409` `run_move_inputs`.

## Limits

| Limit | Value |
|---|---|
| One input | 8 MiB |
| Upload time, on the server | 60 seconds with no byte arriving, 572 seconds in all (`408` `request_body_timeout`). The CLI waits 10 minutes |
| Inputs per run | 4, and 16 MiB together |
| Unbound per person | 32, and 64 MiB together (`429` `run_input_quota`) |
| Unbound life | 1 hour |
| After the run ends | eligible at the next sweep; up to 500 rows a minute per replica |

- Each replica sweeps once a minute and deletes at most 500 rows, oldest upload first.
- An unbound input past its expiry and a bound input whose run has ended share that batch.
- A backlog clears over several minutes, at 500 rows a minute per replica, so an input can outlive its run by that long.

## What is supported

| Placement | Supported |
|---|---|
| Docker container sandbox on this server, stock or BYOI image | yes |
| Kubernetes sandbox on this server | yes, unless the policy sets `kernel.enforce: on` (refused at dispatch, `kernel_enforce_refused`) |
| Registered runner that advertises `stage_inputs` | yes |
| Registered runner without it, a substrate this server does not know | no: `422` `run_inputs_substrate_unsupported`, or `422` `placement_capability` from a pool or a named runner |
| Linux, macOS and Windows VMs, interactive runs, runs with no task, krun | no: `422` `run_input_unsupported`; when a runner pool places the run, placement judges first, so a pool that cannot offer a VM answers `422` `placement_capability` |
| Pooled run, member resolving its class to krun | skipped; `422` `placement_capability` when none is left |
| Repeating schedules | no: `422` `run_input_unsupported` |
| Workloads and templates | no: a document naming `inputs` is refused, as it is for any field not saved with a template |

A pool places the run on a member that stages inputs and refuses it when none does. Create and preflight give the same answer, whichever target the run would hash to.

## Who can read it

- The person or service identity that uploaded it binds it, and only that principal.
- A portal's delegated token has no door: `run_inputs_delegated` on a create, and the allow-list refusal on the upload routes.
- No API returns the bytes to a person, an admin included. Only the run's own proxy fetches them, with the run's token, for its own run.
- An input is your data, like the task: Wardyn does not mask it, and the agent can print it. Do not put a credential in one; grant credentials through the run's policy.

## Erasure and backups

Person erasure deletes every input the person uploaded, bound or not, and reports `run_inputs_deleted`. A queued run is cancelled, and a run that would still start fails closed because its count outlives its rows. A copy already in a live sandbox's memory is not reached, as the task text in the agent's argv is not: stop the person's runs first when that matters. Database backups keep deleted rows until your backup retention ends.

## Before you downgrade

A release without run inputs would start a run without its inputs.

1. Turn `features.run_inputs` off: `PUT /api/v1/site-config` with `{"features":{"run_inputs":{"enabled":false}}}`.
2. List the runs not yet given their inputs, in every state that has not ended:

   ```sql
   SELECT id, state FROM agent_runs
    WHERE input_count > 0 AND inputs_staged_at IS NULL
      AND state IN ('QUEUED','PENDING','STARTING','RUNNING','WAITING_FOR_CONFIRMATION');
   ```

3. Let each start, which stamps it, or kill it with `wardyn run kill <id>`. Repeat step 2 until it lists no row.
4. Stop every replica, then run the query once more while none runs.
5. Only when it lists no row, start the older release. When it lists a row, start this release again, kill that run and go back to step 4.

A staged or ended run is safe on the older release, because no release starts a task twice.

## Reasons

| Reason | When |
|---|---|
| `run_inputs_off` | the switch is off |
| `run_inputs_delegated` | a portal's delegated token named inputs |
| `run_inputs_unavailable` | this store keeps no run inputs (`501`) |
| `run_input_empty`, `run_input_name_invalid` | the upload has no bytes, or a bad name (`400`) |
| `run_input_quota` | too many unbound inputs (`429`) |
| `run_input_not_found` | no such unbound input of yours (`404`) |
| `run_input_invalid` | more than four, a repeated id, or over 16 MiB together |
| `run_input_name_duplicate` | two inputs share a name |
| `run_input_unavailable` | an input is not yours, is used by a run, or has expired; the answer is the same for an unknown id |
| `run_input_unsupported`, `run_inputs_substrate_unsupported` | the placement cannot take inputs |
| `run_move_inputs` | a move of a run that has inputs (`409`) |

## Why the task stays capped

The task reaches the sandbox as one argument of the task's command line. Linux refuses a single argument of 131,072 bytes or more, and 32,000 characters at four bytes each is already 128,000. The task is also stored, listed and audited, so it is not raised. Send the bulk as an input and keep the task short.
