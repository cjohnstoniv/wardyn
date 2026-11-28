-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- The index a decision's replay lookup reads: the rows of one run with given ids recorded since a cutoff
-- (store.WithDecisionReplay). audit_events is partitioned on recorded_at, so an index on the parent is built on
-- every partition, present and future, and the recorded_at bound prunes the partitions the lookup reads.
--
-- Built without CONCURRENTLY: the migration runner wraps each migration in one transaction, where CONCURRENTLY is
-- refused. An install with a large audit_events can build it CONCURRENTLY under this name before upgrading, and this
-- statement then does nothing. Built here, the build takes a lock that blocks writes to audit_events until it ends,
-- and the time grows with the table, so audit writes wait while it runs (docs/OPERATIONS.md, under this migration).
-- Reads are not blocked. No column, row or grant changes.
CREATE INDEX IF NOT EXISTS audit_events_run_event_idx ON audit_events (run_id, id, recorded_at);
