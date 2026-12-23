-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- A service identity may have co-sponsors: people who, beside its sponsor, mint its tokens and keep it usable.
-- service_identity_sponsors holds one row per co-sponsor. A row counts only while granted_under equals its
-- identity's sponsor_since, so a sponsor change, by this release or an earlier one, ends every co-sponsor at once.
-- service_identities.primary_since is when the sponsor became the sponsor, when that is later than sponsor_since: a
-- co-sponsor who took over when the sponsor was removed. NULL otherwise.
-- api_tokens.sponsor and sponsor_since are the sponsorship a service identity's token was made under. Both are empty
-- on every other token, and on a token an earlier release made, which stands for the identity's sponsor.
CREATE TABLE IF NOT EXISTS service_identity_sponsors (
    service_name  TEXT        NOT NULL REFERENCES service_identities(name),
    sponsor       TEXT        NOT NULL,
    since         TIMESTAMPTZ NOT NULL,
    granted_under TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (service_name, sponsor)
);
ALTER TABLE service_identity_sponsors DROP CONSTRAINT IF EXISTS service_identity_sponsors_sponsor_check;
ALTER TABLE service_identity_sponsors ADD CONSTRAINT service_identity_sponsors_sponsor_check
    CHECK (sponsor <> '' AND sponsor NOT LIKE 'service:%');
CREATE INDEX IF NOT EXISTS service_identity_sponsors_by_sponsor ON service_identity_sponsors (sponsor);

ALTER TABLE service_identities ADD COLUMN IF NOT EXISTS primary_since TIMESTAMPTZ;
ALTER TABLE api_tokens ADD COLUMN IF NOT EXISTS sponsor TEXT NOT NULL DEFAULT '';
ALTER TABLE api_tokens ADD COLUMN IF NOT EXISTS sponsor_since TIMESTAMPTZ;
ALTER TABLE api_tokens DROP CONSTRAINT IF EXISTS api_tokens_sponsor_pair_check;
ALTER TABLE api_tokens ADD CONSTRAINT api_tokens_sponsor_pair_check CHECK ((sponsor = '') = (sponsor_since IS NULL));

-- The app role is granted the new table here, found from the catalog and never by name: every role that may
-- update service_identities, bar its owner, gets the table.
DO $mig$
DECLARE
    r record;
BEGIN
    FOR r IN
        SELECT DISTINCT ro.rolname::text AS rolname
          FROM pg_catalog.pg_class c
          CROSS JOIN LATERAL pg_catalog.aclexplode(c.relacl) a
          JOIN pg_catalog.pg_roles ro ON ro.oid = a.grantee
         WHERE c.oid = 'service_identities'::regclass
           AND a.privilege_type = 'UPDATE' AND a.grantee <> c.relowner
    LOOP
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON service_identity_sponsors TO %I', r.rolname);
    END LOOP;
END
$mig$;
