// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package guestagent

import "io/fs"

// The macOS guest agent's install, shared by the agent's own -plist default
// and the helper's stage 1, which installs it (MAC-VM §3.4 step 7a).
const (
	// MacAgentLabel is the agent's LaunchDaemon label.
	MacAgentLabel = "com.wardyn.guest-agent"
	// MacAgentPlistPath is the agent's LaunchDaemon plist.
	MacAgentPlistPath = "/Library/LaunchDaemons/" + MacAgentLabel + ".plist"
	// MacAgentBinaryPath is where stage 1 installs the agent's binary.
	MacAgentBinaryPath = "/usr/local/libexec/wardyn-guest-agent"
	// MacAgentRunPath is the run launcher every sandbox has (deploy/images/README.md): in a macOS guest,
	// the agent's own binary, which stage 2 pushes here and which runs AgentRunMain by this name.
	MacAgentRunPath = "/usr/local/bin/agent-run"
)

// Where a macOS guest's harnesses read the files a run's walls are made of. The runner's path table
// (internal/runner/docker/macvm_guestpaths.go) maps each Linux path the dispatcher names to one of
// these; a file it cannot map is refused, never written where no harness reads it.
const (
	// MacClaudeCodeManagedDir is where Claude Code reads managed-settings.json and managed-mcp.json on
	// macOS: "/Library/Application Support/ClaudeCode/ on macOS, /etc/claude-code/ on Linux and WSL"
	// (https://code.claude.com/docs/en/managed-settings, "Delivery mechanisms"). Confirmed on a real
	// Mac: pending.
	MacClaudeCodeManagedDir = "/Library/Application Support/ClaudeCode"
	// MacClaudeCodeManagedSettingsPath holds a run's autonomy ceiling and tool rules.
	MacClaudeCodeManagedSettingsPath = MacClaudeCodeManagedDir + "/managed-settings.json"
	// MacClaudeCodeManagedMCPPath holds an interactive run's MCP servers.
	MacClaudeCodeManagedMCPPath = MacClaudeCodeManagedDir + "/managed-mcp.json"
	// MacClaudeMCPConfigPath is the MCP file the launcher passes an autonomous Claude Code run. Claude
	// Code does not read it on its own; it sits beside the managed files so it is root's like them.
	MacClaudeMCPConfigPath = MacClaudeCodeManagedDir + "/wardyn-mcp.json"
	// MacCodexManagedDir is where Codex reads requirements.toml on macOS: "/etc/codex/requirements.toml
	// on Unix systems, including Linux and macOS"
	// (https://developers.openai.com/codex/enterprise/managed-configuration, "Locations"). Confirmed
	// on a real Mac: pending.
	MacCodexManagedDir = "/etc/codex"
	// MacCodexRequirementsPath binds Codex to a run's sandbox mode.
	MacCodexRequirementsPath = MacCodexManagedDir + "/requirements.toml"
	// MacRunDir is the guest's counterpart of the Linux /run/wardyn, where a delivered secret lands: a
	// macOS guest has no /run (its system volume is sealed).
	MacRunDir = "/var/run/wardyn"
	// MacSessionEnvDir holds a run's settings file and its four status files, beside the pairing key in the
	// directory stage 1 makes root:wheel 0755, so the root-only write walk (walkDir) passes every parent.
	// Not MacRunDir: a stock guest has /private/var/run as root:daemon 0775, which the walk refuses, so no
	// file was written there. A boot does not clear it as it does /var/run; the boot scrub does.
	MacSessionEnvDir = "/Library/Wardyn/run"
	// MacSessionEnvPath is the shell file of a run's non-secret settings, which the agent account's zsh
	// reads through the hook in MacZshEnvPath: root's and read-only to the agent account, so only the agent
	// process changes what it sources.
	MacSessionEnvPath = MacSessionEnvDir + "/session-env.zsh"
	// MacJavaRoot is the directory root makes for the Java trust store's work directory, and MacJavaDir the agent
	// account's own directory in it (0700, the agent's). The store is in MacJavaDir/java. Not under the agent's
	// home, which the agent can rename entries in, and not under /var, a link the root walk refuses.
	MacJavaRoot = "/Library/Wardyn/java-trust"
	MacJavaDir  = MacJavaRoot + "/agent"
	// MacJavaTrustPath is the store JAVA_TOOL_OPTIONS names in a macOS guest.
	MacJavaTrustPath = MacJavaDir + "/java/truststore.p12"
	// MacSessionEnvStatusPath says whether those settings reached the window's GUI session: one
	// session_env= line (SessionEnvStatus), never a value.
	MacSessionEnvStatusPath = MacSessionEnvDir + "/session-env.status"
	// MacDesktopViewStatusPath says what the last desktop view showed: one line, view=console, or
	// view=screen_sharing_login with the reason. Root's, 0644; it never holds a password.
	MacDesktopViewStatusPath = MacSessionEnvDir + "/desktop-view.status"
	// MacHostPrefsStatusPath says what the boot's per-host settings carry did: one host_prefs= line: off,
	// skipped or failed with a reason, or carried with counts, then console= and a Unix time; never a
	// file's name or contents.
	MacHostPrefsStatusPath = MacSessionEnvDir + "/host-prefs.status"
	// MacHostPrefsSwitchPath turns the carry on: it runs only on a base that has this regular file.
	// /Library/Wardyn is root's, so only an administrator makes it.
	MacHostPrefsSwitchPath = "/Library/Wardyn/setup-assistant-carry"
	// MacLoginHoldSwitchPath, beside MacHostPrefsSwitchPath, holds the agent's sign-in at boot until the
	// carry has run (LoginHold). The carry's switch alone never turns it on.
	MacLoginHoldSwitchPath = "/Library/Wardyn/carry-before-login"
	// MacLoginHoldRecordPath is root's note, kept on the disk, of the last hold: its path, its restarts in
	// a row and the carry's line, for the boot after the restart.
	MacLoginHoldRecordPath = "/Library/Wardyn/login-hold.json"
	// MacLoginHoldStatusPath says what this boot's hold did: one login_hold= line with the path, a reason,
	// the restarts, whether the agent signed in, whether auto-login is left off, and a Unix time.
	MacLoginHoldStatusPath = MacSessionEnvDir + "/login-hold.status"
	// MacZshEnvPath is the system-wide zsh file that carries the hook, /etc/zshenv spelled through /private
	// as /etc is a link too.
	MacZshEnvPath = "/private/etc/zshenv"
)

// EnvManagedFiles names the managed files a run's Init wrote, for the launcher's check that each is in
// place before the run starts: a JSON list of ManagedFileCheck.
const EnvManagedFiles = "WARDYN_MANAGED_FILES"

// ManagedFileCheck is one managed file as Init wrote it: root's at Mode, or the agent's (a delivered
// secret).
type ManagedFileCheck struct {
	Path       string      `json:"path"`
	Mode       fs.FileMode `json:"mode"`
	AgentOwned bool        `json:"agent_owned,omitempty"`
}
