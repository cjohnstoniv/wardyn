// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package guestagent is the contract between wardyn-runnerd and the Wardyn guest agent inside a Linux
// VM sandbox. The agent serves HTTP/2 with prior knowledge over one virtio-serial port
// (PortName); runnerd reaches it through the QEMU chardev socket in the run's ctl directory. One byte
// stream carries every session (the harness, terminals, exec streams) with HTTP/2's own flow
// control per session; there is no network listener in the guest. Each host connection carries its
// bytes in records (record.go) and opens with a hello record the agent echoes, which marks where its
// session starts on the port.
//
// Requests:
//
//	GET  /v1/ready                      Ready
//	POST /v1/init                       Init, once per boot
//	POST /v1/exec                       full-duplex body of frames: ExecRequest first
//	GET  /v1/exec/{id}                  ExecState
//	GET  /v1/exec/{id}/output?offset=N  a detached exec's output from N, following until it exits
//	GET  /v1/agent                      ExecState of the latest detached exec
//	POST /v1/agent/pause                AgentSignal: stop the latest detached exec's process group (SIGSTOP)
//	POST /v1/agent/resume               AgentSignal: continue it (SIGCONT)
//	POST /v1/scrub                      ScrubReport: a macOS guest removes what the run wrote (MacScrub)
package guestagent

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"time"
)

// agentHTTP2Config is the guest agent's HTTP/2 receive windows. An exec's input is its request body, which the
// agent reads only as fast as the exec's process reads its stdin, so each stream holds at most its own window and
// the connection's has room for every stream at once: an exec whose input goes unread never stalls another's.
func agentHTTP2Config() *http.HTTP2Config {
	const streams, perStream = 250, 256 << 10
	return &http.HTTP2Config{MaxConcurrentStreams: streams, MaxReceiveBufferPerStream: perStream,
		MaxReceiveBufferPerConnection: streams * perStream}
}

// newAgentServer is the guest agent's HTTP server for h: cleartext HTTP/2 with agentHTTP2Config's windows. ServePort,
// a macOS guest's sessions and the test rigs build theirs here, so a test of the windows runs the server they serve.
func newAgentServer(h http.Handler) *http.Server {
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	return &http.Server{Handler: h, Protocols: &protocols, HTTP2: agentHTTP2Config(), ReadHeaderTimeout: time.Minute}
}

// PortName is the virtio-serial port the agent serves; in the guest it is /dev/virtio-ports/PortName.
const PortName = "org.wardyn.agent.0"

// AgentUID and AgentGID are the image contract's agent user (as in the container images): every exec
// runs as it, with its home at AgentHome.
const (
	AgentUID  = 1000
	AgentGID  = 1000
	AgentHome = "/home/agent"
)

// Ready is GET /v1/ready's answer.
type Ready struct {
	Version string `json:"version"`
	// TrustDir says the agent takes a run's CA at MacCABundlePath, in MacTrustDir (a macOS guest agent
	// that predates it takes it at MacLegacyCABundlePath).
	TrustDir bool `json:"trust_dir,omitempty"`
}

// Init is POST /v1/init: what the sandbox holds before its first exec. Env and SecretEnv reach every
// exec (SecretEnv is held in the agent's memory only, never written to the guest's disk); Files are
// written as root before the answer; Mounts are virtiofs shares mounted at their targets.
// SignInsOff makes the sign-in store read-only, so a desktop keeps no sign-ins (#2972).
type Init struct {
	Env        map[string]string `json:"env,omitempty"`
	SecretEnv  map[string]string `json:"secret_env,omitempty"`
	Files      []File            `json:"files,omitempty"`
	Mounts     []Mount           `json:"mounts,omitempty"`
	SignInsOff bool              `json:"sign_ins_off,omitempty"`
	// Disks are a macOS run's disk drives, each mounted at its target after the Mounts. A Linux VM is
	// never sent one.
	Disks []Disk `json:"disks,omitempty"`
	// DesktopPassword is a macOS run's VNC password, which the host's helper made (its ctl.sock
	// desktop_password read); the guest agent sets it in Screen Sharing. A secret: Init prints with it
	// and SecretEnv's values redacted. A Linux guest ignores it.
	DesktopPassword string `json:"desktop_password,omitempty"`
	// RunCA is the PEM of the one CA a macOS run's proxy minted for this run. The guest agent trusts
	// it in the guest's System keychain, for TLS only, before Init answers (MacKeychain). The
	// operator's CAs are not in it. A Linux guest ignores it.
	RunCA string `json:"run_ca,omitempty"`
	// Fork says a Linux guest's disk is another run's snapshot. Every Init first removes the files the last
	// Init on the disk wrote, by the record it kept; a fork's Init is refused when that record is missing.
	Fork bool `json:"fork,omitempty"`
	// GuestSensor starts the in-guest kernel sensor before Init answers. The token is held in root-only memory and a 0400 file on a tmpfs the guest agent mounts at SensorRunDir; no exec ever sees it.
	GuestSensor *GuestSensorInit `json:"guest_sensor,omitempty"`
}

// GuestSensorInit is the in-guest sensor's start: the token that authenticates it to the run's proxy.
type GuestSensorInit struct {
	Token string `json:"token"`
}

// String and GoString print the token redacted, so a print of the pointer inside an Init never carries it.
func (GuestSensorInit) String() string   { return "{Token:[redacted]}" }
func (GuestSensorInit) GoString() string { return "guestagent.GuestSensorInit{Token:[redacted]}" }

// In-guest kernel sensor states, as InitResult.GuestSensor answers them. SensorDir holds the sensor's binaries,
// 0700 root; SensorRunDir is its tmpfs, where the token and the raw export live. A guest image without the sensor
// answers GuestSensorAbsent.
const (
	GuestSensorReady  = "ready"
	GuestSensorAbsent = "absent"
	GuestSensorFailed = "failed"

	SensorDir    = "/usr/local/lib/wardyn-sensor"
	SensorRunDir = "/run/wardyn-sensor"
)

// initPrint is Init without its String method, so printing it does not recurse.
type initPrint Init

// redacted is in with its secrets replaced, for printing.
func (in Init) redacted() initPrint {
	p := initPrint(in)
	if p.DesktopPassword != "" {
		p.DesktopPassword = "[redacted]"
	}
	if p.GuestSensor != nil {
		p.GuestSensor = &GuestSensorInit{Token: "[redacted]"}
	}
	if len(p.SecretEnv) > 0 {
		p.SecretEnv = make(map[string]string, len(in.SecretEnv))
		for k := range in.SecretEnv {
			p.SecretEnv[k] = "[redacted]"
		}
	}
	return p
}

// String, GoString and LogValue print Init with its secrets redacted, so a debug print or a %v in a log line
// never carries them. The wire form (JSON) is unchanged.
func (in Init) String() string   { return fmt.Sprintf("%+v", in.redacted()) }
func (in Init) GoString() string { return fmt.Sprintf("%#v", in.redacted()) }

// LogValue is the same for slog, whose JSON handler would otherwise marshal the secrets.
func (in Init) LogValue() slog.Value { return slog.StringValue(in.String()) }

// InitResult is POST /v1/init's answer. SignIns says what the agent made of the sign-in store:
// SignInsMemory, SignInsNone, or empty from an agent that has no store (an older one answers {}).
type InitResult struct {
	SignIns string `json:"sign_ins,omitempty"`
	// GuestSensor is what became of the in-guest kernel sensor (GuestSensorReady, GuestSensorAbsent or
	// GuestSensorFailed) and GuestSensorReason why it is not ready; both absent when no sensor was asked for, and
	// from an agent that predates them. "ready" is this agent's own report.
	GuestSensor       string `json:"guest_sensor,omitempty"`
	GuestSensorReason string `json:"guest_sensor_reason,omitempty"`
	// DesktopPasswordSet is a macOS guest's answer to Init.DesktopPassword: true once Screen Sharing
	// holds it, false when it could not be set (or none was sent, or the run has no desktop), and
	// absent from a Linux guest or an agent that predates it. The helper's shim then fails to log in
	// and refuses each session with a log line.
	DesktopPasswordSet *bool `json:"desktop_password_set,omitempty"`
	// KeychainTrust is a macOS guest's answer to Init.RunCA: KeychainTrusted or KeychainNotTrusted,
	// with KeychainTrustReason one of the fixed reason codes. Both are absent when no RunCA was sent,
	// from a Linux guest, and from an agent that predates them.
	KeychainTrust       string `json:"keychain_trust,omitempty"`
	KeychainTrustReason string `json:"keychain_trust_reason,omitempty"`
	// Scrub is a macOS guest's boot scrub, run before the agent served anything this boot; absent
	// from a Linux guest, from an agent that predates it, and after an agent restart within a boot
	// (the scrub runs only before this boot's Init).
	Scrub *ScrubReport `json:"scrub,omitempty"`
}

// ScrubReport is what one scrub of a macOS guest did (MacScrub): POST /v1/scrub's answer at a
// graceful stop, and InitResult.Scrub at boot. It carries counts and public certificate digests,
// never a path's content. Its JSON is runner.KeptScrub's.
type ScrubReport struct {
	When    string         `json:"when"`    // ScrubAtStop or ScrubAtBoot
	Outcome string         `json:"outcome"` // ScrubDone or ScrubFailed
	Removed map[string]int `json:"removed,omitempty"`
	// CAs are the SHA-256 fingerprints of the recorded run CAs the scrub asked macOS to remove.
	CAs []string `json:"ca_sha256,omitempty"`
}

// ScrubReport.When and Outcome. ScrubFailed means something a run wrote may remain (a step's error, or
// a run CA macOS would not remove); the next scrub tries again.
const (
	ScrubAtStop = "stop"
	ScrubAtBoot = "boot"
	ScrubDone   = "done"
	ScrubFailed = "failed"
)

// AgentSignal is the body of POST /v1/agent/pause and /v1/agent/resume. Generation orders them
// (PauseFence): the agent answers 409 to one the fence drops and signals nothing. An empty body, from
// a runner that predates it, is generation 0.
type AgentSignal struct {
	Generation int64 `json:"generation,omitempty"`
}

// AgentSignalResult is their answer. FencedPause says the agent ordered the request by its
// generation: false for one with none, and an older agent answers {}.
type AgentSignalResult struct {
	FencedPause bool `json:"fenced_pause,omitempty"`
}

// ReasonStaleUnfencedResume opens the 409 body of a resume with no generation that the guest drops
// because one with a generation came first. Only a wardynd or runner that predates the generation sends
// such a resume; the body reaches it unchanged in the runner's error, which its resume's failure audit
// row keeps.
const ReasonStaleUnfencedResume = "stale_unfenced_resume"

// The sign-in store (#2972): a desktop's keychain and browser profiles, each a tmpfs the agent mounts
// over its path under AgentHome at Init, before any exec. The guest has no swap (Init refuses one), so
// what is kept there lives in the guest's memory and is gone when the guest shuts down.
const (
	// SignInsMemory: each path is a writable tmpfs.
	SignInsMemory = "memory"
	// SignInsNone: each path is an empty read-only tmpfs, so nothing signed in is kept there.
	SignInsNone = "none"
	// SignInsRunDisk: a macOS guest keeps its keychain and browser profiles on the run's own disk,
	// which goes with the run's clone. It is not secure erasure.
	SignInsRunDisk = "run_disk"
)

// SignInPaths are the sign-in store's paths under AgentHome: the Secret Service keyrings (GNOME
// Keyring, KWallet) and the Firefox, Chromium and Chrome profiles.
var SignInPaths = []string{
	".local/share/keyrings",
	".local/share/kwalletd",
	".mozilla",
	".config/mozilla",
	".config/chromium",
	".config/google-chrome",
}

// File is one managed file. AgentOwned files belong to the agent user; the rest to root.
type File struct {
	Path       string      `json:"path"`
	Mode       fs.FileMode `json:"mode"`
	AgentOwned bool        `json:"agent_owned,omitempty"`
	Content    []byte      `json:"content"`
}

// Mount is one virtiofs share: the QEMU device tag and where it is mounted.
type Mount struct {
	Tag      string `json:"tag"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// Disk is one disk drive of a macOS run: the guest's block device that is not the boot disk and is
// SizeBytes long (ID names it in errors), given a Mac OS Extended volume named Label when it holds none yet (its
// first attach), and mounted at Target.
type Disk struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Target    string `json:"target"`
	ReadOnly  bool   `json:"read_only,omitempty"`
	SizeBytes int64  `json:"size_bytes"`
}

// ExecRequest is the first frame of POST /v1/exec. Detach starts a process that outlives the
// connection (the harness): the answer is one FrameStarted, and its output goes to the guest's
// output file. Otherwise the session is attached: stdin and resizes go up, stdout, stderr and the
// exit code come down. TTY gives the process a pseudo-terminal (stderr then arrives as stdout).
type ExecRequest struct {
	Argv   []string `json:"argv"`
	Env    []string `json:"env,omitempty"`
	TTY    bool     `json:"tty,omitempty"`
	Cols   uint16   `json:"cols,omitempty"`
	Rows   uint16   `json:"rows,omitempty"`
	Detach bool     `json:"detach,omitempty"`
}

// ExecState is a detached exec's state. ExitCode is set once it has exited.
type ExecState struct {
	ID       string `json:"id"`
	Running  bool   `json:"running"`
	ExitCode *int   `json:"exit_code,omitempty"`
}

// Frame types. A frame is one type byte, a 4-byte big-endian length and the payload.
const (
	FrameSpec       byte = 0x00 // up: ExecRequest JSON, always first
	FrameStdin      byte = 0x01 // up
	FrameStdinClose byte = 0x02 // up: no payload
	FrameResize     byte = 0x03 // up: cols, rows as two big-endian uint16
	FrameStdout     byte = 0x11 // down
	FrameStderr     byte = 0x12 // down
	FrameExit       byte = 0x13 // down: exit code as a big-endian int32; the last frame
	FrameError      byte = 0x14 // down: a message; the last frame
	FrameStarted    byte = 0x15 // down: a detached exec's id; the only frame
)

// MaxFrame bounds a frame's payload, so neither side allocates what the other names.
const MaxFrame = 64 << 10

// ErrFrameTooLarge is a frame whose length is over MaxFrame.
var ErrFrameTooLarge = errors.New("guestagent: frame over the size limit")

// WriteFrame writes one frame.
func WriteFrame(w io.Writer, typ byte, payload []byte) error {
	if len(payload) > MaxFrame {
		return ErrFrameTooLarge
	}
	var hdr [5]byte
	hdr[0] = typ
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

// ReadFrame reads one frame. io.EOF comes back only at a frame boundary, before the first header byte;
// a frame cut short anywhere after that, a header with no payload behind it included, is io.ErrUnexpectedEOF.
func ReadFrame(r io.Reader) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return 0, nil, fmt.Errorf("guestagent: truncated frame header: %w", err)
		}
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:])
	if n > MaxFrame {
		return 0, nil, ErrFrameTooLarge
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		if errors.Is(err, io.EOF) { // ReadFull says EOF when it read nothing; the header already made this a frame
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, fmt.Errorf("guestagent: truncated frame: %w", err)
	}
	return hdr[0], payload, nil
}

// int32Payload and uint16Pair are the fixed-size payloads.
func int32Payload(v int) []byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], uint32(int32(v)))
	return b[:]
}

func readInt32(p []byte) (int, error) {
	if len(p) != 4 {
		return 0, fmt.Errorf("guestagent: exit frame of %d bytes", len(p))
	}
	return int(int32(binary.BigEndian.Uint32(p))), nil
}

func uint16Pair(a, b uint16) []byte {
	var p [4]byte
	binary.BigEndian.PutUint16(p[:2], a)
	binary.BigEndian.PutUint16(p[2:], b)
	return p[:]
}

func readUint16Pair(p []byte) (uint16, uint16, error) {
	if len(p) != 4 {
		return 0, 0, fmt.Errorf("guestagent: resize frame of %d bytes", len(p))
	}
	return binary.BigEndian.Uint16(p[:2]), binary.BigEndian.Uint16(p[2:]), nil
}
