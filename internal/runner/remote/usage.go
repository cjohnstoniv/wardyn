// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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
// refuses the call (an older runner does not know it), gives no reading and no error. A reply with anything the
// check refuses is dropped whole. Every key in a reading is one of refs, and refs not owned by this runner are not sent.
func (s *Substrate) SampleUsage(ctx context.Context, refs []string) (map[string]runner.SandboxUsage, error) {
	own := make([]string, 0, len(refs))
	for _, r := range refs {
		if strings.HasPrefix(r, placement.RunnerRefPrefix(s.id)) {
			own = append(own, r)
		}
	}
	if len(own) == 0 || !s.t.Online() {
		return nil, nil
	}
	var reply runnerwire.SandboxUsageReply
	err := s.call(ctx, runnerwire.MethodSandboxUsage, runnerwire.SandboxUsageArgs{Refs: own}, &reply)
	var we *runnerwire.Error
	if errors.As(err, &we) && we.Code == runnerwire.CodeRefused {
		if _, seen := oldRunnerLogged.LoadOrStore(s.id, struct{}{}); !seen {
			slog.Debug("runner does not answer sandbox_usage; its runs have no usage reading", "runner", s.id, "reason", we.Message)
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	got, err := reply.Check(own, time.Now())
	if err != nil {
		return nil, fmt.Errorf("runner %s: %w", s.id, err)
	}
	return got, nil
}
