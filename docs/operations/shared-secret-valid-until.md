> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# Shared secret valid-until date

How to record the date a shared secret's credential stops being good at its issuer, so the list and the setup status warn before it does. The date is advice only.

| Surface | What it does |
|---|---|
| `PUT /shared-secrets/{name}` | Takes an optional `valid_until` (RFC 3339) beside `value`. |
| `GET /shared-secrets` | Answers `items` (`name`, and `valid_until` when set) beside the unchanged `names`. |
| `GET /setup/status` | For the operator tier, adds a `shared_secret_valid_until:<name>` row per dated secret: `warn` within 14 days of the date, `fail` once it has passed. Never blocking. |
| `wardyn secret set <name> --shared --valid-until <date>` | Sends the date. `YYYY-MM-DD` means midnight UTC. |
| `wardyn secret list --shared` | Prints `(valid until <date>)` beside a dated name. |

## Set, change or clear the date

1. Store the secret with a date: `wardyn secret set svc-token --shared --valid-until 2027-03-01`, or `PUT /shared-secrets/svc-token` with `{"value":"...","valid_until":"2027-03-01T00:00:00Z"}`.
2. When you renew the credential, store it again with the new date.
3. To drop the date, store the secret again with no `valid_until`.

## What the date does not do

- It does not delete, refuse or stop serving the secret. A run still resolves it after the date.
- It is not `secrets.expires_at`, the delete date the daily expiry sweep enforces for a stored sign-in. The two are separate columns, and the sweep never reads this one.
- It is refused with `400` `secret_body_invalid` on `PUT /me/secrets/{name}` and `PUT /secrets/{name}`, which have no such date.
- A write that names no date clears the old one, because the date describes the value written beside it. This holds on a 0.11.2 server only.
- The console cannot show or set the date yet. A value saved from the console names no date, so it clears one set from the CLI or API. Save a dated secret from the CLI or API.

## External stores

The date is kept on the secret's own row in Postgres, which holds a pointer row for a value kept in `vaultkv` or `azurekv`. It works the same for both, and no backend stores a date of its own.

## Upgrade and rollback

Migration `0469` adds the nullable column `secrets.advisory_valid_until`. It rewrites no row and changes no grant. A 0.11.1 server never reads the column, but it refuses to start on a database that records a migration it does not ship unless `WARDYN_ALLOW_UNKNOWN_MIGRATIONS=true` is set.

During a rolling upgrade, a write that reaches a 0.11.1 replica ignores the date and keeps the old one, whether or not the write names a date. `wardyn secret set --shared --valid-until` reads the secret back and fails when the secret has no date. It does not compare the date, so after such a write, check `wardyn secret list --shared`.
