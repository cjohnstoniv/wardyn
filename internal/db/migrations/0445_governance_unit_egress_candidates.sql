-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- A unit's candidate egress allowlist: a list the unit's runs are checked against, never enforced. One row per unit.
-- Additive only.
--
-- The app role is granted the table here, found from the catalog and never by name: every role but the owner that
-- holds UPDATE on governance_units, which the application writes, gets SELECT, INSERT, UPDATE and DELETE on
-- governance_unit_egress_candidates.
CREATE TABLE IF NOT EXISTS governance_unit_egress_candidates (
    unit_id         UUID PRIMARY KEY REFERENCES governance_units(id) ON DELETE CASCADE,
    allowed_domains JSONB NOT NULL,
    revision        TEXT NOT NULL,
    set_by          TEXT NOT NULL,
    set_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);

DO $mig$
DECLARE
    r record;
BEGIN
    FOR r IN
        SELECT DISTINCT ro.rolname::text AS rolname
          FROM pg_catalog.pg_class c
          CROSS JOIN LATERAL pg_catalog.aclexplode(c.relacl) a
          JOIN pg_catalog.pg_roles ro ON ro.oid = a.grantee
         WHERE c.oid = 'governance_units'::regclass
           AND a.privilege_type = 'UPDATE' AND a.grantee <> c.relowner
    LOOP
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON governance_unit_egress_candidates TO %I', r.rolname);
    END LOOP;
END
$mig$;
