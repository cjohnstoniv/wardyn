// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/federation"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// runnerConfigName is the file's name under <UserConfigDir>/wardyn.
const runnerConfigName = "runnerd.json"

// maxRunnerConfigBytes bounds the file: it holds a dozen short settings.
const maxRunnerConfigBytes = 64 << 10

// runnerFile is runnerd.json, the one place a runner's settings have a name and a default. It never holds
// a credential (checkRunnerFile refuses a proxy URL that carries one), so it is mode 0600 for tidiness,
// not secrecy.
type runnerFile struct {
	OrgURL   string `json:"org_url,omitempty"`
	StateDir string `json:"state_dir,omitempty"`
	// DockerHost is the engine socket; empty follows the docker CLI's context, as serve always has.
	DockerHost string `json:"docker_host,omitempty"`
	// ProxyImage pins the proxy image: serve never replaces it with the organisation's answer.
	ProxyImage string `json:"proxy_image,omitempty"`
	// ProxyImageMirror is a repository (no tag) that holds a copy of the proxy image; serve takes the tag
	// the organisation names and pulls it from here.
	ProxyImageMirror string `json:"proxy_image_mirror,omitempty"`
	RelayListen      string `json:"relay_listen,omitempty"`
	RelayHostTarget  string `json:"relay_host_target,omitempty"`
	InternalNetwork  string `json:"internal_network,omitempty"`
	TrustedCAFile    string `json:"trusted_ca_file,omitempty"`
	// OrgCAFile holds extra roots for the runner's own connection to the organisation, and for nothing else.
	OrgCAFile string `json:"org_ca_file,omitempty"`
	// UpstreamProxy is the proxy every run's egress chains through; RunnerProxy is the one runnerd's own
	// connection to the organisation uses (its environment twin is HTTPS_PROXY).
	UpstreamProxy string `json:"upstream_proxy,omitempty"`
	RunnerProxy   string `json:"runner_proxy,omitempty"`
	// RunnerNoProxy is the NO_PROXY list that goes with RunnerProxy.
	RunnerNoProxy  string `json:"runner_no_proxy,omitempty"`
	RecordingStore string `json:"recording_store,omitempty"`
	// LocalModelPort lists the ports, comma-separated, a laptop local model server may be relayed on
	// (#2957); none when unset, so no run on this computer uses its model server until the person allows one.
	LocalModelPort string `json:"local_model_port,omitempty"`
	// MacOSVM turns macOS VM sandboxes on ("1") on a Mac; off when unset.
	MacOSVM string `json:"macos_vm,omitempty"`
	// MacOSVMBaseFile is the install list prepare and every tools update install into the macOS base as
	// admin (macvm.BaseList); none when unset.
	MacOSVMBaseFile string `json:"macos_vm_base_file,omitempty"`
	// MacOSVMImageURL is an HTTPS mirror of Apple's restore image, and MacOSVMImageHash the SHA-256 its image
	// must have: `macos-vm prepare` downloads from the mirror instead of Apple, and never falls back to Apple.
	MacOSVMImageURL  string `json:"macos_vm_image_url,omitempty"`
	MacOSVMImageHash string `json:"macos_vm_image_sha256,omitempty"`
	// MacOSVMBasesDir is the Mac's other macOS bases: a directory of <name>.json install lists, one per base,
	// each derived from Standard (macvm.LoadBaseVariants); none when unset.
	MacOSVMBasesDir string `json:"macos_vm_bases_dir,omitempty"`
	// MacOSVMKeptDiskLimit is the disk, in whole GB as a string, this Mac's kept machines may take in all,
	// each counted at its worst case; "0" keeps none, and unset is 110 (parseKeptDiskLimit).
	MacOSVMKeptDiskLimit string `json:"macos_vm_kept_disk_limit_gb,omitempty"`
	// MacOSVMInspectionCA turns this Mac's inspection CA on ("1"): the base's install list gains it, and once
	// a base trusts it, it re-issues each macOS VM run's proxy CA. Off when unset, and off deletes it.
	MacOSVMInspectionCA string `json:"macos_vm_inspection_ca,omitempty"`
	// DriveRoot lists the folders a drive bound to this runner may mount from, with everything under each:
	// a JSON array of absolute, cleaned folder paths (parseDriveRoots). None when unset, so no drive mounts here.
	DriveRoot []string `json:"drive_root,omitempty"`
	// Substrate is where runs execute: docker, k8s or folders (serve's --substrate, which outranks it). None
	// when unset, which is docker, so `wardyn-runnerd doctor` judges the settings against the substrate serve uses.
	Substrate string `json:"substrate,omitempty"`
}

// Where each setting is read from, in the order serve consults them. A managed preference outranks the
// environment, as it did before this file existed: a device administrator's profile is not something a
// user's environment variable can replace.
const (
	sourceFlag    = "flag"
	sourceManaged = "managed preference"
	sourceEnv     = "environment"
	sourceFile    = "file"
	sourceDefault = "default"
)

// lockSettingKey is the managed preference that makes the managed profile outrank a flag or environment
// variable for the security settings (the fields marked locked). It has no flag, no environment variable and
// no runnerd.json field: only the profile an administrator pushes can set it.
const lockSettingKey = "lock_security_settings"

// runnerField names one setting everywhere it can come from. The zero flag, env or managed is "none". locked
// marks a security setting the managed profile pins when it sets lockSettingKey. A list setting has fileList
// and no file: its flag is repeatable, its managed preference an array of strings, its environment variable
// a list separated by os.PathListSeparator, and its runnerd.json field a JSON array.
type runnerField struct {
	name     string
	flag     string
	env      []string
	managed  string
	def      string
	locked   bool
	file     func(*runnerFile) *string
	fileList func(*runnerFile) *[]string
}

var runnerFields = []runnerField{
	{name: "org_url", flag: "org", managed: "OrgURL", locked: true, file: func(f *runnerFile) *string { return &f.OrgURL }},
	{name: "state_dir", flag: "state-dir", file: func(f *runnerFile) *string { return &f.StateDir }},
	{name: "docker_host", env: []string{"DOCKER_HOST"}, managed: "DockerHost", file: func(f *runnerFile) *string { return &f.DockerHost }},
	{name: "proxy_image", flag: "proxy-image", env: []string{"WARDYN_PROXY_IMAGE"}, managed: "ProxyImage", locked: true, file: func(f *runnerFile) *string { return &f.ProxyImage }},
	{name: "proxy_image_mirror", file: func(f *runnerFile) *string { return &f.ProxyImageMirror }},
	{name: "relay_listen", flag: "relay-listen", env: []string{"WARDYN_RELAY_LISTEN"}, managed: "RelayListen", file: func(f *runnerFile) *string { return &f.RelayListen }},
	{name: "relay_host_target", flag: "relay-host-target", env: []string{"WARDYN_RELAY_HOST_TARGET"}, managed: "RelayHostTarget", file: func(f *runnerFile) *string { return &f.RelayHostTarget }},
	{name: "internal_network", flag: "internal-network", env: []string{"WARDYN_INTERNAL_NETWORK"}, managed: "InternalNetwork", def: "wardyn-internal", file: func(f *runnerFile) *string { return &f.InternalNetwork }},
	{name: "trusted_ca_file", flag: "trusted-ca-file", env: []string{"WARDYN_TRUSTED_CA_FILE"}, managed: "TrustedCAFile", locked: true, file: func(f *runnerFile) *string { return &f.TrustedCAFile }},
	{name: "org_ca_file", flag: "org-ca-file", env: []string{"WARDYN_ORG_CA_FILE"}, managed: "OrgCAFile", locked: true, file: func(f *runnerFile) *string { return &f.OrgCAFile }},
	{name: "upstream_proxy", flag: "upstream-proxy", env: []string{"WARDYN_UPSTREAM_PROXY"}, file: func(f *runnerFile) *string { return &f.UpstreamProxy }},
	{name: "runner_proxy", env: []string{"HTTPS_PROXY", "https_proxy"}, file: func(f *runnerFile) *string { return &f.RunnerProxy }},
	{name: "runner_no_proxy", env: []string{"NO_PROXY", "no_proxy"}, file: func(f *runnerFile) *string { return &f.RunnerNoProxy }},
	{name: "recording_store", flag: "recording-store", env: []string{"WARDYN_RECORDING_STORE"}, managed: "RecordingStore", def: "pg", locked: true, file: func(f *runnerFile) *string { return &f.RecordingStore }},
	{name: "local_model_port", flag: "local-model-port", env: []string{"WARDYN_LOCAL_MODEL_PORT"}, managed: "LocalModelPort", file: func(f *runnerFile) *string { return &f.LocalModelPort }},
	{name: "macos_vm", env: []string{"WARDYN_RUNNER_MACOS_VM"}, managed: "MacOSVM", file: func(f *runnerFile) *string { return &f.MacOSVM }},
	// No flag or environment variable sets it, so a managed MacOSVMBaseFile is the value whatever the lock.
	{name: "macos_vm_base_file", managed: "MacOSVMBaseFile", file: func(f *runnerFile) *string { return &f.MacOSVMBaseFile }},
	{name: "macos_vm_image_url", flag: "ipsw-url", managed: "MacOSVMImageURL", file: func(f *runnerFile) *string { return &f.MacOSVMImageURL }},
	{name: "macos_vm_image_sha256", flag: "sha256", managed: "MacOSVMImageHash", file: func(f *runnerFile) *string { return &f.MacOSVMImageHash }},
	// No flag or environment variable sets it, as macos_vm_base_file.
	{name: "macos_vm_bases_dir", managed: "MacOSVMBasesDir", file: func(f *runnerFile) *string { return &f.MacOSVMBasesDir }},
	// No flag or environment variable sets it, as macos_vm_base_file. "0" is a value (off), not unset.
	{name: macOSVMKeptDiskLimitKey, managed: "MacOSVMKeptDiskLimit", file: func(f *runnerFile) *string { return &f.MacOSVMKeptDiskLimit }},
	// No flag or environment variable sets it, as macos_vm_base_file.
	{name: "macos_vm_inspection_ca", managed: "MacOSVMInspectionCA", file: func(f *runnerFile) *string { return &f.MacOSVMInspectionCA }},
	{name: "drive_root", flag: "drive-root", env: []string{"WARDYN_DRIVE_ROOT"}, managed: "DriveRoot", locked: true, fileList: func(f *runnerFile) *[]string { return &f.DriveRoot }},
	{name: "substrate", flag: "substrate", def: "docker", file: func(f *runnerFile) *string { return &f.Substrate }},
}

// profileOnlyKeys are the managed preferences no serve setting stands for: the posture a Mac's MDM attests
// (read by internal/runner/posture), register's limit flags (registerLimits.applyManaged, which names the
// flag). They have no environment variable and no runnerd.json field.
var profileOnlyKeys = []struct{ managed, flag string }{
	{managed: "MDMManaged"}, {managed: "DiskEncrypted"},
	{managed: "MaxRuns", flag: "max-runs"}, {managed: "TotalCPU", flag: "total-cpu"}, {managed: "TotalMemoryGB", flag: "total-memory"},
	{managed: "PerRunCPU", flag: "per-run-cpu"}, {managed: "PerRunMemoryGB", flag: "per-run-memory"},
}

// The disk this Mac's kept machines may take, in all (runner setting macos_vm_kept_disk_limit_gb): each
// machine counts at its worst case, so the default holds two of them. Zero keeps no machines on this Mac.
const (
	macOSVMKeptDiskLimitKey       = "macos_vm_kept_disk_limit_gb"
	macOSVMKeptDiskLimitDefaultGB = 110
	// macOSVMKeptDiskLimitMaxGB keeps the byte count far from overflow; no Mac has a petabyte.
	macOSVMKeptDiskLimitMaxGB = 1 << 20
)

// parseKeptDiskLimit is the setting's value as bytes: unset is the default, 0 is off, and anything but a
// whole number of GB from 0 up is refused, naming the setting.
func parseKeptDiskLimit(v string) (int64, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return macOSVMKeptDiskLimitDefaultGB << 30, nil
	}
	gb, err := strconv.ParseInt(v, 10, 64)
	if err != nil || gb < 0 || gb > macOSVMKeptDiskLimitMaxGB {
		return 0, fmt.Errorf("%s: %q is not a whole number of GB from 0 to %d", macOSVMKeptDiskLimitKey, v, macOSVMKeptDiskLimitMaxGB)
	}
	return gb << 30, nil
}

// macOSVMSettings are the runner settings the macOS VM handle takes from the config serve (or a macos-vm
// command) resolved, so the file that command was given is the one that counts and no default file is read
// again behind it. "" is unset.
type macOSVMSettings struct {
	// keptLimit is macos_vm_kept_disk_limit_gb, baseFile macos_vm_base_file and basesDir macos_vm_bases_dir.
	keptLimit, baseFile, basesDir string
	// inspectionCA is macos_vm_inspection_ca, nil when the caller resolved no settings (setup's prepare), which
	// then neither opens nor removes the CA. driveRoots is drive_root: the CA is not used under one.
	inspectionCA *bool
	driveRoots   []string
	// inspectionCAUnknown is set when the value is neither on nor off. inspectionCA is then false, but the CA is
	// removed only where a drive root is over it: with none, the key is kept (openInspectionCA).
	inspectionCAUnknown *unknownCA
}

// unknownCA is a macos_vm_inspection_ca value macOSVMKnown refuses, and the source that gave it.
type unknownCA struct{ value, source string }

// macOSVMSettings is c's macOS VM settings.
func (c runnerConfig) macOSVMSettings() macOSVMSettings {
	ca := c.field("macos_vm_inspection_ca")
	set := macOSVMSettings{keptLimit: c.get(macOSVMKeptDiskLimitKey), baseFile: c.get("macos_vm_base_file"), basesDir: c.get("macos_vm_bases_dir"),
		driveRoots: c.field("drive_root").List}
	on := macOSVMOn(ca.Value)
	set.inspectionCA = &on
	if !macOSVMKnown(ca.Value) {
		set.inspectionCAUnknown = &unknownCA{value: ca.Value, source: ca.Source}
	}
	return set
}

// macOSVMKnown is whether v is a spelling of on or off: empty (unset, so off), 0, 1, true, false, on, off, yes or no.
func macOSVMKnown(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "0", "1", "true", "false", "on", "off", "yes", "no":
		return true
	}
	return false
}

// macOSVMOn reads the macos_vm setting.
func macOSVMOn(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "on", "yes":
		return true
	}
	return false
}

// parseLocalModelPorts reads local_model_port: comma-separated ports, each 1 to 65535. Empty allows none.
func parseLocalModelPorts(s string) ([]uint16, error) {
	var out []uint16
	for p := range strings.SplitSeq(s, ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		n, err := strconv.ParseUint(p, 10, 16)
		if err != nil || n == 0 {
			return nil, fmt.Errorf("local_model_port: %q is not a port", p)
		}
		if !slices.Contains(out, uint16(n)) {
			out = append(out, uint16(n))
		}
	}
	return out, nil
}

// parseDriveRoots checks --drive-root, and the other sources of drive_root: each an absolute, cleaned folder. The docker driver binds a drive
// only strictly below one of them, after resolving symlinks (runner.UserDriveMountSourceCheck).
func parseDriveRoots(raw []string) ([]string, error) { return parseDriveRootsFrom(raw, "--drive-root") }

// parseDriveRootsFrom is parseDriveRoots for a value from source, which the refusal names: --drive-root, or
// the managed preference, environment variable or runnerd.json field that gave it.
func parseDriveRootsFrom(raw []string, source string) ([]string, error) {
	for _, r := range raw {
		if !filepath.IsAbs(r) || filepath.Clean(r) != r || r == "/" {
			return nil, fmt.Errorf("%s %q: give an absolute, cleaned folder below /", source, r)
		}
	}
	return raw, nil
}

// resolvedField is one setting's effective value and where it came from, for serve and for any command
// that has to name the field to change.
type resolvedField struct {
	Name, Value string
	// Source reads "flag --org", "managed preference OrgURL", "environment DOCKER_HOST", "file <path>" or "default".
	Source string
	// List is a list setting's values (Value joins them with os.PathListSeparator), and Err a source that
	// could not be read as a list; serve refuses it (checkDriveRoots).
	List []string
	Err  error
}

type runnerConfig []resolvedField

// get is the effective value of a field, "" when it is unset.
func (c runnerConfig) get(name string) string { return c.field(name).Value }

func (c runnerConfig) field(name string) resolvedField {
	i := slices.IndexFunc(c, func(f resolvedField) bool { return f.Name == name })
	if i < 0 {
		return resolvedField{Name: name, Source: sourceDefault}
	}
	return c[i]
}

// runnerInputs is everything resolution reads, so a test runs it without a process environment.
type runnerInputs struct {
	// flag is the command-line value of a flag the person gave, if they gave it.
	flag func(name string) (string, bool)
	// flagList is flag for a repeatable flag: its values, if the person gave it; nil means none.
	flagList func(name string) ([]string, bool)
	getenv   func(string) string
	managed  func(key string) string
	file     runnerFile
	filePath string
	// lockRead reads lockSettingKey and reports a profile that is there but unreadable; nil reads the key
	// through managed.
	lockRead func() (string, error)
	// locked is set by resolveRunnerConfig from the managed profile's lockSettingKey, never by a caller.
	locked bool
}

// securityLocked is whether the managed profile sets lockSettingKey. A value that is neither true nor false,
// or a profile that cannot be read, reads as locked, with an error, so neither a typo nor a damaged profile
// silently leaves the settings open.
func securityLocked(in runnerInputs) (bool, error) {
	var v string
	switch {
	case in.lockRead != nil:
		var err error
		if v, err = in.lockRead(); err != nil {
			return true, fmt.Errorf("managed preference %s could not be read, so start is refused: %w", lockSettingKey, err)
		}
	case in.managed != nil:
		v = in.managed(lockSettingKey)
	}
	switch strings.ToLower(v) {
	case "", "false", "0":
		return false, nil
	case "true", "1":
		return true, nil
	default:
		return true, fmt.Errorf("managed preference %s must be true or false", lockSettingKey)
	}
}

// managedLockRead is lockRead for the real profile.
func managedLockRead() (string, error) { return managedPrefErr(lockSettingKey) }

// checkSecurityLock refuses a flag or environment variable that disagrees with a managed security setting
// while the profile sets lockSettingKey. A setting the profile leaves empty is not locked, and a value is
// never repeated in the error.
func checkSecurityLock(in runnerInputs) error {
	if locked, err := securityLocked(in); err != nil || !locked {
		return err
	}
	for _, f := range runnerFields {
		if f.fileList != nil {
			if err := f.listLockRefusal(in); err != nil {
				return err
			}
			continue
		}
		want := ""
		if f.locked && f.managed != "" {
			want = in.managed(f.managed)
		}
		if want == "" {
			continue
		}
		refuse := func(how string) error { return lockRefusal(how, f.managed) }
		if f.flag != "" && in.flag != nil {
			if v, ok := in.flag(f.flag); ok && strings.TrimSpace(v) != "" && strings.TrimSpace(v) != want {
				return refuse("--" + f.flag)
			}
		}
		for _, name := range f.env {
			if v := strings.TrimSpace(in.getenv(name)); v != "" && v != want {
				return refuse("environment variable " + name)
			}
		}
	}
	return nil
}

// lockRefusal refuses how, a flag or environment variable, for disagreeing with the locked managed preference
// managed.
func lockRefusal(how, managed string) error {
	return fmt.Errorf("%s disagrees with the managed preference %s, and the managed profile sets %s: remove it, or ask your administrator to change the profile", how, managed, lockSettingKey)
}

// listLockRefusal is checkSecurityLock for a locked list setting: a given flag or environment variable that
// is not the managed list is refused. A managed list that is empty or not an array locks nothing here; the
// resolve reports a bad one.
func (f runnerField) listLockRefusal(in runnerInputs) error {
	want, ok := f.managedList(in)
	if !f.locked || !ok || len(want) == 0 {
		return nil
	}
	if f.flag != "" && in.flagList != nil {
		if v, given := in.flagList(f.flag); given && len(v) > 0 && !slices.Equal(v, want) {
			return lockRefusal("--"+f.flag, f.managed)
		}
	}
	for _, name := range f.env {
		if v := strings.TrimSpace(in.getenv(name)); v != "" && !slices.Equal(filepath.SplitList(v), want) {
			return lockRefusal("environment variable "+name, f.managed)
		}
	}
	return nil
}

// managedList is the list setting's managed preference, ok false when there is none or it is not an array.
func (f runnerField) managedList(in runnerInputs) ([]string, bool) {
	if f.managed == "" || in.managed == nil {
		return nil, false
	}
	raw := in.managed(f.managed)
	if raw == "" {
		return nil, false
	}
	var v []string
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return nil, false
	}
	return v, true
}

// resolveRunnerConfig applies flag > managed preference > environment > file > default to every field. While
// the managed profile sets lockSettingKey, a security field's managed value outranks the flag too.
func resolveRunnerConfig(in runnerInputs) runnerConfig {
	in.locked, _ = securityLocked(in)
	out := make(runnerConfig, 0, len(runnerFields))
	for _, f := range runnerFields {
		out = append(out, f.resolve(in))
	}
	return out
}

func (f runnerField) resolve(in runnerInputs) resolvedField {
	if f.fileList != nil {
		return f.resolveList(in)
	}
	got := func(value, source string) resolvedField {
		return resolvedField{Name: f.name, Value: value, Source: source}
	}
	if in.locked && f.locked && f.managed != "" {
		if v := in.managed(f.managed); v != "" {
			return got(v, sourceManaged+" "+f.managed+" (locked)")
		}
	}
	if f.flag != "" && in.flag != nil {
		if v, ok := in.flag(f.flag); ok && strings.TrimSpace(v) != "" {
			return got(strings.TrimSpace(v), sourceFlag+" --"+f.flag)
		}
	}
	if f.managed != "" && in.managed != nil {
		if v := in.managed(f.managed); v != "" {
			return got(v, sourceManaged+" "+f.managed)
		}
	}
	for _, name := range f.env {
		if v := strings.TrimSpace(in.getenv(name)); v != "" {
			return got(v, sourceEnv+" "+name)
		}
	}
	file := in.file
	if v := *f.file(&file); v != "" {
		return got(v, sourceFile+" "+in.filePath)
	}
	return got(f.def, sourceDefault)
}

// resolveList is resolve for a list setting, in the same order: flag > managed preference > environment > file.
func (f runnerField) resolveList(in runnerInputs) resolvedField {
	got := func(list []string, source string) resolvedField {
		return resolvedField{Name: f.name, Value: strings.Join(list, string(os.PathListSeparator)), List: list, Source: source}
	}
	var managed []string
	malformed := false
	if f.managed != "" && in.managed != nil {
		if raw := in.managed(f.managed); raw != "" {
			malformed = json.Unmarshal([]byte(raw), &managed) != nil
		}
	}
	refuse := func() resolvedField {
		bad := got(nil, sourceManaged+" "+f.managed)
		bad.Err = fmt.Errorf("managed preference %s: must be an array of folders", f.managed)
		return bad
	}
	// Under the lock a malformed managed list is refused before a flag can stand in for it.
	if in.locked && f.locked {
		if malformed {
			return refuse()
		}
		if len(managed) > 0 {
			return got(managed, sourceManaged+" "+f.managed+" (locked)")
		}
	}
	if f.flag != "" && in.flagList != nil {
		if v, ok := in.flagList(f.flag); ok && len(v) > 0 {
			return got(v, sourceFlag+" --"+f.flag)
		}
	}
	if malformed {
		return refuse()
	}
	if len(managed) > 0 {
		return got(managed, sourceManaged+" "+f.managed)
	}
	for _, name := range f.env {
		if v := strings.TrimSpace(in.getenv(name)); v != "" {
			return got(filepath.SplitList(v), sourceEnv+" "+name)
		}
	}
	file := in.file
	if v := *f.fileList(&file); len(v) > 0 {
		return got(v, sourceFile+" "+in.filePath)
	}
	return got(nil, sourceDefault)
}

// checkDriveRoots refuses the effective drive_root when its source could not be read, holds a folder
// parseDriveRoots refuses, or is not the flag while the substrate is not docker (checkSubstrateFlags refuses the
// flag), naming the source.
func (c runnerConfig) checkDriveRoots(substrate string) error {
	f := c.field("drive_root")
	if f.Err != nil {
		return f.Err
	}
	label, isFlag := "--drive-root", strings.HasPrefix(f.Source, sourceFlag)
	if !isFlag {
		label = "drive_root (" + f.Source + ")"
	}
	if _, err := parseDriveRootsFrom(f.List, label); err != nil {
		return err
	}
	if substrate != "docker" && len(f.List) > 0 && !isFlag {
		return fmt.Errorf("%s applies only to --substrate=docker", label)
	}
	return nil
}

// defaultRunnerConfigPath is <UserConfigDir>/wardyn/runnerd.json, the file serve reads when --config is not given.
func defaultRunnerConfigPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "wardyn", runnerConfigName), nil
}

// loadRunnerFile reads and validates runnerd.json. A missing file is the empty one, unless the person named
// it (explicit): then it is an error. Every refusal names the file and the field.
func loadRunnerFile(path string, explicit bool) (runnerFile, error) {
	var f runnerFile
	fh, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) && !explicit {
		return f, nil
	}
	if err != nil {
		return f, fmt.Errorf("runner config %s: %w", path, err)
	}
	defer fh.Close()
	raw, err := io.ReadAll(io.LimitReader(fh, maxRunnerConfigBytes+1))
	if err != nil {
		return f, fmt.Errorf("runner config %s: %w", path, err)
	}
	if len(raw) > maxRunnerConfigBytes {
		return f, fmt.Errorf("runner config %s: larger than %d KiB", path, maxRunnerConfigBytes>>10)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return runnerFile{}, fmt.Errorf("runner config %s: %w", path, err)
	}
	if dec.More() {
		return runnerFile{}, fmt.Errorf("runner config %s: more than one JSON value", path)
	}
	if err := checkRunnerFile(f); err != nil {
		return runnerFile{}, fmt.Errorf("runner config %s: %w", path, err)
	}
	return f, nil
}

// checkRunnerFile is the field-by-field check serve runs at startup and setup runs before it writes.
func checkRunnerFile(f runnerFile) error {
	if f.OrgURL != "" {
		if err := federation.CheckOrgURL(f.OrgURL); err != nil {
			return fmt.Errorf("org_url: %w", err)
		}
	}
	for _, p := range []struct{ name, v string }{{"state_dir", f.StateDir}, {"trusted_ca_file", f.TrustedCAFile}, {"org_ca_file", f.OrgCAFile}} {
		if p.v != "" && !filepath.IsAbs(p.v) {
			return fmt.Errorf("%s: must be an absolute path", p.name)
		}
	}
	for _, p := range []struct{ name, v string }{{"proxy_image", f.ProxyImage}, {"proxy_image_mirror", f.ProxyImageMirror}} {
		if p.v != "" && !types.SafeImageRef(p.v) {
			return fmt.Errorf("%s: not a usable image reference", p.name)
		}
	}
	if m := f.ProxyImageMirror; m != "" && strings.ContainsAny(path.Base(m), ":@") {
		return errors.New("proxy_image_mirror: a repository without a tag or digest, such as registry.example/wardyn-proxy; the tag follows the organisation")
	}
	if _, err := parseKeptDiskLimit(f.MacOSVMKeptDiskLimit); err != nil {
		return err
	}
	if !macOSVMKnown(f.MacOSVMInspectionCA) {
		return fmt.Errorf("macos_vm_inspection_ca: %q is not 1, 0, true, false, on, off, yes or no", strings.TrimSpace(f.MacOSVMInspectionCA))
	}
	if _, err := parseRelayWant(f.RelayListen, f.RelayHostTarget); err != nil {
		return fmt.Errorf("relay_listen / relay_host_target: %w", err)
	}
	if f.InternalNetwork != "" && !safeSetting.MatchString(f.InternalNetwork) {
		return errors.New("internal_network: unsupported characters")
	}
	if f.RecordingStore != "" && !slices.Contains([]string{"pg", "fs", "off"}, f.RecordingStore) {
		return errors.New("recording_store: must be pg, fs or off")
	}
	if _, err := parseLocalModelPorts(f.LocalModelPort); err != nil {
		return err
	}
	if _, err := parseDriveRootsFrom(f.DriveRoot, "drive_root"); err != nil {
		return err
	}
	if f.Substrate != "" && !slices.Contains([]string{"docker", "k8s", "folders"}, f.Substrate) {
		return errors.New("substrate: must be docker, k8s or folders")
	}
	if err := checkMacOSVMImage(f.MacOSVMImageURL, f.MacOSVMImageHash); err != nil {
		return err
	}
	if err := refuseProxyCredential("upstream_proxy", f.UpstreamProxy, "WARDYN_UPSTREAM_PROXY"); err != nil {
		return err
	}
	if err := refuseProxyCredential("runner_proxy", f.RunnerProxy, "HTTPS_PROXY", "http", "https", "socks5", "socks5h"); err != nil {
		return err
	}
	if err := proxy.ValidUpstreamProxyURL(f.UpstreamProxy); err != nil {
		return fmt.Errorf("upstream_proxy: %w", err)
	}
	return nil
}

// macOSVMImageSHA256 is a SHA-256 as hex digits.
var macOSVMImageSHA256 = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

// checkMacOSVMImage is the file's macos_vm_image_url (an https URL with no user name or password) and
// macos_vm_image_sha256 (64 hex digits): both or neither.
func checkMacOSVMImage(imageURL, sha string) error {
	if imageURL == "" && sha == "" {
		return nil
	}
	if u, err := url.Parse(imageURL); err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return errors.New("macos_vm_image_url: an https URL without a user name or password")
	}
	if !macOSVMImageSHA256.MatchString(sha) {
		return errors.New("macos_vm_image_sha256: 64 hex digits, with macos_vm_image_url")
	}
	return nil
}

// refuseProxyCredential keeps a credential out of the file. The value is never repeated in the error. A value
// without a scheme is read the way Go's proxy-from-environment reads it, as http://<value>, so a scheme-less
// "user:pass@host:port" is refused as the credential it is; scheme, when the field limits it, is checked
// after that.
func refuseProxyCredential(field, raw, envName string, schemes ...string) error {
	if raw == "" {
		return nil
	}
	// Go's proxy-from-environment parses the value and, when that fails or leaves no scheme or host, reads it
	// again as http://<value>. Do the same, so a credential cannot hide as a "scheme".
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		u, err = url.Parse("http://" + raw)
	}
	if err != nil {
		return fmt.Errorf("%s: not a URL (the value is not repeated here: it may hold a credential)", field)
	}
	// The text is checked as well as the parse: a value the re-parse cannot split (a bad port, a space, an
	// unclosed bracket) still holds its credential, and setup refuses by the same rule.
	if atAfterAuthority(raw) {
		return fmt.Errorf("%s: %s; a URL with a password goes in %s in the service's environment, never in this file", field, atAfterAuthorityMsg, envName)
	}
	if _, had := stripUserinfo(raw); had || u.User != nil {
		return fmt.Errorf("%s: carries a user name or password, and this file never holds a credential: remove it here and set %s in the service's environment instead "+
			"(a systemd drop-in EnvironmentFile on Linux; see docs/runner-registration.md#a-runner-behind-a-corporate-proxy)", field, envName)
	}
	if len(schemes) > 0 && !slices.Contains(schemes, strings.ToLower(u.Scheme)) {
		return fmt.Errorf("%s: the scheme is not one of %s", field, strings.Join(schemes, ", "))
	}
	return nil
}

// mirrorProxyImage is image pulled from the mirror repository instead, with the tag or digest it already
// has; an image with neither is returned unchanged, since there is nothing for the mirror to follow.
func mirrorProxyImage(mirror, image string) string {
	if mirror == "" {
		return image
	}
	ref, digest, hasDigest := strings.Cut(image, "@")
	tag := ""
	if i := strings.LastIndex(ref, ":"); i >= 0 && !strings.Contains(ref[i:], "/") {
		tag = ref[i+1:]
	}
	if tag == "" && !hasDigest {
		return image
	}
	out := mirror
	if tag != "" {
		out += ":" + tag
	}
	if hasDigest {
		out += "@" + digest
	}
	return out
}

// mirroredProxyImageHook has an unpinned runner pull the image the organisation names from the mirror.
func mirroredProxyImageHook(mirror string, pinned bool, follow func(string)) func(string) {
	if pinned {
		return follow
	}
	return func(answered string) { follow(mirrorProxyImage(mirror, answered)) }
}

// effectiveRunnerConfig is the whole resolution for a command that is not serve (a doctor naming the field to
// change): the file at path ("" is the default one), the process environment and the managed preferences.
// flag reports a flag the person gave; nil means none.
func effectiveRunnerConfig(path string, flag func(string) (string, bool)) (runnerConfig, error) {
	return effectiveRunnerConfigWith(path, flag, nil)
}

// effectiveRunnerConfigWith is effectiveRunnerConfig that also reads a repeatable flag (flagList).
func effectiveRunnerConfigWith(path string, flag func(string) (string, bool), flagList func(string) ([]string, bool)) (runnerConfig, error) {
	explicit := path != ""
	var err error
	if path, err = cmpOrDefaultPath(path); err != nil {
		return nil, err
	}
	file, err := loadRunnerFile(path, explicit)
	if err != nil {
		return nil, err
	}
	in := runnerInputs{flag: flag, flagList: flagList, getenv: os.Getenv, managed: managedPref, lockRead: managedLockRead, file: file, filePath: path}
	if err := checkSecurityLock(in); err != nil {
		return nil, err
	}
	return resolveRunnerConfig(in), nil
}

func cmpOrDefaultPath(p string) (string, error) {
	if p != "" {
		return p, nil
	}
	return defaultRunnerConfigPath()
}

// writeRunnerFile writes runnerd.json atomically at mode 0600 after checking it, so a refused value never
// reaches the disk.
func writeRunnerFile(path string, f runnerFile) error {
	if err := checkRunnerFile(f); err != nil {
		return fmt.Errorf("runner config %s: %w", path, err)
	}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return writeAtomic(path, 0o600, func(w io.Writer) error { _, err := w.Write(append(raw, '\n')); return err })
}
