// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/db"
)

// MaxRunMCPToolDigestsPerServer is the most first-seen digests the store keeps for one MCP server of one run
// (run_mcp_tool_digests, migration 0702). The cap is per server, so one server's churned tool names cannot
// starve another server's records.
const MaxRunMCPToolDigestsPerServer = 512

// MaxRunMCPToolDigestsPerRun is the most first-seen digests the store keeps for one run across all its MCP
// servers. The per-server cap alone lets a holder of the run's token write rows under any number of invented
// server keys; this one bounds the run. A run's own servers, at most a few dozen, stay far below it.
const MaxRunMCPToolDigestsPerRun = 4096

// ErrRunMCPToolDigestsFull is answered once a run already holds MaxRunMCPToolDigestsPerRun digests.
var ErrRunMCPToolDigestsFull = errors.New("store: the run already holds the most MCP tool digests")

// MCPToolDigest is one tool of an MCP server as its run's proxy saw it: the SHA-256 of the tool's name (a
// tool name is server text, so the store never keeps it) and the digest of its list entry.
type MCPToolDigest struct {
	NameSHA256 string
	Digest     string
}

// RunMCPToolDigestStore keeps the first descriptor digest a run saw for each tool of each of its MCP servers.
// Optional like RunMCPSandboxStore: callers type-assert, and a caller whose store lacks it answers that no
// store keeps the digests.
type RunMCPToolDigestStore interface {
	// RecordRunMCPToolDigests keeps the digest of each name of seen that the run has none for yet, in the
	// order given and while the server holds fewer than MaxRunMCPToolDigestsPerServer, and answers the
	// first digest of every asked name the run now has one for, keyed by name_sha256. A name past the cap is
	// absent from the answer. A name repeated in seen counts once, at its first entry. A run that already
	// holds MaxRunMCPToolDigestsPerRun digests, across all servers, is refused with ErrRunMCPToolDigestsFull;
	// a call that would take it past that keeps only the names that fit.
	RecordRunMCPToolDigests(ctx context.Context, runID uuid.UUID, server string, seen []MCPToolDigest) (map[string]string, error)
}

// Compile-time assertion: PG satisfies RunMCPToolDigestStore.
var _ RunMCPToolDigestStore = PG{}

// recordRunMCPToolDigestsSQL is one statement: it inserts the names not yet stored, in the order asked, up to
// the room the caps leave (the server's and the run's), and reads back the first digest of every name asked. A data-modifying CTE's rows
// are invisible to the same statement's plain SELECT, so the answer is the insert's RETURNING joined with the
// rows stored before it; the insert leaves out stored names, so no name is answered twice. Names already
// stored use no room.
const recordRunMCPToolDigestsSQL = `
WITH room AS (SELECT GREATEST(0, LEAST($5::int - count(*) FILTER (WHERE server_key = $2::text), $6::int - count(*))) AS n
              FROM run_mcp_tool_digests WHERE run_id = $1::uuid),
ins AS (INSERT INTO run_mcp_tool_digests (run_id, server_key, name_sha256, first_digest)
        SELECT $1::uuid, $2::text, s.name, s.digest FROM unnest($3::text[], $4::text[]) WITH ORDINALITY AS s(name, digest, ord)
        WHERE NOT EXISTS (SELECT 1 FROM run_mcp_tool_digests d
                          WHERE d.run_id = $1::uuid AND d.server_key = $2::text AND d.name_sha256 = s.name)
        ORDER BY s.ord LIMIT (SELECT n FROM room)
        ON CONFLICT DO NOTHING RETURNING name_sha256, first_digest)
SELECT name_sha256, first_digest FROM ins
UNION ALL
SELECT name_sha256, first_digest FROM run_mcp_tool_digests
 WHERE run_id = $1::uuid AND server_key = $2::text AND name_sha256 = ANY($3::text[])`

// RecordRunMCPToolDigests — see RunMCPToolDigestStore. The statement runs after a transaction-scoped lock on
// the run, so its snapshot follows any concurrent recorder's commit and both caps are exact.
func (s PG) RecordRunMCPToolDigests(ctx context.Context, runID uuid.UUID, server string, seen []MCPToolDigest) (map[string]string, error) {
	names := make([]string, 0, len(seen))
	digests := make([]string, 0, len(seen))
	once := make(map[string]bool, len(seen))
	for _, d := range seen {
		if once[d.NameSHA256] {
			continue
		}
		once[d.NameSHA256] = true
		names = append(names, d.NameSHA256)
		digests = append(digests, d.Digest)
	}
	out := make(map[string]string, len(names))
	if len(names) == 0 {
		return out, nil
	}
	err := s.inTx(ctx, func(q Querier) error {
		key := int32(crc32.ChecksumIEEE(runID[:]))
		if _, err := q.Exec(ctx, `SELECT pg_advisory_xact_lock($1, $2)`, db.RunMCPToolDigestLockClass, key); err != nil {
			return fmt.Errorf("store: lock a run's MCP tool digests: %w", err)
		}
		var held int
		if err := q.QueryRow(ctx, `SELECT count(*) FROM run_mcp_tool_digests WHERE run_id = $1`, runID).Scan(&held); err != nil {
			return fmt.Errorf("store: count a run's MCP tool digests: %w", err)
		}
		if held >= MaxRunMCPToolDigestsPerRun {
			return ErrRunMCPToolDigestsFull
		}
		rows, err := q.Query(ctx, recordRunMCPToolDigestsSQL, runID, server, names, digests,
			MaxRunMCPToolDigestsPerServer, MaxRunMCPToolDigestsPerRun)
		if err != nil {
			return fmt.Errorf("store: record a run's MCP tool digests: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var name, first string
			if err := rows.Scan(&name, &first); err != nil {
				return fmt.Errorf("store: read a run's MCP tool digests: %w", err)
			}
			out[name] = first
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
