// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package guestagent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/atomicfile"
)

// gitIdentity moves the run's author (the person) from the env into git's global config, so a repository's own
// user.* names the author. Only a key neither global file sets is written, each in a section gitAuthorSection
// marks, at the start of git's XDG file (~/.config/git/config, made 0644 in a 0755 directory when absent), and only
// where the scrub can take it out again (prependHomeConfig). git
// reads that file first of the global files, so ~/.gitconfig, a [user] or [include]/[includeIf] (a work
// identity for some repositories) in either file, and a repository's own config all win, each key on its own.
// MacScrub drops the sections again unless someone changed them. The committer env stays, so a commit's
// committer still names the run. The env stays when the file cannot be written, or when XDG_CONFIG_HOME moves
// git's XDG file where the scrub does not look.
func (a *AgentRun) gitIdentity() {
	name, email, home := a.Env["GIT_AUTHOR_NAME"], a.Env["GIT_AUTHOR_EMAIL"], a.Env["HOME"]
	if name == "" || email == "" || a.Env["XDG_CONFIG_HOME"] != "" || strings.ContainsAny(name+email, "\x00\n") {
		return
	}
	files := []string{filepath.Join(home, ".gitconfig"), filepath.Join(home, MacGitXDGConfig)}
	secs := ""
	for _, kv := range [][2]string{{"name", name}, {"email", email}} {
		if !a.gitGlobalSets(files, "user."+kv[0]) {
			secs += gitAuthorSection(kv[0], kv[1])
		}
	}
	if secs != "" {
		if err := prependHomeConfig(home, MacGitXDGConfig, secs); err != nil {
			a.say("the run's git author stays in the environment: " + err.Error())
			return
		}
	}
	delete(a.Env, "GIT_AUTHOR_NAME")
	delete(a.Env, "GIT_AUTHOR_EMAIL")
}

// gitGlobalSets reports whether one of git's global files sets key, its includes followed.
func (a *AgentRun) gitGlobalSets(files []string, key string) bool {
	for _, f := range files {
		out, err := a.Run("", []string{"git", "config", "--file", f, "--includes", "--get", key}, a.environ(), "")
		if err == nil && strings.TrimSpace(out) != "" {
			return true
		}
	}
	return false
}

// afterPreamble puts secs after old's leading lines that open no section (comments and blank lines, which set
// nothing), so each of secs' sections ends where one of old's begins and the scrub takes it out whole.
func afterPreamble(old, secs string) string {
	i := 0
	for _, l := range strings.SplitAfter(old, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "[") {
			break
		}
		i += len(l)
	}
	pre := old[:i]
	if pre != "" && !strings.HasSuffix(pre, "\n") {
		pre += "\n"
	}
	return pre + secs + old[i:]
}

// prependHomeConfig puts text before every section of the git config file rel in home (afterPreamble), through home as an os.Root, only
// where MacScrub can read and rewrite it again: a regular file, never a link (dangling or not), inside the home,
// at most scrubReadMax bytes with text added. Anything else is an error and nothing is written, so a section the
// scrub could not remove never names the next run's author. A temporary file with the old file's mode is renamed
// over it, so a failed write leaves the old file as it was.
func prependHomeConfig(home, rel, text string) error {
	root, err := os.OpenRoot(home)
	if err != nil {
		return err
	}
	defer root.Close()
	mode := os.FileMode(0o644)
	var old []byte
	fi, err := root.Lstat(rel)
	switch {
	case err == nil:
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("~/%s is not a regular file, so a stop could not clean it", rel)
		}
		mode = fi.Mode().Perm()
		if fi.Size()+int64(len(text)) > scrubReadMax {
			return fmt.Errorf("~/%s would be larger than a stop cleans", rel)
		}
		if old, err = root.ReadFile(rel); err != nil {
			return err
		}
	case errors.Is(err, os.ErrNotExist):
		if err := root.MkdirAll(filepath.Dir(rel), 0o755); err != nil {
			return err
		}
	default:
		return err
	}
	content := afterPreamble(string(old), text)
	if len(content) > scrubReadMax {
		return fmt.Errorf("~/%s would be larger than a stop cleans", rel)
	}
	tmp := filepath.Join(filepath.Dir(rel), fmt.Sprintf(".wardyn-gitconfig-%d", time.Now().UnixNano()))
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = f.WriteString(content)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err != nil {
		_ = f.Close()
	} else {
		err = atomicfile.Commit(f, func() error { return root.Rename(tmp, rel) })
	}
	if err != nil {
		_ = root.Remove(tmp)
	}
	return err
}

// gitBrokerRoutes points git at the run proxy's brokers (configure_git_broker_insteadof and
// configure_git_pat_broker_insteadof): a GitHub repo of the run's github_token grant, and each host of
// the never-resident git_pat lane. The guest has no credential helper, so the brokers are its only route.
func (a *AgentRun) gitBrokerRoutes() {
	base := strings.TrimSuffix(cmpOr(a.Env["WARDYN_PROXY_URL"], "http://wardyn-proxy:3128"), "/")
	if a.Env["WARDYN_GITHUB_GRANT_ID"] != "" {
		records := a.Env["WARDYN_REPOS"]
		if records == "" && a.Env["WARDYN_REPO_SLUG"] != "" {
			records = "\t\t" + a.Env["WARDYN_REPO_SLUG"]
		}
		ssh := a.Env["WARDYN_SSH_GRANTS"] != "" && a.Env["WARDYN_SSH_GRANTS"] != "{}"
		for _, rec := range strings.Split(records, "\n") {
			slug := strings.TrimSuffix(repoField(rec, 2), ".git")
			for _, p := range []string{"https://github.com/", "http://github.com/"} {
				slug = strings.TrimPrefix(slug, p)
			}
			if !ghSlug.MatchString(slug) {
				continue
			}
			broker := base + "/wardyn/gh/" + slug
			_ = a.git("", "config", "--global", "url."+broker+".insteadOf", "https://github.com/"+slug)
			if !ssh {
				_ = a.git("", "config", "--global", "--add", "url."+broker+".insteadOf", "git@github.com:"+slug)
				_ = a.git("", "config", "--global", "--add", "url."+broker+".insteadOf", "ssh://git@github.com/"+slug)
			}
		}
	}
	for _, entry := range strings.Fields(a.Env["WARDYN_GIT_PAT_BROKER_HOSTS"]) {
		if !hostLike.MatchString(entry) {
			continue
		}
		host := entry[strings.Index(entry, "@")+1:]
		_ = a.git("", "config", "--global", "--add", "url."+base+"/wardyn/git/"+host+"/.insteadOf", "https://"+entry+"/")
	}
}

// repoField is field i (url, dest, slug, ref) of a WARDYN_REPOS record.
func repoField(rec string, i int) string {
	f := strings.Split(rec, "\t")
	if i < len(f) {
		return f[i]
	}
	return ""
}
