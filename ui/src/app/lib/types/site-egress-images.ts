/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { RecordingLevel } from "./policy";

// One outbound redirect: requests to `from` are substituted to `to` (from's
// host dropped from egress, to's host allowed), with an optional token
// injected proxy-side. `ecosystem` set (one of the six package-manager keys)
// ALSO emits that ecosystem's per-tool config file, in addition to the egress
// substitution + token injection every redirect gets; empty means
// NETWORK-ONLY — egress + token only, no config file (there's no ".npmrc
// equivalent" for an arbitrary host like a container registry or a telemetry
// endpoint).
export interface EgressRedirect {
  from: string;
  to: string;
  token_secret_ref?: string;
  // The token sourced from a stored Integration's credential instead of a
  // bare secret ref — mutually exclusive with token_secret_ref (WIRE-3;
  // internal/api/site_config.go 400s a body setting both).
  token_integration_ref?: string;
  ecosystem?: string;
  // A go row only: turn Go checksum-database verification off for runs through this mirror.
  go_checksum_db_off?: boolean;
}

// One SiteConfig.internal_hosts entry — see that field's doc.
export interface InternalHost {
  // Matches a request host by label suffix: host_suffix itself, or any host
  // ending in "."+host_suffix (never a substring/mid-label match).
  host_suffix: string;
  // Scopes the lift to these CIDRs only (each must lie inside RFC1918,
  // fc00::/7, or 100.64.0.0/10 — validated server-side). Empty means the full
  // liftable set for a matching host.
  cidrs?: string[];
  // Grades this host (and its subdomains) as baseline egress, like
  // SiteEgress.baseline_hosts. Absent is false: declaring an internal host
  // never changes a grade on its own. Changed only through
  // PUT /governance/egress-baseline; PUT /site-config refuses a changed set.
  baseline?: boolean;
}

// types.SiteEgress. baseline_hosts are exact lowercase hostnames the composer
// grades as baseline egress beside its built-in public set: grading only, never
// an allow.
export interface SiteEgress {
  baseline_hosts?: string[];
}

// The body of GET/PUT /governance/egress-baseline: the whole declaration, the
// only writer of both lists. internal_host_suffixes are the host_suffix values of
// the internal_hosts entries marked baseline; each must name a stored entry.
export interface EgressBaseline {
  baseline_hosts: string[];
  internal_host_suffixes: string[];
}

/** Go: types.SiteRecording (SiteConfig.recording). */
export interface SiteRecording {
  level?: RecordingLevel;
  locked?: boolean;
}

/** Go: types.SiteImages (SiteConfig.images). */
export interface SiteImages {
  /** Refuse a member's run whose image is not pinned by digest (image@sha256:<digest>). Absent reads off. Operators are not bound. */
  require_digest?: boolean;
  /** Signature admission for member-chosen images. Absent reads off. */
  admission?: SiteImageAdmission;
}

/** Go: types.SiteImageAdmission (SiteImages.admission). */
export interface SiteImageAdmission {
  /** Absent reads off. audit records a would-refuse and refuses nothing. */
  mode?: "off" | "audit" | "enforce";
  /** Absent reads member; all also covers the convention, harness and architecture images. */
  scope?: "member" | "all";
  /** Extra Sigstore trust roots a keyless signer may name; public-good always exists. */
  trusted_roots?: ImageTrustedRoot[];
  signers?: ImageSigner[];
}

/** Go: types.ImageTrustedRoot. */
export interface ImageTrustedRoot {
  name: string;
  /** Absolute path of a Sigstore trusted-root JSON file in /etc/wardyn/sigstore on the control plane. */
  path: string;
}

/** Go: types.ImageSigner. Exactly one of keyless and public_key is set. */
export interface ImageSigner {
  name: string;
  /** Registry prefixes (registry.example.com/team/*) and exact references this signer covers. */
  images: string[];
  keyless?: ImageKeyless;
  /** PEM public key: ECDSA P-256/P-384, Ed25519, or RSA of at least 2048 bits. */
  public_key?: string;
  /** Absent reads true. */
  transparency_log?: boolean;
  require_attestations?: string[];
  signature_predicates?: string[];
}

/** Go: types.ImageKeyless. Exactly one of identity and identity_regexp is set. */
export interface ImageKeyless {
  issuer: string;
  identity?: string;
  /** Anchored: starts with ^ and ends with $. */
  identity_regexp?: string;
  source_repository?: string;
  /** Absent reads public-good. */
  trusted_root?: string;
}
