// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package envbuild

import (
	"errors"
	"strings"
	"testing"
)

// The envbuild SSRF/RCE rule: caller-supplied git URLs/refs
// flow into envbuilder (ENVBUILDER_GIT_URL/REF). Only https:// remote
// clones are allowed; git://, file://, ssh://, scp-like, and ext:: transports — and any
// control chars / leading-dash refs — must be rejected.
func TestValidateBuildInput(t *testing.T) {
	cases := []struct {
		name    string
		spec    BuildSpec
		wantErr bool
	}{
		{"https ok", BuildSpec{RepoURL: "https://github.com/example/repo", OutputImageTag: "x"}, false},
		{"git scheme refused", BuildSpec{RepoURL: "git://example.com/repo.git", OutputImageTag: "x"}, true},
		{"any ref is refused: the builder cannot check one out", BuildSpec{RepoURL: "https://github.com/example/repo", Ref: "main", OutputImageTag: "x"}, true},
		{"empty url", BuildSpec{RepoURL: "", OutputImageTag: "x"}, true},
		{"file scheme", BuildSpec{RepoURL: "file:///etc/passwd", OutputImageTag: "x"}, true},
		{"ssh scheme", BuildSpec{RepoURL: "ssh://git@example.com/repo", OutputImageTag: "x"}, true},
		{"scp-like ssh", BuildSpec{RepoURL: "git@example.com:repo.git", OutputImageTag: "x"}, true},
		{"ext transport helper", BuildSpec{RepoURL: "ext::sh -c touch${IFS}/tmp/pwn", OutputImageTag: "x"}, true},
		{"local path", BuildSpec{RepoURL: "/srv/repo", OutputImageTag: "x"}, true},
		{"url with newline", BuildSpec{RepoURL: "https://github.com/example/repo\nfoo", OutputImageTag: "x"}, true},
		{"leading-dash ref", BuildSpec{RepoURL: "https://github.com/example/repo", Ref: "--upload-pack=evil", OutputImageTag: "x"}, true},
		{"ref with control char", BuildSpec{RepoURL: "https://github.com/example/repo", Ref: "ma\x00in", OutputImageTag: "x"}, true},

		// Devcontainer path must stay inside the cloned repo.
		{"any devcontainer path is refused: the builder ignores it", BuildSpec{RepoURL: "https://github.com/example/repo", DevcontainerPath: ".devcontainer/devcontainer.json", OutputImageTag: "x"}, true},
		{"devcontainer traversal", BuildSpec{RepoURL: "https://github.com/example/repo", DevcontainerPath: "../../etc/passwd", OutputImageTag: "x"}, true},
		{"devcontainer absolute", BuildSpec{RepoURL: "https://github.com/example/repo", DevcontainerPath: "/etc/passwd", OutputImageTag: "x"}, true},
		{"devcontainer dotdot segment", BuildSpec{RepoURL: "https://github.com/example/repo", DevcontainerPath: "a/../../b", OutputImageTag: "x"}, true},
		{"devcontainer backslash", BuildSpec{RepoURL: "https://github.com/example/repo", DevcontainerPath: "a\\b", OutputImageTag: "x"}, true},
		{"devcontainer leading dash", BuildSpec{RepoURL: "https://github.com/example/repo", DevcontainerPath: "-rf", OutputImageTag: "x"}, true},

		// Input-length bound.
		{"over-long repo url", BuildSpec{RepoURL: "https://example.com/" + strings.Repeat("a", maxBuildInputLen), OutputImageTag: "x"}, true},

		// the output tag is a caller-supplied string that reaches
		// envbuilder's environment and the finalize Dockerfile, and the
		// generated-files entry point has run it through validateGeneratedTag
		// since it was written. The git path bounded its LENGTH and nothing
		// else, so the two doors into the same build disagreed about the same
		// field. Defence in depth (finalizeImage and the daemon both reject it
		// later) is not a reason for one door to be the loose one.
		{"output tag with newline", BuildSpec{RepoURL: "https://github.com/example/repo", OutputImageTag: "wardyn-env/x:latest\nFROM evil"}, true},
		{"output tag with NUL", BuildSpec{RepoURL: "https://github.com/example/repo", OutputImageTag: "wardyn-env/x:lat\x00est"}, true},
		{"output tag with a space", BuildSpec{RepoURL: "https://github.com/example/repo", OutputImageTag: "wardyn-env/x :latest"}, true},
		{"ordinary output tag ok", BuildSpec{RepoURL: "https://github.com/example/repo", OutputImageTag: "wardyn-env/run-1:latest"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateBuildInput(tc.spec)
			if tc.wantErr && err == nil {
				t.Fatalf("expected error for %q (ref %q), got nil", tc.spec.RepoURL, tc.spec.Ref)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.spec.RepoURL, err)
			}
		})
	}
}

// A devcontainer path is refused with its own plain error: the pinned builder ignores the path option and
// would read the repository's default devcontainer whatever was asked.
func TestValidateBuildInput_DevcontainerPathIsRefusedPlainly(t *testing.T) {
	for _, path := range []string{".devcontainer/devcontainer.json", ".devcontainer/custom.json"} {
		err := validateBuildInput(BuildSpec{RepoURL: "https://github.com/example/repo", DevcontainerPath: path, OutputImageTag: "x"})
		if !errors.Is(err, ErrDevcontainerPathUnsupported) {
			t.Fatalf("path %q: err = %v, want ErrDevcontainerPathUnsupported", path, err)
		}
		if !strings.Contains(err.Error(), "default devcontainer") || !strings.Contains(err.Error(), path) {
			t.Errorf("path %q: err = %q, want it to name the default devcontainer and the asked path", path, err)
		}
	}
	if err := validateBuildInput(BuildSpec{RepoURL: "https://github.com/example/repo", OutputImageTag: "x"}); err != nil {
		t.Errorf("no path: err = %v, want nil", err)
	}
}

// A ref is refused with its own plain error: the pinned builder has no ref option and would build the
// repository's default branch whatever was asked.
func TestValidateBuildInput_RefIsRefusedPlainly(t *testing.T) {
	for _, ref := range []string{"main", "refs/heads/feature", "v1.2.3", strings.Repeat("ab", 20)} {
		err := validateBuildInput(BuildSpec{RepoURL: "https://github.com/example/repo", Ref: ref, OutputImageTag: "x"})
		if !errors.Is(err, ErrRefUnsupported) {
			t.Fatalf("ref %q: err = %v, want ErrRefUnsupported", ref, err)
		}
		if !strings.Contains(err.Error(), "default branch") || !strings.Contains(err.Error(), ref) {
			t.Errorf("ref %q: err = %q, want it to name the default branch and the asked ref", ref, err)
		}
	}
	if err := validateBuildInput(BuildSpec{RepoURL: "https://github.com/example/repo", OutputImageTag: "x"}); err != nil {
		t.Errorf("no ref: err = %v, want nil", err)
	}
}
