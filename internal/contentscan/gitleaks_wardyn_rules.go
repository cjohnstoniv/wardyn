// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package contentscan

// wardynGitleaksTOML holds the rules Wardyn adds to the vendored gitleaks file, in the same
// format, which is compiled right after it. The vendored file stays as released; a rule belongs
// here only when that release does not carry it.
//
// age-secret-key-pq is the hybrid post-quantum age secret key: age prints it as the uppercase bech32
// string "AGE-SECRET-KEY-PQ-1" followed by 58 characters of the bech32 alphabet (a 32-byte seed
// and the 6-character checksum), the same tail length as the X25519 key the vendored
// age-secret-key rule matches (filippo.io/age pq.go, HybridIdentity.String). The rule ignores case:
// a key in lower or mixed case is the same key once upper-cased.
const wardynGitleaksTOML = `
[[rules]]
id = "age-secret-key-pq"
description = "Discovered a potential Age encryption tool hybrid post-quantum secret key, risking data decryption and unauthorized access to sensitive information."
regex = '''(?i)AGE-SECRET-KEY-PQ-1[QPZRY9X8GF2TVDW0S3JN54KHCE6MUA7L]{58}'''
keywords = ["age-secret-key-pq-1"]
`
