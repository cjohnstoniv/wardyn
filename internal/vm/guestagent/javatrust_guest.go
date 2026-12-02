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
	javaTrustBound = 40 * time.Second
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
// the exact env it is given and a bound on its run.
func javaTrustCmd(ctx context.Context, home string, cred *syscall.Credential, env []string, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = home
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Credential: cred}
	cmd.Env = env
	return cmd
}

// runJavaTrust runs cmd through the seam, or itself when there is none. A failure is one fixed warning: no value, no
// certificate and no env reaches the log.
func runJavaTrust(run func(*exec.Cmd) error, cmd *exec.Cmd) bool {
	if run == nil {
		run = (*exec.Cmd).Run
	}
	if err := run(cmd); err != nil {
		slog.Warn("guest agent: the Java trust store was not built; JVM clients trust only the JDK's roots")
		return false
	}
	return true
}
