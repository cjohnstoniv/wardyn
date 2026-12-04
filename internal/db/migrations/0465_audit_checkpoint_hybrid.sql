-- Copyright 2026 The Wardyn Authors
-- SPDX-License-Identifier: Apache-2.0

-- Hybrid audit checkpoints. A wardyn-audit-checkpoint/3 statement is signed by an Ed25519 key and an ML-DSA-87
-- key over the same bytes. audit_checkpoints gains two nullable columns: alg_set, the statement's algorithm set,
-- and signature_mldsa, the ML-DSA-87 signature (4627 bytes). A CHECK keeps both set or both NULL; every existing
-- (checkpoint/2) row has both NULL. Additive only: the 64-byte signature column, the append-only triggers (0259)
-- and the table's grants are untouched, and adding a nullable column rewrites no row and fires no trigger. A
-- replica of an earlier release still inserts and reads the columns it names.
--
-- audit_signer_capabilities holds one row per server replica: the algorithm set it can sign, refreshed every
-- 15 seconds. The signer writes checkpoint/3 only while every live replica has a fresh row naming the hybrid set
-- (or 'none', a replica that signs nothing). It is granted SELECT, INSERT, UPDATE and DELETE to exactly the roles
-- that may call audit_append, found from the catalog and never by name, as 0259 grants audit_checkpoints.

DO $mig$
DECLARE
    ns text;
    r  record;
BEGIN
    SELECT n.nspname INTO ns
      FROM pg_catalog.pg_class c
      JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
     WHERE c.oid = 'audit_checkpoints'::regclass;

    EXECUTE format('ALTER TABLE %I.audit_checkpoints ADD COLUMN IF NOT EXISTS alg_set TEXT', ns);
    EXECUTE format('ALTER TABLE %I.audit_checkpoints ADD COLUMN IF NOT EXISTS signature_mldsa BYTEA', ns);
    IF NOT EXISTS (
        SELECT 1 FROM pg_catalog.pg_constraint
         WHERE conrelid = format('%I.audit_checkpoints', ns)::regclass AND conname = 'audit_checkpoints_hybrid_pair'
    ) THEN
        EXECUTE format($c$ALTER TABLE %I.audit_checkpoints ADD CONSTRAINT audit_checkpoints_hybrid_pair CHECK (
            (alg_set IS NULL AND signature_mldsa IS NULL)
            OR (alg_set IS NOT NULL AND signature_mldsa IS NOT NULL
                AND alg_set = 'ed25519+ml-dsa-87' AND octet_length(signature_mldsa) = 4627))$c$, ns);
    END IF;

    CREATE TABLE IF NOT EXISTS audit_signer_capabilities (
        replica TEXT PRIMARY KEY,
        alg_set TEXT NOT NULL CHECK (alg_set IN ('ed25519', 'ed25519+ml-dsa-87', 'none')),
        seen_at TIMESTAMPTZ NOT NULL
    );
    FOR r IN
        SELECT ro.rolname::text AS rolname
          FROM pg_catalog.pg_proc p
          CROSS JOIN LATERAL pg_catalog.aclexplode(p.proacl) a
          JOIN pg_catalog.pg_roles ro ON ro.oid = a.grantee
         WHERE p.oid = format('%I.audit_append(uuid, timestamptz, uuid, text, text, text, text, text, text, jsonb)', ns)::regprocedure
           AND a.privilege_type = 'EXECUTE' AND a.grantee <> p.proowner
    LOOP
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON audit_signer_capabilities TO %I', r.rolname);
    END LOOP;
END
$mig$;
