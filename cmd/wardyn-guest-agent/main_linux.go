// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Command wardyn-guest-agent runs as root inside a Linux VM sandbox and is how wardyn-runnerd reaches
// it: the harness launch, terminals and exec streams, managed files and folder shares. It serves the
// guestagent protocol on the virtio-serial port org.wardyn.agent.0, which reaches only the QEMU
// process outside the guest; it opens no network listener. Every exec runs as the image's agent user
// (uid 1000).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"os/user"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/cjohnstoniv/wardyn/internal/version"
	"github.com/cjohnstoniv/wardyn/internal/vm/guestagent"
)

func main() {
	// The SSH gateway's `-L` forward and the UI-app relay exec this mode: a VM has no socat.
	if len(os.Args) > 1 && os.Args[1] == guestagent.ForwardVerb {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		code := guestagent.ForwardMain(ctx, os.Args[2:], os.Stdin, os.Stdout, os.Stderr)
		stop()
		os.Exit(code)
	}
	port := flag.String("port", "/dev/virtio-ports/"+guestagent.PortName, "the virtio-serial port to serve")
	out := flag.String("out", "/var/lib/wardyn-guest/out", "directory for detached execs' output (on the root disk, not the /run tmpfs)")
	flag.Parse()
	if err := run(*port, *out); err != nil {
		slog.Error("wardyn-guest-agent", "err", err)
		os.Exit(1)
	}
}

func run(port, out string) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	cred, err := agentCred()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(out, 0o700); err != nil {
		return err
	}
	// udev creates the port's name a moment after the device appears.
	for deadline := time.Now().Add(time.Minute); ; {
		if _, err := os.Stat(port); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) || time.Now().After(deadline) {
			return fmt.Errorf("the guest agent port %s: %w", port, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	srv := &guestagent.Server{Version: version.String(), Cred: cred, Home: guestagent.AgentHome, OutDir: out, CADir: guestagent.CADir, SystemRoots: guestagent.SystemRoots, Mount: guestagent.MountVirtiofs, MarkerDir: "/run",
		Swaps:  "/proc/swaps",
		RunDir: "/run", MountSensorTmpfs: guestagent.MountSensorTmpfs, Statfs: unix.Statfs,
		SignInStore: func(off bool) error { return guestagent.MountSignInStore(guestagent.AgentHome, off) }}
	h, err := srv.Handler()
	if err != nil {
		return err
	}
	slog.Info("wardyn-guest-agent serving", "port", port, "version", version.String())
	return guestagent.ServePort(ctx, port, h)
}

// agentCred is the agent user with its supplementary groups, as a container exec gets them.
func agentCred() (*syscall.Credential, error) {
	u, err := user.LookupId(strconv.Itoa(guestagent.AgentUID))
	if err != nil {
		return nil, fmt.Errorf("the image has no agent user (uid %d): %w", guestagent.AgentUID, err)
	}
	cred := &syscall.Credential{Uid: guestagent.AgentUID, Gid: guestagent.AgentGID}
	gids, err := u.GroupIds()
	if err != nil {
		return nil, err
	}
	for _, g := range gids {
		if n, err := strconv.ParseUint(g, 10, 32); err == nil && n != guestagent.AgentGID {
			cred.Groups = append(cred.Groups, uint32(n))
		}
	}
	return cred, nil
}
