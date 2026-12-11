/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

export interface ServiceGrantStatus {
  client_id: string;
  client_secret_ref: string;
  // ok, failing or not_yet, read from the live replicas' rows with the live digest only.
  state: string;
  replicas: ServiceGrantReplicaStatus[];
}

// One replica's last outcome for a service grant (Go's types.ServiceGrantReplicaStatus).
export interface ServiceGrantReplicaStatus {
  host: string;
  live: boolean;
  state: string;
  attempted_at: string;
  last_ok_at?: string;
  valid_until?: string;
  reason?: string;
  oauth_error?: string;
  http_status?: number;
  egress?: string;
}

// A pending clean-up of a removed grant's secret (Go's types.ServiceGrantCleanup).
export interface ServiceGrantCleanup {
  uid: string;
  provider_id: string;
  reason: string;
  since: string;
  client_secret_ref: string;
}

// A provider's opt-in to run identity. audience is the token's aud: what this
// provider's gateway looks for, and no other address's.
export interface ModelProviderGatewayIdentity {
  audience: string;
  // A token's life in seconds, 60 to 600; absent is 600.
  token_lifetime_seconds?: number;
  // "gateway": this gateway checks prompts itself, and Wardyn checks them only for
  // the run's own secret values. Absent: Wardyn checks them as the policy says.
  inspection?: "gateway";
}

// A provider's service grant. The client's secret is never part of it: it is written through its own route.
export interface ProviderServiceGrant {
  grant_type: "client_credentials";
  token_url: string;
  client_id: string;
  scope?: string;
  audience?: string;
  // client_secret_basic (also absent), client_secret_post, or private_key_jwt (a signed client assertion; its key comes from the key route).
  client_auth?: "client_secret_basic" | "client_secret_post" | "private_key_jwt" | (string & {});
  // private_key_jwt only: the assertion's aud, normally the authority's issuer identifier.
  client_assertion_audience?: string;
  // private_key_jwt only: the assertion's typ header; absent sends JWT.
  client_assertion_typ?: "JWT" | "client-authentication+jwt" | (string & {});
  // The service principals (service:<name>) that may use the grant.
  service_identities: string[];
}

// One listed model: its id as the provider names it, and the context window in tokens when the admin knows it.
export interface ProviderModel {
  id: string;
  context_window?: number;
}

export interface ProviderAuth {
  header?: string;
  format?: string;
}

export interface BedrockSettings {
  region?: string;
  base_url?: string;
  // bedrock_sso only, and ADMIN-OWNED: a sign-in never chooses another.
  sso_start_url?: string;
  sso_account_id?: string;
  sso_role_name?: string;
}

export interface ProviderHarness {
  // A harness-catalog id ("claude-code", "codex-cli").
  harness: string;
  // Admin-set, no member override; required on a Bedrock kind.
  model?: string;
  // The small model Claude Code's background work asks for; azure_foundry and custom_endpoint only.
  fast_model?: string;
  // custom_endpoint only: where the endpoint serves this agent's API dialect.
  path?: string;
  auth_header?: string;
  auth_format?: string;
}
