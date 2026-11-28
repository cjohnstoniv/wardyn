// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Command wardyn-mcp-host runs one local (stdio) MCP server inside its own MCP
// sandbox and serves it over streamable HTTP to that sandbox's proxy, which is
// the only thing that can reach it. Before the server starts it writes the CA
// files the sandbox's trust variables name; it starts the server from
// WARDYN_MCP_LAUNCH_JSON with no shell, and it exits when the server does.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
)

// installName is the file -install-to writes: a substrate whose MCP container has no copy of this program
// runs it with -install-to first, from an image that has no shell and no cp.
const installName = "wardyn-mcp-host"

func main() {
	os.Exit(mainCode(os.Args[1:], os.Executable, os.Stderr, func() (int, error) {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		defer stop()
		return run(ctx, options{
			caDir:   caDir,
			bundles: systemBundles,
			listen:  listenAddr,
			env:     os.Getenv,
			stderr:  os.Stderr,
		})
	}))
}

// mainCode is the exit code of one invocation. With -install-to it copies this program and returns, never
// reaching serve; with no flag it serves.
func mainCode(args []string, self func() (string, error), stderr io.Writer, serve func() (int, error)) int {
	fs := flag.NewFlagSet("wardyn-mcp-host", flag.ContinueOnError)
	fs.SetOutput(stderr)
	installDir := fs.String("install-to", "", "copy this program to `dir`/"+installName+" (a new file, mode 0555) and exit")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *installDir != "" {
		exe, err := self()
		if err == nil {
			err = installTo(*installDir, exe)
		}
		if err != nil {
			fmt.Fprintln(stderr, "wardyn-mcp-host: install:", err)
			return 1
		}
		return 0
	}
	code, err := serve()
	if err != nil {
		fmt.Fprintln(stderr, "wardyn-mcp-host:", err)
		if code == 0 {
			code = 1
		}
	}
	return code
}

// installTo copies the executable at exe to dir/installName, a file it creates (an existing one is an error),
// mode 0555 whatever the umask. It writes nothing else.
func installTo(dir, exe string) error {
	src, err := os.Open(exe)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(filepath.Join(dir, installName), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o555)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		return err
	}
	if err := dst.Chmod(0o555); err != nil {
		dst.Close()
		return err
	}
	return dst.Close()
}
