# Export control

- Wardyn is published from the United States and contains cryptographic functionality.
- This page states its classification so an intake form can be completed without guesswork — a blank ECCN field fails many procurement forms before a human reads them.

## Self-classification

| field | value |
|---|---|
| ECCN | **5D002** (information security software) |
| EAR status | **Not subject to the EAR** — §742.15(b)(1), publicly available encryption source code |
| Licence required | **No** |
| CCATS | Not required; no classification request was submitted |
| Encryption registration | Not required for publicly available source under §742.15(b) |

- The source code is published without charge at `https://github.com/cjohnstoniv/wardyn` and is available to the general public, which is the condition §742.15(b) turns on.

## Notification

- **None is required.**
- §742.15(b)(1) places publicly available 5D002 encryption source code outside the EAR outright.
- The email notification to BIS and the ENC Encryption Request Coordinator was removed as a general condition by BIS's final rule of 29 March 2021.
- What survives is §742.15(b)(2), which requires it **only** for source code that provides or performs *"non-standard cryptography."*
- Part 772 defines that term as *"any implementation of 'cryptography' involving the incorporation or use of proprietary or unpublished cryptographic functionality,*
  - *including encryption algorithms or protocols that have not been adopted or approved by a duly recognized international standards body*
  - *(e.g., IEEE, IETF, ISO, ITU, ETSI, 3GPP, TIA, and GSMA) and have not otherwise been published."*
- Every primitive in the inventory below is a published algorithm adopted by a recognised standards body and consumed from the Go standard library or another third-party library; Wardyn implements no cryptographic primitive of its own and modifies none.
- Wardyn does compose some of those primitives into two sign-in protocols of its own for the macOS desktop view, listed in the inventory: VNC authentication, which RFC 6143 specifies, and Apple authentication (RFB security type 30), an Apple protocol that is not known to have been adopted by a standards body.
- Whether Apple authentication is *"non-standard cryptography"* under that definition has not been decided, so this page does not claim that §742.15(b)(2) is not triggered.
- Applicable notification: **not determined** for Apple authentication; none is required for the rest of the inventory.

> [!IMPORTANT]
> **Re-open this if that ever stops being true** — a bespoke construction, a modified primitive, or an unpublished protocol would trigger §742.15(b)(2).
> The recipients would then be `crypt@bis.doc.gov` and `enc@nsa.gov`, notified of `https://github.com/cjohnstoniv/wardyn`.

## Cryptographic inventory

- Wardyn implements **no cryptographic primitives of its own**.
- Every primitive is a standard published algorithm consumed from the Go standard library or another third-party library, except where the table says a protocol is composed in-tree:

| use | component |
|---|---|
| Secret store key | `filippo.io/age` with `filippo.io/hpke`: generates and parses the key (ML-KEM-768 with X25519, or X25519 from earlier releases). It encrypts no value and feeds the HKDF below. Age decryption (X25519, ChaCha20-Poly1305) only for rows written by 0.7.x or earlier |
| Transport security | Go standard library `crypto/tls` (TLS 1.2/1.3), including its hybrid key exchanges (ML-KEM with X25519 or an ECDH curve) |
| Egress-proxy TLS interception | `crypto/x509` — the proxy mints a local CA and leaf certificates for hosts it is configured to inspect |
| SSH gateway | `golang.org/x/crypto/ssh` |
| Identity / SSO | `github.com/coreos/go-oidc/v3`, `github.com/go-jose/go-jose/v4` (JOSE, JWT) |
| Secret envelope (data keys, key wrapping) | `crypto/aes` and `crypto/cipher` (AES-256-GCM), `crypto/hkdf` (HKDF-SHA-256) |
| `wardynd-fips` image | the same code built against a pinned Go Cryptographic Module snapshot (`GOFIPS140`); no algorithm of its own |
| Signing, hashing, key handling | `crypto/{ecdsa,ed25519,rsa,elliptic,hmac,sha256,sha1,subtle,rand}` |
| Audit checkpoints | `crypto/ed25519` signatures, plus `crypto/mldsa` (ML-DSA-87) in the hybrid checkpoint key where the build can sign it, and `crypto/sha256` over the audit log's rows; the public keys are served and the offline check uses `openssl` or `wardyn audit verify` |
| SSH gateway key exchange | `mlkem768x25519-sha256`, from `golang.org/x/crypto/ssh` |
| macOS desktop sign-in: VNC authentication | `crypto/des`, in `internal/rfbauth`, as RFC 6143 specifies; an in-tree protocol built on a library primitive |
| macOS desktop sign-in: Apple authentication | `math/big` finite-field Diffie-Hellman, `crypto/md5` as the key derivation and `crypto/aes` in ECB mode, composed in `internal/rfbauth` for RFB security type 30; an in-tree protocol built on library primitives |

The proxy that intercepts TLS for egress policy mints its certificates locally; no key material leaves the deployment.

## Sanctions and field of use

- Apache-2.0 imposes **no** field-of-use restriction, no ethical-source clause, and no geographic restriction.
- The project adds none.
- Distribution is subject only to the controls GitHub and GHCR apply to their own services, and to the export and sanctions law applying to you as the recipient.
