// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package guestagent

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"log/slog"
	"os/exec"
	"syscall"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/javatrust"
)

const (
	// javaTrustOffEnv is the marker the server (and a runner's withRunnerTrustedCA) puts in a run's env when the
	// deployment turned the Java trust store off (runner.JavaTrustOffEnv; this package does not import runner).
	javaTrustOffEnv = "WARDYN_SANDBOX_JAVA_TRUST"
	// javaTrustBound is how long one Init's Java builder may take: three keytool steps of up to 15 s each, plus slack.
	// On macOS the java_home probe has its own javaHomeBound, so a whole Init's Java work is at most their sum.
	javaTrustBound = 50 * time.Second
	javaHomeBound  = 10 * time.Second

	// The builder script's exit status: 0 published a store for this Init; javaExitDeclined is the normal outcome of
	// a clean-only or declined start (no CA, switch off, no keytool, directory refused); anything else is a failure.
	javaExitDeclined = 3
	javaExitFailed   = 4
	javaScriptTail   = "\ncase \"${st:-none}\" in ok) exit 0;; none) exit 3;; *) exit 4;; esac\n"
)

// javaTrustBoot is one Init's identity for the Java builder: 16 random bytes in hex (32 lower-case characters), so the
// same run id on the same disk gets a new identity at every Init, on macOS too where there is no /proc.
func javaTrustBoot() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// javaTrustCerts is the CERTIFICATE blocks of a PEM that parse; other blocks and bad certificates are skipped.
func javaTrustCerts(pemText string) []*x509.Certificate {
	var out []*x509.Certificate
	rest := []byte(pemText)
	for {
		var blk *pem.Block
		blk, rest = pem.Decode(rest)
		if blk == nil {
			return out
		}
		if blk.Type != "CERTIFICATE" {
			continue
		}
		if c, err := x509.ParseCertificate(blk.Bytes); err == nil {
			out = append(out, c)
		}
	}
}

// javaTrustEnv is the whole environment of one Java builder command: the exec path's fixed HOME, PATH and LANG, this
// Init's identity, the run's id and JAVA_HOME from the Init's own (non-secret) env, and the encoded store with its
// fingerprints when there are certificates to hold and the switch is on. Nothing else of the Init's reaches it, and
// none of the three Java option variables does. keytool, when set, is WARDYN_KEYTOOL (macOS).
func javaTrustEnv(home, boot string, in map[string]string, certs []*x509.Certificate, keytool string) ([]string, error) {
	env := []string{
		"HOME=" + home,
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"LANG=C.UTF-8",
		"WARDYN_JAVA_BOOT=" + boot,
	}
	for _, k := range []string{"WARDYN_RUN_ID", "JAVA_HOME"} {
		if v := in[k]; v != "" {
			env = append(env, k+"="+v)
		}
	}
	if keytool != "" {
		env = append(env, "WARDYN_KEYTOOL="+keytool)
	}
	if len(certs) > 0 && in[javaTrustOffEnv] != "off" {
		der, err := javatrust.Encode(certs)
		if err != nil {
			return nil, err
		}
		env = append(env, "WARDYN_MITM_CA_P12="+base64.StdEncoding.EncodeToString(der), "WARDYN_MITM_CA_SHA256="+javatrust.Fingerprints(certs))
	}
	return env, nil
}

// javaTrustCmd is one Java builder command (name and args): as the exec user (cred), in home, in its own session, with
// the exact env it is given and a bound on its run. Cancelling it (the deadline, or the Init's request going away)
// kills the whole process group, so no keytool and no watchdog of the script outlives it, and Run joins it.
func javaTrustCmd(ctx context.Context, home string, cred *syscall.Credential, env []string, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = home
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Credential: cred}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.Env = env
	return cmd
}

// javaWarn is the one fixed warning for a builder that failed. No option value, secret or certificate reaches a log.
func javaWarn() {
	slog.Warn("guest agent: the Java trust store was not built; JVM clients trust only the JDK's roots")
}

// runJavaTrust runs cmd through the seam, or itself when there is none, and says whether it published a store.
// The normal outcomes that publish none (javaExitDeclined) are silent; any other failure warns once.
func runJavaTrust(run func(*exec.Cmd) error, cmd *exec.Cmd) bool {
	if err := runJavaQuiet(run, cmd); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != javaExitDeclined {
			javaWarn()
		}
		return false
	}
	return true
}

// runJavaQuiet runs cmd through the seam, or itself when there is none, and returns its error unreported.
func runJavaQuiet(run func(*exec.Cmd) error, cmd *exec.Cmd) error {
	if run == nil {
		run = (*exec.Cmd).Run
	}
	return run(cmd)
}
