// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recording

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// An erasure unlinks a run's lock file while saves open it. An open that finds the name taken and then gone makes it
// anew instead of failing with "no such file or directory". Mutation: open the existing name once, and an open fails.
func TestControlFile_ANameUnlinkedBetweenTheOpensIsMadeAnew(t *testing.T) {
	root := t.TempDir()
	dir, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	done := make(chan struct{})
	var unlink, open sync.WaitGroup
	unlink.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
				_ = os.Remove(filepath.Join(root, "run.lock"))
			}
		}
	})
	for range 4 {
		open.Go(func() {
			for range 2000 {
				f, err := controlFile(dir, "run.lock")
				if err != nil {
					t.Errorf("open: %v", err)
					return
				}
				_ = f.Close()
			}
		})
	}
	open.Wait()
	close(done)
	unlink.Wait()
}
