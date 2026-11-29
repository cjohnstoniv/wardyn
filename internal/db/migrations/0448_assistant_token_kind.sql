-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- api_tokens.kind admits `assistant`: a token that reaches the assistant's read-only tools and nothing else
-- on the console API. It belongs to no CLI session, so it pairs with cli_session_id IS NULL as an `api`
-- token does. The enum column keeps exactly one kind list: the closed-enum guards count only that list
-- (see 0199).
ALTER TABLE api_tokens DROP CONSTRAINT IF EXISTS api_tokens_kind_check;
ALTER TABLE api_tokens ADD CONSTRAINT api_tokens_kind_check CHECK (kind IN ('api', 'cli_access', 'cli_admin', 'inbound', 'assistant'));
ALTER TABLE api_tokens DROP CONSTRAINT IF EXISTS api_tokens_cli_session_kind;
ALTER TABLE api_tokens ADD CONSTRAINT api_tokens_cli_session_kind CHECK ((kind = 'api' OR kind = 'inbound' OR kind = 'assistant') = (cli_session_id IS NULL));
