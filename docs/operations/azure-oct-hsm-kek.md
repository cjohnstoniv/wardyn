> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# Azure Key Vault key wrap without RSA

- An opt-in mode wraps each data key with an AES-256 key in Key Vault Premium or a Managed HSM, so a new wrap holds no RSA.
- It is **not live-qualified by the project; the operator qualifies it**, with the checklist at the end of this page.
- This page is for the platform engineer who moves an RSA install onto it. The RSA pair stays the default: [Secrets and keys](secrets-and-keys.md) "Key service: Azure Key Vault".

> [!WARNING]
> The project ran this against its own fake key service only, never a real Key Vault Premium or Managed HSM. Run the checklist below against your own vault before a production row depends on it. Without that, keep the RSA pair.

## Why

The RSA pair wraps each data key with RSA-OAEP, which a future quantum computer could break. A database backup taken now could then be unwrapped.

This mode uses the same settings. The wrapping key's type at the service picks the format.

## The two keys

| Key | Setting | Type | `key_ops` | Does |
|---|---|---|---|---|
| Wrapping key | `WARDYN_AZURE_KEK_KEY` | oct-HSM (kty `oct-HSM`), 256 bits | wrapKey, unwrapKey | Wraps and unwraps the data key with A256KW (AES key wrap, RFC 3394) |
| Signing key | `WARDYN_AZURE_KEK_SIGNING_KEY` | EC P-256 (ES256 only) | sign, verify | Signs each wrap over the row's owner and name, both key versions and the ciphertext |

A generic `oct` key is refused: its metadata does not attest HSM custody. Check Microsoft's current key-types page for the status of oct-HSM on your SKU, since Key Vault Premium and Managed HSM are listed separately and availability may be preview. That is separate from the project's own lack of live qualification. Checklist item 1 covers it.

## How it behaves

| Topic | Behaviour |
|---|---|
| Row binding | Each wrap is signed over its row, and wardynd checks that signature before any `unwrapkey`. AES key wrap binds no associated data, so the signature is the whole binding. |
| Binding check | The check is local ES256. A signing-key version not yet seen costs one `GET` (cached for a minute), so it precedes every unwrap, on a cold key cache and a warm one. A version disabled at the vault is refused by every replica within that minute. |
| Signature strength | ES256 is not post-quantum. A256KW and the retained ES256 signature are separate statements: the wrap holds no RSA, the signature stays classical. It protects the binding's integrity, not the data key's confidentiality. |
| Envelope | The wrap is `wardyn/kek/azurekv/v2`, with its own signature label. The RSA wrap is `v1`. |
| Rollback | A wardynd before this build refuses a `v2` row by name and never opens it. Do not roll back once `v2` rows exist. |
| Determinism | AES key wrap is deterministic. Data keys are random per row, so this reveals nothing. |
| Managed HSM | A `https://<hsm>.managedhsm.azure.net/keys/<name>` id is accepted, under Entra's Managed HSM audience (`https://managedhsm.azure.net`). Both keys of a pair sit in one vault or HSM. |
| RSA on Managed HSM | An RSA key on a Managed HSM is accepted as on Key Vault. Only the oct-HSM wrap needs a vault that offers the key. |
| Calls | `GET` on the two keys, `wrapkey`, `sign` and `unwrapkey`, with the algorithm fixed (`A256KW` or `ES256`). |
| Role refusal | The error reads `the role is missing <action> on key <name>`. It also matches the key-access refusal. |

## The custom role

The built-in Crypto User role also grants `encrypt` and `decrypt`, which on an oct key would open data keys directly. Create a custom role with exactly these data actions. Assign it at the scope of each key alone.

| Key | Key Vault RBAC | Managed HSM local RBAC |
|---|---|---|
| Wrapping key | `Microsoft.KeyVault/vaults/keys/read`, `.../keys/wrap/action`, `.../keys/unwrap/action` | `Microsoft.KeyVault/managedHsm/keys/read/action`, `.../keys/wrap/action`, `.../keys/unwrap/action` |
| Signing key | `Microsoft.KeyVault/vaults/keys/read`, `.../keys/sign/action` | `Microsoft.KeyVault/managedHsm/keys/read/action`, `.../keys/sign/action` |

The exact action strings are checklist item 5. A missing one fails boot or the first wrap with the named error above.

## Move from an RSA pair (or another vault)

1. Create the oct-HSM wrapping key, the signing key and the custom role assignments.
2. Set `WARDYN_AZURE_KEK_KEY` and `WARDYN_AZURE_KEK_SIGNING_KEY` to the **new** pair. Set the old pair as `WARDYN_AZURE_KEK_KEY_PREVIOUS` and `WARDYN_AZURE_KEK_SIGNING_KEY_PREVIOUS`. Add `WARDYN_AZURE_CLIENT_ID_PREVIOUS` if another identity reaches it.
3. Restart. The previous pair is read-only: nothing is wrapped under it, so its role needs read and unwrap on the wrapping key and read on the signing key, not wrap or sign. Rows under either pair read.
4. Stop wardynd and run `wardynd -rewrap` with the same settings. It moves every row and principal key onto the new pair in one all-or-nothing transaction. An interruption moves nothing, and a second run moves none.
5. Unset the three `_PREVIOUS` settings, restart every replica, then disable the old keys.

- The previous pair may be in another vault, or in a Managed HSM when the new pair is in a Key Vault. Each is reached under its own audience.
- A boot key under the previous pair, beside a platform pair, is refused until you pass `-rewrap-adopt-boot-keys`. That flag then moves it too.
- In Kubernetes the three settings are `kek.azurekv.keyPrevious`, `kek.azurekv.signingKeyPrevious` and `secretStore.azure.clientIdPrevious`, off by default.

## What stays out of reach

- **The platform pair has no RSA-to-oct move yet.** There is one previous pair, and it moves the credential pair: rows, principal keys and domain keys.
- A platform pair stays RSA. An oct-HSM platform wrapping key is not refused, but no previous-key move or qualification step covers it. The platform signing key is EC P-256 only.
- Boot keys under a platform pair stay RSA-wrapped, so `kek_wrap_quantum_vulnerable` stays on while they are.
- **Backups taken before the move stay RSA-wrapped.** Restoring one needs the previous pair back. Keep the old key until the last such backup is retired or destroyed.
- **The plaintext data key crosses TLS to the key service**, on a wrap and on an unwrap. wardynd records the key-exchange group of the connection that carried each wrap or unwrap, and keeps the weakest. The identity provider's connections and key reads do not count, and a slot with no wrap or unwrap yet shows no group. Go offers the hybrid X25519MLKEM768 by default, and the service decides. Only the link is observed, not the vault's inside. wardynd sees only its own TLS session: where a proxy or gateway terminates TLS in front of the key service, the group shown is the one to that proxy, and the hop beyond it is not observed. A plain CONNECT tunnel is end to end and is observed.
- **`/setup/status` shows `kek_wrap_quantum_vulnerable`** (a warning) while any stored wrap is RSA, any wrap cannot be classified, the inventory read fails, or any link is not observed hybrid. It counts RSA and unclassifiable wraps separately, and clears only when no RSA or unknown row remains **and** every link is observed hybrid. It states what is observed. It does not claim the install is quantum-safe.

## Qualification checklist (the operator runs this)

Each item is something the project could not run without a real vault. Run all of them against a non-production vault or Managed HSM first, and keep the output.

1. **Key type.** Create the oct-HSM key (256 bits). Confirm `az keyvault key show` (or the Managed HSM equivalent) returns `kty` `oct-HSM`, `key_ops` exactly `wrapKey` and `unwrapKey`, and `exportable` false. Confirm your SKU offers it.
2. **Wrap and unwrap.** Boot wardynd. Boot's probe wraps and unwraps a key under A256KW. Confirm a `v2` row appears (`wrapped_dek` begins with `wardyn/kek/azurekv/v2`) with a 40-byte ciphertext.
3. **Signing.** For ES256, confirm `sign` with `ES256` over a SHA-256 digest verifies with the key's public part.
4. **Audience.** On a Managed HSM, confirm the Entra token for `https://managedhsm.azure.net/.default` is accepted and a Key Vault token is refused. Reverse it on Key Vault. Confirm API version `2025-07-01` is accepted, or report the version it wants.
5. **Role.** With only the custom role, confirm boot, wrap, unwrap and `-rewrap` work. Remove each data action in turn and confirm the failure names it (`the role is missing keys/wrap/action on key <name>`).
6. **Denial code.** Confirm the denial's `innererror.code` is `ForbiddenByRbac` (Key Vault) or `ForbiddenByRolePermission` (Managed HSM). If it differs, the error stays the generic key-access refusal.
7. **Moved wrap.** Copy one row's `wrapped_dek` onto another row in SQL. Confirm the read is refused and the vault's audit log shows no `UnwrapKey` for it.
8. **Rotation.** Rotate each key (`az keyvault key rotate`) and run `wardynd -rewrap`. Confirm it moves rows onto the new versions. Disable the older versions and confirm every row reads.
9. **Migration.** With the old RSA pair as the previous pair, run the move on a copy of the database. Confirm the second run moves 0 rows. Stop the key service mid-run and confirm the database is as it was.
10. **Link.** Confirm `/setup/status` names no classical or unobserved link for any key service. Confirm a private endpoint or proxy in front of the vault does not break the hybrid group. If a proxy or gateway terminates TLS, the group shown is to that proxy only, so check the hop beyond it yourself.
11. **Throttling.** Under load, confirm 429 and 5xx answers from `wrapkey` and `unwrapkey` surface as transient (503 to the sink), not as a refusal.
