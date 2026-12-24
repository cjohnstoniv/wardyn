// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package envbuild

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
)

// pushedDigestLine is the line the builder logs once its push is done: "Pushed <repository>@sha256:<64 hex>".
var pushedDigestLine = regexp.MustCompile(`\bPushed \S+@(sha256:[0-9a-f]{64})\b`)

// pushedLineOverlap is more than the longest pushedDigestLine: a repository name is at most 255 characters.
const pushedLineOverlap = 1 << 10

// pushedDigest reads the digest of the image an exited build container pushed from that container's own log. Every
// build can write to the cache registry, so what a tag there names now is no proof of what this build pushed.
// The last line wins: the image push follows every layer. A log without one fails the build.
func (b *Builder) pushedDigest(ctx context.Context, containerID string) (string, error) {
	rc, err := b.cli.ContainerLogs(ctx, containerID, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true})
	if err != nil {
		return "", fmt.Errorf("envbuild: read the build log for the pushed image's digest: %w", err)
	}
	defer rc.Close()
	pr, pw := io.Pipe()
	defer pr.Close()
	go func() {
		_, err := stdcopy.StdCopy(pw, pw, rc)
		pw.CloseWithError(err)
	}()
	digest := ""
	var tail []byte
	for lines := bufio.NewReader(pr); ; {
		// ReadLine splits an over-long line instead of growing with it: the build controls its own output. The end
		// of one part is read again with the next, so a record that spans two parts is found.
		part, more, err := lines.ReadLine()
		tail = append(tail, part...)
		if m := pushedDigestLine.FindAllSubmatch(tail, -1); len(m) > 0 {
			digest = string(m[len(m)-1][1])
		}
		if more {
			tail = tail[max(0, len(tail)-pushedLineOverlap):]
		} else {
			tail = tail[:0]
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("envbuild: read the build log for the pushed image's digest: %w", err)
		}
	}
	if digest == "" {
		return "", errors.New("envbuild: the build log does not name the digest of the image it pushed, so the image can't be checked. " +
			"Use the default envbuilder image (unset WARDYN_ENVBUILD_IMAGE) and a Docker log driver that `docker logs` can read")
	}
	return digest, nil
}
