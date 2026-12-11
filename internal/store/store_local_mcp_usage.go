// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// LocalMCPUsageReader counts what turning Local MCP servers off would refuse.
// Optional beside ComponentStore and TemplateStore: a store without it answers
// no count, and the caller says so.
type LocalMCPUsageReader interface {
	// LocalMCPUsage counts the templates of every scope (current revision) that
	// attach an MCP server that starts from a command, inline or through a saved
	// component, with the first types.LocalMCPUsageNames of the organisation's by
	// name, and the organisation's and people's saved components that define one.
	LocalMCPUsage(ctx context.Context) (types.LocalMCPUsage, error)
}

var _ LocalMCPUsageReader = PG{}

// localMCPUsageSQL reads the stdio transport as $1 (types.ComponentMCPTransportStdio,
// the value ComponentDefinition.LocalMCP tests) and the name limit as $2. A
// Every scope is counted, so the count does not understate what Off refuses; only
// the organisation's templates are named. A template carries its components under intent.components: an inline definition,
// or the id of a saved one. The array is read through a CASE so a document
// without one, or with another shape, reads as no components rather than erroring.
const localMCPUsageSQL = `
WITH hit AS (
	SELECT r.name, t.id, t.scope
	FROM run_templates t JOIN run_template_revisions r ON r.template_id = t.id AND r.revision = t.revision
	WHERE EXISTS (
		SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(r.document #> '{intent,components}') = 'array'
			THEN r.document #> '{intent,components}' ELSE '[]'::jsonb END) AS ref
		WHERE ref #>> '{inline,mcp,transport}' = $1
		   OR EXISTS (SELECT 1 FROM components c WHERE c.id::text = ref ->> 'id' AND c.definition #>> '{mcp,transport}' = $1))
)
SELECT
	(SELECT count(*) FROM hit),
	COALESCE((SELECT array_agg(n.name ORDER BY lower(n.name), n.id)
		FROM (SELECT name, id FROM hit WHERE scope = 'org' ORDER BY lower(name), id LIMIT $2) n), '{}'::text[]),
	(SELECT count(*) FROM components WHERE owner = '' AND definition #>> '{mcp,transport}' = $1),
	(SELECT count(*) FROM components WHERE owner <> '' AND definition #>> '{mcp,transport}' = $1)`

// LocalMCPUsage — see LocalMCPUsageReader.
func (s PG) LocalMCPUsage(ctx context.Context) (types.LocalMCPUsage, error) {
	var u types.LocalMCPUsage
	err := s.Pool.QueryRow(ctx, localMCPUsageSQL, types.ComponentMCPTransportStdio, types.LocalMCPUsageNames).
		Scan(&u.Templates.Count, &u.Templates.Names, &u.OrgComponents, &u.PersonalComponents)
	if err != nil {
		return types.LocalMCPUsage{}, fmt.Errorf("store: count local MCP servers: %w", err)
	}
	if u.Templates.Names == nil {
		u.Templates.Names = []string{}
	}
	return u, nil
}
