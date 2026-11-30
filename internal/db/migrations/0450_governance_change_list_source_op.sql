-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0
--
-- A held change to an egress list source is stored with the op put: the save of one source, whether it
-- creates the source or replaces it (0.11). The op CHECK of governance_changes gains it. Widening a CHECK
-- admits every value it admitted before, so no existing row can fail it and none is rewritten.
--
-- No table is new, so a split-role install needs no grant change.
--
-- Re-runnable: one ALTER TABLE drops the named constraint if it is there and adds it back, in one
-- statement, so re-applying it over a migrated schema leaves the same constraint.

ALTER TABLE governance_changes
    DROP CONSTRAINT IF EXISTS governance_changes_op_check,
    ADD CONSTRAINT governance_changes_op_check
        CHECK (op IN ('create','update','delete','upsert','replace','set','move','promote','put'));
