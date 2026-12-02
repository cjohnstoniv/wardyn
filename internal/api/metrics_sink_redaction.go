// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"fmt"
	"io"
	"maps"
	"slices"
)

// writeSinkRedaction emits wardyn_audit_sink_redaction_config: one series per configured audit sink on this
// replica, always 1, labelled with the digest of the sink's export redaction rules ("none" with no rules). The
// labels come from boot config only, so there are at most four series. Counting by (sink, digest) across
// replicas shows whether every replica runs the same rules.
func (s *Server) writeSinkRedaction(w io.Writer) {
	if len(s.cfg.AuditSinkRedaction) == 0 {
		return
	}
	fmt.Fprint(w, "# HELP wardyn_audit_sink_redaction_config The export redaction rules each audit sink on this replica applies, as a digest of the rules and the key id; none with no rules.\n"+
		"# TYPE wardyn_audit_sink_redaction_config gauge\n")
	for _, sink := range slices.Sorted(maps.Keys(s.cfg.AuditSinkRedaction)) {
		fmt.Fprintf(w, "wardyn_audit_sink_redaction_config{sink=%q,digest=%q} 1\n", sink, s.cfg.AuditSinkRedaction[sink])
	}
}
