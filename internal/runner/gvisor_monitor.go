// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import "errors"

// ErrGvisorMonitorUnavailable is the refusal of a spec with GvisorMonitor set where the traced gVisor runtime
// cannot run it: a substrate that does not advertise it (Kubernetes, a runner older than the field, a Docker host
// with no runsc-trace runtime registered), or a class other than CC2. The run is never started untraced.
var ErrGvisorMonitorUnavailable = errors.New("this sandbox cannot run under the traced gVisor runtime (runsc-trace) that gVisor runtime monitoring needs")
