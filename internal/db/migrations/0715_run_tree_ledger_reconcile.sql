-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- A tree's token ledger (0704's run_tree_model_tokens) that 0.12.0-rc.1 to rc.4 made started at 0, so a first run that
-- spent tokens before the ledger existed was never charged on it, and once a child spent too the tree read less than
-- its runs had spent. Every ledger row's tokens are raised, never lowered, to the charge of every usage row its tree's
-- runs keep, each row once, by the rule the store charges a row with (internal/store/model_usage.go treeUsageSQL); an
-- uncounted or partial row sets exhausted. The table is locked against writes first, so a usage row stored meanwhile
-- adds itself after this, and no token counts twice.
--
-- Rewrites only the rows it raises; nothing is added or removed. Re-runnable: a second run changes nothing. From this
-- release a ledger row starts from its tree's earlier usage when it is made, and a child's start raises it the same way.
LOCK TABLE run_tree_model_tokens IN SHARE ROW EXCLUSIVE MODE;
UPDATE run_tree_model_tokens l
   SET tokens = GREATEST(l.tokens, b.tokens), exhausted = l.exhausted OR b.exhausted
  FROM (SELECT COALESCE(a.root_run_id, a.id) AS root,
               LEAST(sum(u.input_tokens::numeric + u.output_tokens
                   + CASE WHEN u.vendor IN ('anthropic', 'bedrock') THEN u.cache_read_tokens::numeric + u.cache_write_tokens ELSE 0 END),
                   9223372036854775807)::bigint AS tokens,
               bool_or(u.state IN ('uncounted', 'partial')) AS exhausted
          FROM agent_runs a JOIN run_model_usage u ON u.run_id = a.id
         GROUP BY 1) b
 WHERE b.root = l.root_run_id AND (b.tokens > l.tokens OR (b.exhausted AND NOT l.exhausted));
