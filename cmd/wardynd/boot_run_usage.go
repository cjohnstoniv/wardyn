// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"flag"
	"fmt"
	"os"
)

// exitOnBadRunUsage refuses to boot on a WARDYN_RUN_USAGE other than on or off: a typo must not leave an operator
// believing runs' usage is read when it is not, or the reverse.
func exitOnBadRunUsage(f *bootFlags) {
	if v := *f.runUsage; v != "on" && v != "off" {
		fmt.Fprintf(flag.CommandLine.Output(), "WARDYN_RUN_USAGE is %q; want on or off\n", v)
		os.Exit(2)
	}
}
