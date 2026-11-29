-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- retired_governance_units: the id of every governance unit deleted from here on, written under the profile
-- graph lock in the delete's transaction. A unit is never made again at one of these ids: a run, a saved
-- schedule's request or a pool use policy that still names the id would be governed by the new unit.
CREATE TABLE IF NOT EXISTS retired_governance_units (
    unit_id    UUID PRIMARY KEY,
    retired_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Every role that may delete a unit records and reads the retired ids.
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
           AND a.privilege_type = 'DELETE' AND a.grantee <> c.relowner
    LOOP
        EXECUTE format('GRANT SELECT, INSERT ON retired_governance_units TO %I', r.rolname);
    END LOOP;
END
$mig$;
