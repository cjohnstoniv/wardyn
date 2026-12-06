// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

var _ runner.UsageSampler = (*Substrate)(nil)

// oldRunnerLogged holds the runners whose refusal of sandbox_usage was logged since boot: one DEBUG line each.
var oldRunnerLogged sync.Map

// SampleUsage asks this runner what its sandboxes have used (sandbox_usage). A runner that is offline, or one that
// refuses the call (an older runner does not know it), cannot report: the answer is runner.ErrActivityUnavailable,
// so a caller never reads it as "could report and found nothing". A reply with anything the
// check refuses is dropped whole. Every key in a reading is one of refs, and refs not owned by this runner are not sent.
func (s *Substrate) SampleUsage(ctx context.Context, refs []string) (map[string]runner.SandboxUsage, error) {
	own := make([]string, 0, len(refs))
	for _, r := range refs {
		if strings.HasPrefix(r, placement.RunnerRefPrefix(s.id)) {
			own = append(own, r)
		}
	}
	if len(own) == 0 {
		if len(refs) == 0 {
			return nil, nil
		}
		// Asked about refs none of which is this runner's: not an empty answer, and no one asked the runner.
		return nil, fmt.Errorf("%w: no ref asked of runner %s is its own", runner.ErrActivityUnavailable, s.id)
	}
	if !s.t.Online() {
		return nil, fmt.Errorf("%w: runner %s is offline", runner.ErrActivityUnavailable, s.id)
	}
	// The refs go in calls of UsageRefsPerCall, so no reply outgrows a control frame. A call that fails ends the walk
	// and the readings already in are kept.
	all := make(map[string]runner.SandboxUsage, len(own))
	for len(own) > 0 {
		chunk := own[:min(len(own), runnerwire.UsageRefsPerCall)]
		own = own[len(chunk):]
		var reply runnerwire.SandboxUsageReply
		err := s.call(ctx, runnerwire.MethodSandboxUsage, runnerwire.SandboxUsageArgs{Refs: chunk}, &reply)
		var we *runnerwire.Error
		if errors.As(err, &we) && we.Code == runnerwire.CodeRefused {
			if _, seen := oldRunnerLogged.LoadOrStore(s.id, struct{}{}); !seen {
				slog.Debug("runner does not answer sandbox_usage; its runs have no usage reading", "runner", s.id, "reason", we.Message)
			}
			return all, fmt.Errorf("%w: runner %s does not answer sandbox_usage", runner.ErrActivityUnavailable, s.id)
		}
		if err != nil {
			return all, err
		}
		got, err := reply.Check(chunk, time.Now())
		if err != nil {
			return all, fmt.Errorf("runner %s: %w", s.id, err)
		}
		maps.Copy(all, got)
	}
	return all, nil
}
