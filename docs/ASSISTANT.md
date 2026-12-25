# The assistant

The assistant drafts runs, unit changes and templates from a chat, and explains a change waiting for approval. A super admin turns it on, each person connects their own credential for a provider that takes one, and people save and approve everything themselves.

## Where to start

| You are | Read |
|---|---|
| An admin | [Turning it on](#turning-it-on), [What is sent](#what-is-sent), [What is never sent](#what-is-never-sent) and [Audit](#audit) |
| A person | [Credentials](#credentials), [How it runs](#how-it-runs) and [The composer](#the-composer) |
| Running your own agent | [Your own agent](#your-own-agent) |

## What it is

- **Compose** drafts a run, a unit change or a template from a chat. You review the draft and save it yourself.
- **Review** explains a change waiting for approval, when the person viewing it asks.
- It never saves, approves or rejects. Its tools only read and check, and every call runs as a dry run.
- The verdict, the risk and the approval count beside its text come from Wardyn's rules, not from the assistant.

## Turning it on

1. Open **Settings** and find the **AI assistant** card. A super admin owns it.
2. Turn on **Compose**, **Review** or both. Each purpose is off until you turn it on.
3. Mark the model providers that may serve it, and the models each may use. With no model listed, the provider's own harness model is used.
4. Choose whether the first message may carry run history as host counts.
5. Add any record kinds your organisation keeps away from the assistant.
6. Save.

- A provider that leaves prompt inspection to its gateway cannot be marked. Neither can a Bedrock provider, because Wardyn can't inspect its prompts.
- A change that widens what the assistant may do is held until as many other super admins as the [approval count](operations/governance-writes.md#several-approvers-wardyn_governance_min_approvals) requires (one by default) approve it, or the shared admin token decides it. In local mode only the token can widen it. A change that only narrows applies at once.
- A mark holds for the provider as it was approved. Changing that provider's address or kind, or removing it, drops the mark, so mark it again.
- Turning something off ends a live session on its next message or tool call.
- A unit can only deny. Its model provider deny list and its allowed models narrow what its people may use, and a unit cannot add a provider.
- In local mode a widening is refused unless the admin token makes it, because no second super admin can decide it.

## Credentials

- Each person connects their own credential for a marked provider. It is stored for them alone. A local model provider set up with no token takes no credential.
- Wardyn has no model of its own and shares no credential for the assistant.
- Model use is billed by the provider to the owner of the credential.
- Until you connect a credential the provider needs, the composer says so and does not start.

## How it runs

An assistant session runs as a run under your name, with a policy Wardyn writes.

| Setting | Value |
|---|---|
| Mounts and workspace | None |
| Egress | Only to the marked provider |
| Harness built-in tools | Off |
| Tools offered | Wardyn's read-only tools only |
| Prompt inspection | Always on and blocking, and a scanner error blocks |
| Provider that defers inspection to its gateway | Refused |
| Idle stop | 15 minutes without a turn |
| Maximum lifetime | 2 hours |

- The run counts toward your `max_concurrent_runs` limit, as any run does. At the limit you can't start one, and a person who already has a live session for the purpose reuses its run.
- Its tools act with your own read rights, capped at the security tier, and your role is checked again on each call. If sign-in would now refuse you, the session ends.

## What is sent

The preview, **What will be sent**, shows the records Wardyn adds to the first message. Wardyn also adds its own instructions and its list of tools. The first turn sends those records as the preview showed them, with what you typed. A repository draft adds the build files you confirmed, whose text the preview does not show.

| Record | Notes |
|---|---|
| Your unit record and the run's policy record | Cut to what you may read, at most the security tier |
| Template records | Names and first lines of the templates you can see, or the target template |
| Unit admins | As letters |
| Credential grants | Kind and host only |
| Run history | Host counts for 30 days, only when an admin switched it on |
| The change under review | Labelled untrusted |
| Build files | For a repository draft only, labelled untrusted |

- **People become letters.** The people the records name become Person A, Person B and so on, in the records and in tool answers:
  - a unit's admins, a run's owner, a change's proposer, and the people and e-mail addresses a change names.
- A name written in other text, such as a template's first line, is not recognised and is sent as written. The mapping goes to your browser with the preview.
- **Build files** come from a repository in your workspace, through that workspace's existing repository access. Only root files from a fixed list are read: container and dev setup files, toolchain pins, manifests and lockfiles. The Settings card shows the list.
- A scan for well-known secret formats runs on each file; a match at a blocking level holds the file back. Report-only (`info`) matches do not, so such a secret, or one in no known format, is sent once you confirm.
- The confirmation lists each file's name and size, not its contents. It is not a check for secrets.
- A file over 64 KiB, or one that would take the files past 256 KiB, is skipped and named as skipped. You have ten minutes to confirm before the session ends.
- What you type in the chat is sent as you type it.

## What is never sent

These are records Wardyn keeps out of the first message and out of its tools.

- Stored secret values.
- Stored credential values.
- Mount sources.
- Source files.
- Audit rows.
- Per-run and per-person rows.
- Any record kind in your organisation's never-sent list.

This list covers what Wardyn stores, not what passes through. Text you type is sent as typed, and confirmed build files are sent with their text unchanged, apart from names that become letters, so either may carry a secret. The scan finds known secret formats only. A secret in any other format is not recognised and is sent.

## The tools

All ten are read-only and run as a dry run. A review session is not offered `draft` or `build_files`, and your own agent is not offered `build_files`.

| Tool | What it does |
|---|---|
| `read` | Reads the target, your unit and its limits, templates, unit admins, grants by kind and host, or run history as host counts |
| `validate` | Checks a draft with the save route's own validator |
| `diff` | Lists the fields a draft changes against the stored target |
| `narrowing_check` | Says whether saving would widen anything, and why it would be held |
| `grade` | Grades the risk of the stored target and of a draft |
| `impact` | Counts the people and live runs a draft would change |
| `simulate` | Counts how recent runs would fare under a draft's host rules, using the proposed rules only |
| `explain` | Gives the structured review of a draft, the one the change review shows |
| `draft` | Proposes a draft. What your limits refuse is dropped and said why |
| `build_files` | Reads the build files you confirmed, as untrusted data |

## The composer

1. Open **New run** and choose **AI composer**, or choose **Draft with AI** on a template or a unit.
2. Read **What will be sent**, then choose **Start**.
3. Chat, then accept the parts of a proposal you want.
4. Save the draft yourself, through the usual save and approval path.

A draft is checked against your unit's ceiling. What your limits refuse is left out of the proposal, and the chat says why.

## Your own agent

With the assistant on, you can give your own agent the same read-only tools.

- Mint an **assistant** token in the console under **Settings**, **API tokens**. It is the dialog's third kind. It is minted only from a signed-in console session, and never by another token or by the CLI.
- The token lasts 7 days when you ask for no lifetime, and you can ask for any lifetime up to 30 days. A deployment limit that is lower replaces both.
- `wardyn assistant tools` lists the tools and `wardyn assistant call <tool> --target <kind>:<id|new>` runs one. They take the token only from `--token` or `WARDYN_ASSISTANT_TOKEN`, never from your sign-in.
- The token reaches the tool list, one tool call and `GET /me/assistant`. A request to any other route is refused `403` with the reason `assistant_scope`.
- The organisation's switch applies to the token too. With the purpose off, a tool call answers `assistant_off`.
- [The review skill](../.claude/skills/wardyn-review/SKILL.md) tells an agent how to explain a waiting change with these commands.

A token's limit is in the [threat model](../threatmodel/THREAT-MODEL.md): an agent that also holds a credential able to approve is outside what the assistant token limits.

## Audit

Each row is in [AUDIT-ACTIONS.md](AUDIT-ACTIONS.md).

| Row | Meaning |
|---|---|
| `assistant.settings.write` | The settings changed, or a super admin approved a held widening. Never a credential |
| `assistant_settings` | The held change kind a widening waits under |
| `assistant.session.start` | A person started a session. Carries the digest of the records they were shown |
| `assistant.session.end` | A session ended, with its reason, its turn count and the run's counted tokens |
| `assistant.suggestion.create` | One row per completed turn, with digests and the tools run, never the prompt or the output |
| `assistant.build_files.fetch` | A repository draft read root build files. File names only, never their text |
| `drafted_with_ai`, `assistant_session` and `detected_by` | Added to a save's own row when it came from an assistant draft |
| `brokered:assistant` | The rule source on the proxy's rows for the assistant run's own calls |

- A session's events, draft and letters are removed once it has ended and the run-output retention window has passed. The audit rows stay. A live session is not swept, and a zero window keeps everything.
- **Drafted with AI** is marked from the console's header, or from a matching session the server finds for your own compose session on that target.
- A run a person launches from a draft is marked on its `run.create` row whether it starts at once or waits in a queue, for a one-time start or a full pool.
- A repeating schedule made from an assistant draft is marked the same way, on its `run.schedule.create` row. The mark is the schedule's alone: the runs it books later carry no mark, so read an occurrence's origin from its schedule's create row.
- The server's own match looks only at a session that is live or ended less than two hours ago, and that holds an edit of yours after a proposal. A draft copied out of the chat by hand leaves no such edit, so it is not marked.
