# Export control

- Wardyn is published from the United States and contains cryptographic functionality.
- This page states its classification so an intake form can be completed without guesswork — a blank ECCN field fails many procurement forms before a human reads them.

## Self-classification

| field | value |
|---|---|
| ECCN | **5D002** (information security software) |
| EAR status | **Not subject to the EAR** under section 742.15(b)(1), publicly available encryption source code, provided section 742.15(b)(2) does not apply: that is not yet determined (see Notification) |
| Licence required | **No**, on the same proviso |
| CCATS | Not required; no classification request was submitted |
| Encryption registration | Not required for publicly available source under section 742.15(b), on the same proviso |

- The source code is published without charge at `https://github.com/cjohnstoniv/wardyn` and is available to the general public, which is the condition section 742.15(b)(1) turns on. Section 742.15(b)(2) adds a further condition, below.

## Notification

- **Not determined.** An owner or counsel decision is pending for Apple authentication; nothing below is that decision.
- Section 742.15(b)(1) places publicly available 5D002 encryption source code outside the EAR, subject to section 742.15(b)(2).
- The email notification to BIS and the ENC Encryption Request Coordinator was removed as a general condition by BIS's final rule of 29 March 2021.
- What survives is §742.15(b)(2), which requires it **only** for source code that provides or performs *"non-standard cryptography."*
- Part 772 defines that term as *"any implementation of 'cryptography' involving the incorporation or use of proprietary or unpublished cryptographic functionality,*
  - *including encryption algorithms or protocols that have not been adopted or approved by a duly recognized international standards body*
  - *(e.g., IEEE, IETF, ISO, ITU, ETSI, 3GPP, TIA, and GSMA) and have not otherwise been published."*
- Every primitive in the inventory below is a published algorithm from a recognised standards body, consumed from a library; Wardyn implements no primitive of its own and modifies none.
- It does compose primitives into two macOS desktop sign-ins: VNC authentication (RFC 6143) and Apple authentication, an Apple protocol not known to be adopted by a standards body.
- Whether Apple authentication is *"non-standard cryptography"* is undecided, so this page does not claim that section 742.15(b)(2) is not triggered.
- Applicable notification: **not determined** for Apple authentication, pending that decision; none for the rest of the inventory.

> [!IMPORTANT]
> **Re-open this** on any bespoke construction, modified primitive or unpublished protocol, which could trigger section 742.15(b)(2). Apple authentication is the open case.
> If notification is required, the recipients would be `crypt@bis.doc.gov` and `enc@nsa.gov`, notified of `https://github.com/cjohnstoniv/wardyn`.

## Cryptographic inventory

- Wardyn implements **no cryptographic primitives of its own**.
- Every primitive is a standard published algorithm consumed from a library; the last two rows are protocols composed in-tree:

| use | component |
|---|---|
| Secret store key | `filippo.io/age` with `filippo.io/hpke`: generates and parses the key (ML-KEM-768 with X25519, or X25519 from earlier releases). It encrypts no value and feeds the HKDF below. Age decryption (X25519, ChaCha20-Poly1305) only for rows written by 0.7.x or earlier |
| Transport security | Go standard library `crypto/tls` (TLS 1.2/1.3), including its hybrid key exchanges (ML-KEM with X25519 or an ECDH curve) |
| Egress-proxy TLS interception | `crypto/x509` — the proxy mints a local CA and leaf certificates for hosts it is configured to inspect |
| SSH gateway | `golang.org/x/crypto/ssh`, including `mlkem768x25519-sha256` |
| Identity / SSO | `github.com/coreos/go-oidc/v3`, `github.com/go-jose/go-jose/v4` (JOSE, JWT) |
| Secret envelope (data keys, key wrapping) | `crypto/aes` and `crypto/cipher` (AES-256-GCM), `crypto/hkdf` (HKDF-SHA-256) |
| `wardynd-fips` image | the same code built against a pinned Go Cryptographic Module snapshot (`GOFIPS140`); no algorithm of its own |
| Signing, hashing, key handling | `crypto/{ecdsa,ed25519,rsa,elliptic,hmac,sha256,sha1,subtle,rand}` |
| Audit checkpoints | `crypto/ed25519` and, in the hybrid key, `crypto/mldsa` (ML-DSA-87) signatures, and `crypto/sha256` over the audit log's rows; the public keys are served and the offline check uses `openssl` or `wardyn audit verify` |
| macOS desktop VNC authentication | `crypto/des`, as RFC 6143 specifies |
| macOS desktop Apple authentication | Diffie-Hellman on `math/big`, `crypto/md5` key derivation and `crypto/aes` in ECB mode, composed in `internal/rfbauth` |

The proxy that intercepts TLS for egress policy mints its certificates locally; no key material leaves the deployment.

## Sanctions and field of use

- Apache-2.0 imposes **no** field-of-use restriction, no ethical-source clause, and no geographic restriction.
- The project adds none.
- Distribution is subject only to the controls GitHub and GHCR apply to their own services, and to the export and sanctions law applying to you as the recipient.
