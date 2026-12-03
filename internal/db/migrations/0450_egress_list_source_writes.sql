-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0
--
-- Writes of egress list sources (0.11): the op a held change is stored with, and the database guard on a knob a
-- source keeps.
--
-- A held change to an egress list source is stored with the op put: the save of one source, whether it
-- creates the source or replaces it. The op CHECK of governance_changes gains it. Widening a CHECK
-- admits every value it admitted before, so no existing row can fail it and none is rewritten.
--
-- A knob a list source keeps changes only through the list's own commit. The api refuses a hand edit of one
-- (409 knob_source_bound) before it writes anything; this trigger refuses every other write that would change
-- one, such as one from a replica of an older release, which has no such refusal, during a rolling upgrade or
-- after a rollback. The list's commit marks its transaction with set_config('wardyn.list_write', 'on', true),
-- which ends with that transaction. The mark is no credential: a role that may write these tables may set it,
-- so the trigger stops a writer that does not know about list sources, not a hostile one.
--
-- A knob is bound while the stored row's list_stamps name it (0449_egress_list_sources). The trigger compares
-- what the api compares: the knob's entries in sorted order, and for allowed_domains the whole domain_reasons
-- object too. A composed unit's knob is its overlay's and the boundary's is its spec's, where an absent knob
-- differs from an empty one. A standalone unit's knob is its ceiling's, where absent, null and empty are all
-- the empty list. So a write that keeps those values passes: a rename, a depth refresh, a mode, parent or limit
-- change that keeps them, a knob no source keeps, and the stamps' own writes. A row with no stamps never runs
-- the function (the WHEN clause). A later migration that rewrites a bound knob sets the mark first.
--
-- No table is new, a trigger's function needs no EXECUTE grant to fire, and this one reads no table, so a
-- split-role install needs no grant change.
--
-- Re-runnable: one ALTER TABLE drops the named constraint if it is there and adds it back, in one
-- statement. The function is dropped with its two triggers if it is there, and all three are created again.

ALTER TABLE governance_changes
    DROP CONSTRAINT IF EXISTS governance_changes_op_check,
    ADD CONSTRAINT governance_changes_op_check
        CHECK (op IN ('create','update','delete','upsert','replace','set','move','promote','put'));

DROP FUNCTION IF EXISTS egress_list_bound_guard() CASCADE;
CREATE FUNCTION egress_list_bound_guard() RETURNS trigger LANGUAGE plpgsql AS $fn$
DECLARE
    knob text;
    side jsonb;
    val  jsonb;
    vals jsonb[];
BEGIN
    IF current_setting('wardyn.list_write', true) = 'on' THEN
        RETURN NEW;
    END IF;
    FOR knob IN SELECT jsonb_object_keys(OLD.list_stamps) LOOP
        vals := ARRAY[]::jsonb[];
        FOREACH side IN ARRAY ARRAY[to_jsonb(OLD), to_jsonb(NEW)] LOOP
            IF TG_TABLE_NAME = 'governance_boundary' THEN
                val := side -> 'spec' -> knob;
            ELSIF jsonb_typeof(side -> 'overlay') = 'object' THEN
                val := side -> 'overlay' -> knob;
            ELSE
                val := coalesce(nullif(side -> 'ceiling' -> knob, 'null'::jsonb), '[]'::jsonb);
            END IF;
            IF jsonb_typeof(val) = 'array' THEN
                SELECT coalesce(jsonb_agg(e ORDER BY e::text COLLATE "C"), '[]'::jsonb) INTO val
                  FROM jsonb_array_elements(val) AS e;
            ELSIF jsonb_typeof(val) = 'null' THEN
                val := NULL;
            END IF;
            vals := array_append(vals, val);
        END LOOP;
        IF vals[1] IS DISTINCT FROM vals[2]
           OR (knob = 'allowed_domains' AND OLD.domain_reasons IS DISTINCT FROM NEW.domain_reasons) THEN
            RAISE EXCEPTION '% of % is kept from the list source %: only that source changes it. Remove the binding from the source to edit it by hand',
                knob,
                CASE TG_TABLE_NAME WHEN 'governance_boundary' THEN 'the boundary' ELSE 'unit ' || (to_jsonb(OLD) ->> 'id') END,
                OLD.list_stamps -> knob ->> 'source'
                USING ERRCODE = 'check_violation', CONSTRAINT = 'egress_list_bound_knob';
        END IF;
    END LOOP;
    RETURN NEW;
END
$fn$;

CREATE TRIGGER egress_list_bound_guard BEFORE UPDATE ON governance_units
    FOR EACH ROW WHEN (OLD.list_stamps <> '{}'::jsonb) EXECUTE FUNCTION egress_list_bound_guard();
CREATE TRIGGER egress_list_bound_guard BEFORE UPDATE ON governance_boundary
    FOR EACH ROW WHEN (OLD.list_stamps <> '{}'::jsonb) EXECUTE FUNCTION egress_list_bound_guard();
