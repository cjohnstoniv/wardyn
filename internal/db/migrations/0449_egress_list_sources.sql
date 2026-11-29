-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- Egress list sources: a remote allowlist or denylist (an https URL, a GitHub file or an Azure DevOps file) that
-- Wardyn fetches on a schedule and writes into the units and the boundary it is bound to. Additive only.
--
-- egress_list_credentials holds each stored Azure DevOps token as an immutable version bound to the one
-- destination it was verified against; egress_list_sources holds the definition, the last good list and its
-- status; egress_list_bindings names the (target, knob) pairs a source feeds. list_stamps on a unit and on the
-- boundary records, per knob, the source and revision the stored list came from.
--
-- The app role is granted the three tables here, found from the catalog and never by name: every role but the
-- owner that holds UPDATE on governance_units, which the application writes, gets SELECT, INSERT, UPDATE and
-- DELETE on each of them.
CREATE TABLE IF NOT EXISTS egress_list_credentials (
    id                UUID PRIMARY KEY,
    -- No foreign key: a version may be staged before its source exists, and it outlives a deleted source as a
    -- retired row.
    source_name       TEXT NOT NULL,
    provider_row      TEXT NOT NULL,
    base              TEXT NOT NULL,
    project           TEXT NOT NULL,
    repository        TEXT NOT NULL,
    ref               TEXT NOT NULL,
    path              TEXT NOT NULL,
    secret_name       TEXT UNIQUE NOT NULL,
    expires_on        DATE NOT NULL,
    state             TEXT NOT NULL CHECK (state IN ('writing', 'staged', 'active', 'retired')),
    created_by        TEXT NOT NULL,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    retired_at        TIMESTAMPTZ,
    secret_deleted_at TIMESTAMPTZ,
    put_deadline      TIMESTAMPTZ NOT NULL
);

-- A source names at most one active version.
CREATE UNIQUE INDEX IF NOT EXISTS egress_list_credentials_active_idx
    ON egress_list_credentials (source_name) WHERE state = 'active';

-- Retirement is terminal in the database, whatever statement runs; no row is put back to writing; and a
-- version's binding (its identity, secret name, destination, expiry and authorship) is fixed when it is inserted.
-- Only state, retired_at and secret_deleted_at change.
DROP FUNCTION IF EXISTS egress_list_credential_guard() CASCADE;
CREATE FUNCTION egress_list_credential_guard() RETURNS trigger LANGUAGE plpgsql AS $fn$
BEGIN
    IF OLD.state = 'retired' AND NEW.state IS DISTINCT FROM OLD.state THEN
        RAISE EXCEPTION 'egress list credential % is retired and stays retired', OLD.id
            USING ERRCODE = 'check_violation', CONSTRAINT = 'egress_list_credentials_retired_terminal';
    END IF;
    IF NEW.state = 'writing' AND OLD.state IS DISTINCT FROM 'writing' THEN
        RAISE EXCEPTION 'egress list credential % cannot go back to writing', OLD.id
            USING ERRCODE = 'check_violation', CONSTRAINT = 'egress_list_credentials_no_rewrite';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id
       OR NEW.source_name IS DISTINCT FROM OLD.source_name
       OR NEW.secret_name IS DISTINCT FROM OLD.secret_name
       OR NEW.provider_row IS DISTINCT FROM OLD.provider_row
       OR NEW.base IS DISTINCT FROM OLD.base
       OR NEW.project IS DISTINCT FROM OLD.project
       OR NEW.repository IS DISTINCT FROM OLD.repository
       OR NEW.ref IS DISTINCT FROM OLD.ref
       OR NEW.path IS DISTINCT FROM OLD.path
       OR NEW.expires_on IS DISTINCT FROM OLD.expires_on
       OR NEW.created_by IS DISTINCT FROM OLD.created_by
       OR NEW.created_at IS DISTINCT FROM OLD.created_at
       OR NEW.put_deadline IS DISTINCT FROM OLD.put_deadline THEN
        RAISE EXCEPTION 'egress list credential % binding is fixed when it is inserted', OLD.id
            USING ERRCODE = 'check_violation', CONSTRAINT = 'egress_list_credentials_binding_fixed';
    END IF;
    RETURN NEW;
END
$fn$;
DROP TRIGGER IF EXISTS egress_list_credential_guard ON egress_list_credentials;
CREATE TRIGGER egress_list_credential_guard BEFORE UPDATE ON egress_list_credentials
    FOR EACH ROW EXECUTE FUNCTION egress_list_credential_guard();

CREATE TABLE IF NOT EXISTS egress_list_sources (
    id                 UUID PRIMARY KEY,
    name               TEXT UNIQUE NOT NULL,
    generation         BIGINT NOT NULL DEFAULT 1,
    kind               TEXT NOT NULL CHECK (kind IN ('https', 'github', 'azure_devops')),
    knob               TEXT NOT NULL CHECK (knob IN ('allowed_domains', 'denied_domains')),
    url                TEXT,
    repo               TEXT,
    provider_row       TEXT,
    ref                TEXT,
    path               TEXT,
    refresh_interval_s INTEGER NOT NULL DEFAULT 3600 CHECK (refresh_interval_s BETWEEN 300 AND 86400),
    revision           TEXT NOT NULL,
    -- The parsed list: a JSON array of {"entry", "reason"} objects.
    entries            JSONB NOT NULL,
    fetched_at         TIMESTAMPTZ NOT NULL,
    last_attempt_at    TIMESTAMPTZ NOT NULL,
    failing_since      TIMESTAMPTZ,
    -- A class only, never the response.
    last_error         TEXT,
    created_by         TEXT NOT NULL,
    updated_by         TEXT NOT NULL,
    -- The active credential version; NULL after it is retired.
    credential_id      UUID REFERENCES egress_list_credentials (id),
    CONSTRAINT egress_list_sources_kind_shape CHECK (
        (kind = 'https' AND url IS NOT NULL AND repo IS NULL AND provider_row IS NULL AND ref IS NULL AND path IS NULL
            AND credential_id IS NULL)
        OR (kind = 'github' AND repo IS NOT NULL AND path IS NOT NULL AND url IS NULL AND provider_row IS NULL
            AND credential_id IS NULL)
        OR (kind = 'azure_devops' AND provider_row IS NOT NULL AND repo IS NOT NULL AND path IS NOT NULL
            AND url IS NULL)
    )
);

CREATE TABLE IF NOT EXISTS egress_list_bindings (
    source_id   UUID NOT NULL REFERENCES egress_list_sources (id) ON DELETE CASCADE,
    target_kind TEXT NOT NULL CHECK (target_kind IN ('unit', 'boundary')),
    unit_id     UUID REFERENCES governance_units (id) ON DELETE CASCADE,
    -- The source's knob, written by the same statement as the binding.
    knob        TEXT NOT NULL,
    CONSTRAINT egress_list_bindings_unit_shape CHECK ((target_kind = 'unit') = (unit_id IS NOT NULL))
);

-- A knob of a target has at most one source.
CREATE UNIQUE INDEX IF NOT EXISTS egress_list_bindings_target_knob_idx
    ON egress_list_bindings (target_kind, (coalesce(unit_id, '00000000-0000-0000-0000-000000000000'::uuid)), knob);

-- The source and revision each bound knob of a unit and of the boundary holds: {knob: {source_id, source, revision}}.
ALTER TABLE governance_units ADD COLUMN IF NOT EXISTS list_stamps JSONB NOT NULL DEFAULT '{}'::jsonb;
ALTER TABLE governance_boundary ADD COLUMN IF NOT EXISTS list_stamps JSONB NOT NULL DEFAULT '{}'::jsonb;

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
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON egress_list_credentials TO %I', r.rolname);
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON egress_list_sources TO %I', r.rolname);
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON egress_list_bindings TO %I', r.rolname);
    END LOOP;
END
$mig$;
