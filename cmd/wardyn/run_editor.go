// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/cjohnstoniv/wardyn/internal/cliutil"
)

// wardynSSHConfig is the ssh_config file Wardyn owns. ~/.ssh/config reaches it
// with one Include line, added only after the user says yes.
const wardynSSHConfig = "~/.wardyn/ssh_config"

// runEditorCmd returns `wardyn run editor <run-id>`: write the run's Host block
// to ~/.wardyn/ssh_config and open VS Code Remote-SSH on it over the SSH gateway.
func runEditorCmd(client clientFn) *cobra.Command {
	var dir string
	var advertisedProxy, forceKey bool
	cmd := &cobra.Command{
		Use:   "editor <run-id>",
		Short: "Open VS Code on a running sandbox over the SSH gateway",
		Long: `Open VS Code (Remote-SSH) on a RUNNING sandbox over the SSH gateway
(WARDYN_SSH_LISTEN), with your registered SSH key.

Writes the run's Host block to ~/.wardyn/ssh_config, a file Wardyn owns, then
runs: code --remote ssh-remote+wardyn-<run-id> <dir>. VS Code reads your
~/.ssh/config, so that file needs one line, "Include ~/.wardyn/ssh_config", at
the top; this command asks before adding it and, if you decline, prints the
line and stops. The Host block has the same HostName, Port, User and
ProxyCommand as 'wardyn run ssh --config', plus your key. A ProxyCommand the
deployment advertises is written only with --advertised-proxy, and then stays in
~/.wardyn/ssh_config: VS Code and any 'ssh wardyn-<run-id>' run it on this
computer on every connection until you remove the block.

VS Code needs "remote.SSH.localServerDownload": "always" in its settings (the
sandbox has no internet); see docs/SSH.md.

Without the gateway or a registered key it stops with one line saying so. The
key is made by 'wardyn ssh-key ensure', never by this command.

When the deployment turns SSH tickets on (WARDYN_SSH_TICKETS), no registered
key is needed: the Host block's ProxyCommand is 'wardyn run ssh-proxy', which
takes a 30-second single-use ticket with your sign-in (wardyn login) for each
connection VS Code opens and reaches the run over the HTTPS API. The block holds
no ticket and no key, and pins the gateway's host key in ~/.wardyn/known_hosts.
An advertised ProxyCommand is not written. --key writes the key form instead.
`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !strings.HasPrefix(dir, "/") || strings.ContainsAny(dir, "\r\n") {
				return fmt.Errorf("editor: --dir %q must be an absolute path in the sandbox", dir)
			}
			api := client()
			acc, err := resolveSSHAccessKey(cmd.Context(), api, "editor", args[0], advertisedProxy, forceKey)
			if err != nil {
				return err
			}
			cfg, err := expandHome(wardynSSHConfig)
			if err != nil {
				return err
			}
			identity := ""
			if acc.identity != "" {
				identity = defaultSSHKeyPath
			}
			block := sshConfigBlock(acc.gw, args[0], identity)
			if acc.ticket {
				if block, err = ticketHostBlock("editor", api.BaseURL, acc.gw, args[0]); err != nil {
					return err
				}
			}
			if err := upsertSSHHost(cfg, block); err != nil {
				return fmt.Errorf("editor: write %s: %w", cfg, err)
			}
			included, err := ensureSSHInclude(cmd, cfg)
			if err != nil {
				return err
			}
			if !included {
				return nil
			}
			c := exec.CommandContext(cmd.Context(), "code", "--remote", "ssh-remote+"+sshHostAlias(args[0]), dir)
			c.Env = cliutil.ScrubChildEnv(os.Environ())
			c.Stdin, c.Stdout, c.Stderr = os.Stdin, cmd.OutOrStdout(), cmd.ErrOrStderr()
			if err := c.Run(); err != nil {
				if errors.Is(err, exec.ErrNotFound) {
					return fmt.Errorf("editor: `code` is not on your PATH; in VS Code, Remote-SSH: Connect to Host, then %s", sshHostAlias(args[0]))
				}
				return fmt.Errorf("editor: code: %w", err)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&dir, "dir", "/home/agent/work", "folder in the sandbox to open")
	cmd.Flags().BoolVar(&forceKey, "key", false, "write the Host block with your registered SSH key even when the deployment offers SSH tickets")
	cmd.Flags().BoolVar(&advertisedProxy, "advertised-proxy", false, "write the ProxyCommand this deployment advertises into the Host block; it stays in ~/.wardyn/ssh_config and VS Code (or any ssh wardyn-<run-id>) runs it on this computer on every connection until you remove the block")
	return cmd
}

// upsertSSHHost writes block into the Wardyn-owned file at path, replacing the
// block for the same Host and keeping the others.
func upsertSSHHost(path, block string) error {
	host := strings.SplitN(block, "\n", 2)[0]
	var keep []string
	if raw, err := os.ReadFile(path); err == nil {
		var cur []string
		flush := func() {
			for len(cur) > 0 && strings.TrimSpace(cur[len(cur)-1]) == "" {
				cur = cur[:len(cur)-1] // the blank separator belongs to the join below
			}
			if len(cur) > 0 && cur[0] != host {
				keep = append(keep, strings.Join(cur, "\n")+"\n")
			}
			cur = nil
		}
		for _, ln := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
			if strings.HasPrefix(ln, "Host ") {
				flush()
			}
			cur = append(cur, ln)
		}
		flush()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writeFileAtomic(path, []byte(strings.Join(append(keep, block), "\n")), 0o600)
}

// writeFileAtomic replaces path with data through a temp file in the same
// directory (target's mode if it exists, else mode), fsynced and renamed, so a
// crash never leaves a half-written ssh config. A symlinked path, dangling or
// not, is written through to its target and stays a symlink.
func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	path, err := writeTarget(path)
	if err != nil {
		return err
	}
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".wardyn-tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// ensureSSHInclude reports whether ~/.ssh/config includes the Wardyn file,
// adding the line (first in the file, where ssh applies it to every host) only
// after the user agrees. A decline prints the line and returns false.
func ensureSSHInclude(cmd *cobra.Command, cfg string) (bool, error) {
	sshCfg, err := expandHome("~/.ssh/config")
	if err != nil {
		return false, err
	}
	raw, err := os.ReadFile(sshCfg)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("editor: read %s: %w", sshCfg, err)
	}
	for _, ln := range strings.Split(string(raw), "\n") {
		kw, arg := sshConfigLine(ln)
		// ssh applies an Include under a Host or Match line only to the hosts that block selects, so only an
		// Include above the first of them is the global one VS Code needs.
		if strings.EqualFold(kw, "Host") || strings.EqualFold(kw, "Match") {
			break
		}
		if strings.EqualFold(kw, "Include") && (arg == wardynSSHConfig || arg == cfg) {
			return true, nil
		}
	}
	line := "Include " + wardynSSHConfig
	fmt.Fprintf(cmd.ErrOrStderr(), "Add %q to the top of %s so VS Code can find the host? [y/N] ", line, sshCfg)
	ans, _ := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if a := strings.ToLower(strings.TrimSpace(ans)); a != "y" && a != "yes" {
		fmt.Fprintf(cmd.ErrOrStderr(), "\nNot changed. Put this line at the top of %s, then run the command again:\n  %s\n", sshCfg, line)
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(sshCfg), 0o700); err != nil {
		return false, fmt.Errorf("editor: %w", err)
	}
	if err := writeFileAtomic(sshCfg, append([]byte(line+"\n\n"), raw...), 0o600); err != nil {
		return false, fmt.Errorf("editor: write %s: %w", sshCfg, err)
	}
	return true, nil
}

// sshConfigLine is an ssh_config line's keyword and argument: ssh separates them with spaces, an "=", or both.
func sshConfigLine(ln string) (kw, arg string) {
	ln = strings.TrimSpace(ln)
	i := strings.IndexAny(ln, " \t=")
	if i < 0 {
		return ln, ""
	}
	return ln[:i], strings.TrimSpace(strings.TrimPrefix(strings.TrimLeft(ln[i:], " \t"), "="))
}

// writeTarget is the file a write to path lands on: every symlink followed, in the directory it sits in
// as the kernel resolves it, down to a link whose target does not exist yet. A path whose directory is
// missing is returned as it is, for the caller's own error.
func writeTarget(path string) (string, error) {
	for range 40 {
		dir, err := filepath.EvalSymlinks(filepath.Dir(path))
		if err != nil {
			return path, nil
		}
		path = filepath.Join(dir, filepath.Base(path))
		dest, err := os.Readlink(path)
		if err != nil {
			return path, nil
		}
		if !filepath.IsAbs(dest) {
			dest = filepath.Join(dir, dest)
		}
		path = dest
	}
	return "", errors.New("too many levels of symbolic links: " + path)
}
