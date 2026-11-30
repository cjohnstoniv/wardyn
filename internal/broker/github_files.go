// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	gh "github.com/google/go-github/v88/github"
)

// File is one root file of a repository, as ReadRootFiles found it. Branch is the branch it was read from.
// A file over the byte cap is named with TooLarge set and no text.
type File struct {
	Name     string
	Branch   string
	Size     int
	Text     string
	TooLarge bool
}

// githubFilesTimeout bounds one read of a repository's root: the listing and each file, every call under its
// own client timeout.
const githubFilesTimeout = 4 * githubClientTimeout

// GitHubAPIHost is the host the GitHub App's token mint and file reads contact.
const GitHubAPIHost = "api.github.com"

// githubReadFileTimeout bounds one ReadFile as a whole, the token mint included: the list fetch's ten seconds.
// A variable so a test can shorten it.
var githubReadFileTimeout = 10 * time.Second

// ReadRootFiles reads the files of repo's ("owner/name") root that names lists, at the default branch, in the
// order names gives them. Only an entry of type file counts: a symlink, a submodule or a directory with a
// listed name is left alone. A file of more than maxBytes comes back named with TooLarge and no text.
//
// It mints its own token as ListBranches does: one repository, contents:read and nothing else, handed back
// once the read is done. The token never leaves this function.
func (m *githubMinter) ReadRootFiles(ctx context.Context, repo string, names []string, maxBytes int) ([]File, error) {
	owner, rnames, err := splitRepos([]string{repo})
	if err != nil {
		return nil, err
	}
	tok, _, err := m.MintInstallationToken(ctx, []string{repo}, map[string]string{"contents": "read"}, defaultMaxTTL)
	if err != nil {
		return nil, githubRefusal(err)
	}
	defer func() { _ = m.Revoke(ctx, tok) }()
	ctx, cancel := context.WithTimeout(ctx, githubFilesTimeout)
	defer cancel()
	c, err := m.tokenClient(tok)
	if err != nil {
		return nil, fmt.Errorf("broker: build github client: %w", err)
	}
	r, _, err := c.Repositories.Get(ctx, owner, rnames[0])
	if err != nil {
		return nil, githubRefusal(err)
	}
	branch := r.GetDefaultBranch()
	at := &gh.RepositoryContentGetOptions{Ref: branch}
	_, root, _, err := c.Repositories.GetContents(ctx, owner, rnames[0], "", at)
	if err != nil {
		return nil, githubRefusal(err)
	}
	found := map[string]*gh.RepositoryContent{}
	for _, e := range root {
		if e.GetType() == "file" && slices.Contains(names, e.GetName()) {
			found[e.GetName()] = e
		}
	}
	var out []File
	for _, name := range names {
		e, ok := found[name]
		if !ok {
			continue
		}
		f := File{Name: name, Branch: branch, Size: e.GetSize()}
		if f.Size > maxBytes {
			f.TooLarge = true
			out = append(out, f)
			continue
		}
		one, _, _, err := c.Repositories.GetContents(ctx, owner, rnames[0], name, at)
		if err != nil {
			return nil, githubRefusal(err)
		}
		if one == nil || one.GetType() != "file" {
			continue
		}
		text, err := one.GetContent()
		if err != nil {
			return nil, fmt.Errorf("broker: decode %s: %w", name, err)
		}
		if f.Size = len(text); f.Size > maxBytes {
			f.TooLarge = true
		} else {
			f.Text = text
		}
		out = append(out, f)
	}
	return out, nil
}

// ReadFile reads the one file at path in repo ("owner/name"), at ref, or at the default branch when ref is
// empty. Only an entry of type file at exactly that path counts: a directory, a symlink or a submodule is
// refused with ErrGitHubRefused, as is a path GitHub does not have. A file of more than maxBytes comes back
// with TooLarge and no text, and so does an answer longer than such a file's could be, read no further.
//
// It mints its own token as ReadRootFiles does: one repository, contents:read and nothing else, handed back
// once the read is done. The token never leaves this function, and its client follows a redirect only within the
// scheme and host of the API (sameHostRedirect).
//
// githubReadFileTimeout, or ctx's deadline when that is sooner, bounds the whole call, the hand-back included.
// The mint and the reads end a fifth of the way short of that bound, and the hand-back has the rest, so it is
// tried even after a read that timed out and never runs past the bound.
func (m *githubMinter) ReadFile(ctx context.Context, repo, ref, path string, maxBytes int) (File, error) {
	owner, rnames, err := splitRepos([]string{repo})
	if err != nil {
		return File{}, err
	}
	end := time.Now().Add(githubReadFileTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(end) {
		end = d
	}
	ctx, cancel := context.WithDeadline(ctx, end.Add(-time.Until(end)/5))
	defer cancel()
	tok, _, err := m.MintInstallationToken(ctx, []string{repo}, map[string]string{"contents": "read"}, defaultMaxTTL)
	if err != nil {
		return File{}, githubRefusal(err)
	}
	defer func() {
		rctx, rcancel := context.WithDeadline(context.WithoutCancel(ctx), end)
		defer rcancel()
		_ = m.revokeWithin(rctx, tok)
	}()
	c, err := m.tokenClient(tok)
	if err != nil {
		return File{}, fmt.Errorf("broker: build github client: %w", err)
	}
	if ref == "" {
		r, _, err := c.Repositories.Get(ctx, owner, rnames[0])
		if err != nil {
			return File{}, githubRefusal(err)
		}
		ref = r.GetDefaultBranch()
	}
	one, err := readContents(ctx, c, owner, rnames[0], path, ref, maxBytes)
	if errors.Is(err, errGitHubTooLarge) {
		return File{Name: path, Branch: ref, TooLarge: true}, nil
	}
	if err != nil {
		return File{}, err
	}
	// GitHub answers a symlink to a file with the target's content and the target's path.
	if one == nil || one.GetType() != "file" || one.GetPath() != path {
		return File{}, fmt.Errorf("%w: %s is not a file", ErrGitHubRefused, path)
	}
	f := File{Name: path, Branch: ref, Size: one.GetSize()}
	if f.Size > maxBytes {
		f.TooLarge = true
		return f, nil
	}
	text, err := one.GetContent()
	if err != nil {
		return File{}, fmt.Errorf("broker: decode %s: %w", path, err)
	}
	if f.Size = len(text); f.Size > maxBytes {
		f.TooLarge = true
	} else {
		f.Text = text
	}
	return f, nil
}

// errGitHubTooLarge is a contents answer longer than readContents allows.
var errGitHubTooLarge = errors.New("broker: github answer is larger than the file cap allows")

// readContents is GetContents for one path at ref, reading at most what the answer for a file of maxBytes can
// take: the file base64 encoded with GitHub's line breaks, the path and ref in each of its links, and 16 KiB for
// the rest. A longer answer stops the read with errGitHubTooLarge, as does one the client's own answer cap refuses
// (ErrGitHubAnswerTooLarge: its declared length or its body passes githubMaxAnswerBytes), so how large the answer
// says it is never changes the result. A directory's answer comes back as nil.
func readContents(ctx context.Context, c *gh.Client, owner, repo, path, ref string, maxBytes int) (*gh.RepositoryContent, error) {
	u := fmt.Sprintf("repos/%v/%v/contents/%v", owner, repo, (&url.URL{Path: strings.TrimSuffix(path, "/")}).String())
	if ref != "" {
		u += "?" + url.Values{"ref": {ref}}.Encode()
	}
	req, err := c.NewRequest(ctx, "GET", u, nil)
	if err != nil {
		return nil, err
	}
	enc := base64.StdEncoding.EncodedLen(maxBytes)
	body := &cappedBuffer{limit: enc + enc/30 + 16*(len(path)+len(ref)) + 16<<10}
	if _, err := c.Do(req, body); err != nil {
		if errors.Is(err, errGitHubTooLarge) || errors.Is(err, ErrGitHubAnswerTooLarge) {
			return nil, errGitHubTooLarge
		}
		return nil, githubRefusal(err)
	}
	var one *gh.RepositoryContent
	if err := json.Unmarshal(body.buf.Bytes(), &one); err != nil {
		var dir []json.RawMessage
		if json.Unmarshal(body.buf.Bytes(), &dir) == nil {
			return nil, nil
		}
		return nil, fmt.Errorf("broker: decode the answer for %s: %w", path, err)
	}
	return one, nil
}

// cappedBuffer holds at most limit bytes and fails the write that would pass them.
type cappedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.limit {
		return 0, errGitHubTooLarge
	}
	return b.buf.Write(p)
}
