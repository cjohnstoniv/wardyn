// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

const runContextInvalidMsg = "Client and environment can each hold 1 to 63 letters, digits, '-', '_' or '.', starting and ending with a letter or digit."

// runContextValue is a request's client or environment as the run keeps it: trimmed, "" when none was given.
func runContextValue(raw string) string { return strings.TrimSpace(raw) }

// runContextRefusal holds the trimmed client and environment to a Kubernetes label value. They ride in the run's
// audit rows to the sinks, in span attributes and in its gateway tokens, so the form is closed: no ':', '/' or
// whitespace. What they mean is the caller's; Wardyn checks the form only.
func runContextRefusal(req createRunRequest) *runRefusal {
	for _, v := range []string{runContextValue(req.Client), runContextValue(req.Environment)} {
		if !types.ValidRunnerLabelValue(v) {
			return runError(http.StatusUnprocessableEntity, reasonRunContextInvalid, runContextInvalidMsg)
		}
	}
	return nil
}
