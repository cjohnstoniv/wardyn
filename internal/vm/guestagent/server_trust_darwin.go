// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package guestagent

import (
	"bytes"
	"cmp"
	"context"
	"crypto/x509"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/javatrust"
)

// buildJavaTrust runs the Java trust builder as the agent account on every Init: it removes what a previous start left
// in its directory and, when the run carries a CA and the switch is on, builds this run's store from the JDK
// java_home names. Root only makes or checks the agent's directory, through descriptors (macJavaWorkDir, macJavaCheck),
// and nothing in the agent's home. A path the descriptor walk refuses, or cannot make, gets no access at all: no
// builder runs. A clean-only Init checks the existing directory the same way, without creating anything, and skips the
// builder when there is none. It reports the JAVA_TOOL_OPTIONS value to export when the store was published for this
// Init, and never fails the Init.
func (s *Server) buildJavaTrust(ctx context.Context, in Init) (string, bool) {
	boot, err := javaTrustBoot()
	if err != nil {
		javaWarn()
		return "", false
	}
	var certs []*x509.Certificate
	if in.Env[javaTrustOffEnv] != "off" {
		for _, f := range in.Files {
			if f.Path == MacCABundlePath {
				certs = javaTrustCerts(string(f.Content))
			}
		}
	}
	uid, gid := uint32(os.Getuid()), uint32(os.Getgid())
	if s.Cred != nil {
		uid, gid = s.Cred.Uid, s.Cred.Gid
	}
	if len(certs) > 0 {
		mk := s.JavaWorkDir
		if mk == nil {
			mk = macJavaWorkDir
		}
		if err := mk(MacJavaRoot, uid, gid); err != nil {
			slog.Warn("guest agent: the Java trust directory could not be prepared; JVM clients trust only the JDK's roots")
			return "", false
		}
	} else {
		check := s.JavaDirCheck
		if check == nil {
			check = macJavaCheck
		}
		present, err := check(MacJavaRoot, uid)
		if err != nil {
			slog.Warn("guest agent: the Java trust directory is not safe to clean; it is left alone")
			return "", false
		}
		if !present {
			return "", false
		}
	}
	keytool := ""
	if len(certs) > 0 {
		// Never /usr/bin/keytool: on macOS it is a stub that prompts to install Java. A machine with no JDK is
		// normal: the probe's failure is not reported, and the builder then only cleans.
		env0, err := javaTrustEnv(s.Home, boot, in.Env, nil, "")
		if err != nil {
			javaWarn()
			return "", false
		}
		jctx, cancel := context.WithTimeout(ctx, javaHomeBound)
		cmd := javaTrustCmd(jctx, s.Home, s.Cred, env0, "/usr/libexec/java_home")
		var out bytes.Buffer
		cmd.Stdout = &out
		if runJavaQuiet(s.JavaRun, cmd) == nil {
			if h := strings.TrimSpace(out.String()); h != "" {
				keytool = h + "/bin/keytool"
			}
		}
		cancel()
		if keytool == "" {
			certs = nil
		}
	}
	env, err := javaTrustEnv(s.Home, boot, in.Env, certs, keytool)
	if err != nil {
		javaWarn()
		return "", false
	}
	bctx, cancel := context.WithTimeout(ctx, javaTrustBound)
	defer cancel()
	if !runJavaTrust(s.JavaRun, javaTrustCmd(bctx, s.Home, s.Cred, env, "/bin/sh", "-c", macJavaScript())) || len(certs) == 0 {
		return "", false
	}
	return javatrust.Merge(in.Env, in.SecretEnv, MacJavaTrustPath)
}

// buildCA writes MacCAFullPath from the system roots and the CA Init has just written.
func (s *Server) buildCA(files []File) error {
	for _, f := range files {
		if f.Path == MacCABundlePath {
			b, err := caFullBundle(s.path(MacSystemRoots), f.Content)
			if err != nil {
				return err
			}
			return s.writeTrust(filepath.Base(MacCAFullPath), 0o644, func(fh *os.File) error {
				_, err := fh.Write(b)
				return err
			})
		}
	}
	return nil
}

// writeTrust writes name in MacTrustDir, root's, with mode perm, through descriptors (writeTrusted): under Root the
// walk starts at Root; otherwise at "/".
func (s *Server) writeTrust(name string, perm os.FileMode, fill func(*os.File) error) error {
	return writeTrusted(cmp.Or(s.Root, "/"), MacTrustDir, name, perm, s.Cred, fill)
}

// writePinned writes the guest path p, root's, with mode perm, through descriptors: no link on p's parents
// redirects it (writePinned, pinnedDir). Under Root the walk starts at Root; otherwise at "/", with a leading
// /etc, /var or /tmp spelled through /private.
func (s *Server) writePinned(p string, perm os.FileMode, fill func(*os.File) error) error {
	if s.Root != "" {
		return writePinned(s.Root, p, perm, fill)
	}
	return writePinned("/", resolveSystemLinks(p), perm, fill)
}
