-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- A service identity may register prewrapped images under one registry prefix (0.11).
-- service_identities.prewrapped_prefix is that prefix in the image grant form ("registry.example.com/team/*"), '' for
-- none; only the security tier sets it. prewrapped_prefix_since is the sponsor_since it was granted under: the prefix
-- counts only while the two are equal, so any sponsor change, by any server version, ends it. base_images.registered_by
-- is the principal of the service identity that registered the row, '' when a person did: revoking the identity's
-- prefix ends its running checks by it.
--
-- service_image_check_work is one row per check attempt a service identity's registration started, written in the
-- registration's transaction and deleted only after a creation fence and a confirmed cleanup of the attempt's pods.
-- namespace is where the check's pods are created; cleanup runs only there, so a server configured for other namespaces
-- never releases it.
-- The identity's cap on running checks counts these rows. No foreign key to base_images, on purpose: a deleted or
-- re-checked row must not drop the record of work that may still be running. heartbeat_at is renewed by the server
-- running the check; a row it stopped renewing is reaped by any server. It proves nothing on its own.
--
-- Columns with constant or no defaults, so no row is rewritten, one partial index and one new table. Re-runnable.
-- ADDITIVE ONLY: a downgrade stops reading the new columns and the table.
ALTER TABLE service_identities ADD COLUMN IF NOT EXISTS prewrapped_prefix TEXT NOT NULL DEFAULT ''
    CHECK (length(prewrapped_prefix) <= 255);
ALTER TABLE service_identities ADD COLUMN IF NOT EXISTS prewrapped_prefix_since TIMESTAMPTZ;
ALTER TABLE base_images ADD COLUMN IF NOT EXISTS registered_by TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS base_images_registered_by_checking ON base_images (registered_by) WHERE check_status = 'checking';

CREATE TABLE IF NOT EXISTS service_image_check_work (
    attempt       UUID PRIMARY KEY,
    registered_by TEXT NOT NULL CHECK (registered_by <> ''),
    base_image_id UUID NOT NULL,
    namespace     TEXT NOT NULL CHECK (namespace <> ''),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    heartbeat_at  TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX IF NOT EXISTS service_image_check_work_registered_by ON service_image_check_work (registered_by);
CREATE INDEX IF NOT EXISTS service_image_check_work_heartbeat ON service_image_check_work (heartbeat_at);

-- The app role is granted the table here, found from the catalog and never by name: every role but the owner that
-- holds UPDATE on base_images gets SELECT, INSERT, UPDATE and DELETE on service_image_check_work.
DO $mig$
DECLARE
    r record;
BEGIN
    FOR r IN
        SELECT DISTINCT ro.rolname::text AS rolname
          FROM pg_catalog.pg_class c
          CROSS JOIN LATERAL pg_catalog.aclexplode(c.relacl) a
          JOIN pg_catalog.pg_roles ro ON ro.oid = a.grantee
         WHERE c.oid = 'base_images'::regclass
           AND a.privilege_type = 'UPDATE' AND a.grantee <> c.relowner
    LOOP
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON service_image_check_work TO %I', r.rolname);
    END LOOP;
END
$mig$;
