// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/cjohnstoniv/wardyn/internal/cliutil"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// sshHealthz is /healthz's "ssh" field, decoded straight from the anonymous
// GET the gateway pane also reads — see internal/api/sshgateway.go's
// sshGatewayHealthz and the console's ConnectSSHCard (run-detail-ssh.tsx),
// whose command/config strings this command reproduces byte-for-byte.
type sshHealthz struct {
	Enabled            bool     `json:"enabled"`
	AdvertiseAddr      string   `json:"advertise_addr"`
	HostKeyFingerprint string   `json:"host_key_fingerprint"`
	ProxyCommand       string   `json:"proxy_command"`
	Channels           []string `json:"channels"` // absent on a server older than WARDYN_SSH_CHANNELS: all four
	Tickets            bool     `json:"tickets"`  // WARDYN_SSH_TICKETS on: GET /runs/{id}/ssh takes a single-use ticket
	HostKey            string   `json:"host_key"` // with tickets: the gateway's public host key, an authorized_keys line
}

// sshCmd returns the cobra command for `wardyn run ssh <run-id>`. It is a
// SEPARATE command from `wardyn attach` on purpose: attach uses the admin
// bearer over a WebSocket, ssh uses a registered public key over the real SSH
// protocol — different credentials that must never silently switch on a flag.
func sshCmd(client clientFn) *cobra.Command {
	var doPrint bool
	var doConfig bool
	var doJSON bool
	var advertisedProxy bool
	var forceKey bool
	cmd := &cobra.Command{
		Use:   "ssh <run-id>",
		Short: "Connect to a running sandbox over the SSH gateway",
		Long: `Connect to a RUNNING Wardyn sandbox over the SSH gateway
(WARDYN_SSH_LISTEN), authenticating with a registered SSH key.

Reads the gateway's advertised address from GET /healthz (anonymous, no
token needed) and execs the local ssh(1) binary, offering ~/.wardyn/id_ed25519
(the key 'wardyn ssh-key ensure' makes) when that file exists, else whatever
your ssh agent holds. --print emits the command
instead of running it; --config emits an ssh_config Host block; --json emits
the target (host, port, username, host key fingerprint) for a script or an
external tool that dials the sandbox itself.

When the deployment advertises a ProxyCommand (WARDYN_SSH_PROXY_COMMAND, for
a gateway reached through a TLS-terminating listener on 443), all three
outputs carry it. Connecting runs that command on this computer, so it needs
--advertised-proxy; without the flag the command is shown and nothing runs.

The control plane URL must be https:// or a loopback address. A plain-http
server elsewhere is refused before /healthz is read, because the gateway
address, host key fingerprint and ProxyCommand all come from it.

When the deployment turns SSH tickets on (WARDYN_SSH_TICKETS), connecting needs
no registered key: this command takes a 30-second single-use ticket for the one
connection, and ssh reaches the run through 'wardyn run ssh-proxy' over the
HTTPS API. Before each connection the gateway's host key is read from the
server's /healthz over that HTTPS connection and written to ~/.wardyn/known_hosts,
so it is trusted exactly as far as the API's TLS is, and a changed key is taken
up without a warning. The ticket is never on the command line, in a URL or in
a file, and an advertised ProxyCommand is not run. --print and --config show
that connection's ssh-proxy form, writing the host key the same way; --json still prints the key form. --key connects with your registered key instead.
`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			modes := 0
			for _, on := range []bool{doPrint, doConfig, doJSON} {
				if on {
					modes++
				}
			}
			if modes > 1 {
				return errors.New("ssh: --print, --config and --json are mutually exclusive")
			}
			return runSSH(cmd, client(), args[0], sshModes{doPrint, doConfig, doJSON, advertisedProxy, forceKey})
		},
	}
	cmd.Flags().BoolVar(&doPrint, "print", false, "print the ssh command instead of running it")
	cmd.Flags().BoolVar(&doConfig, "config", false, "print an ssh_config Host block instead of running it")
	cmd.Flags().BoolVar(&doJSON, "json", false, "print the SSH target as JSON instead of connecting (host, port, username, host_key_fingerprint, proxy_command, command)")
	cmd.Flags().BoolVar(&advertisedProxy, "advertised-proxy", false, "connect through the ProxyCommand this deployment advertises (it runs on this computer)")
	cmd.Flags().BoolVar(&forceKey, "key", false, "connect with your registered SSH key even when the deployment offers SSH tickets")
	return cmd
}

// sshGateway is where the gateway is reached, as /healthz advertises it.
type sshGateway struct {
	host, port, fingerprint, proxy string
	channels                       []string // the kinds served; nil = all four
	tickets                        bool     // the ticket door is on (ssh_proxy.go)
	hostKey                        string   // with tickets: the host key line /healthz publishes
}

// errSSHGatewayOff is /healthz saying the operator has not turned SSH on.
var errSSHGatewayOff = errors.New("ssh: gateway is off on this deployment (an operator enables it by setting WARDYN_SSH_LISTEN and WARDYN_SSH_ADVERTISE where wardynd starts)")

// resolveSSHGateway reads GET /healthz and returns the advertised gateway,
// refusing a gateway that is off, advertises no address, or publishes a
// ProxyCommand that breaks out of a quoted one-liner. Shared by `run ssh` and
// `sync`, so both reach the gateway the same way.
func resolveSSHGateway(ctx context.Context, c *sdk.Client) (sshGateway, error) {
	raw, err := c.Healthz(ctx)
	if err != nil {
		return sshGateway{}, err
	}
	var health struct {
		SSH *sshHealthz `json:"ssh"`
	}
	if err := json.Unmarshal(raw, &health); err != nil {
		return sshGateway{}, fmt.Errorf("decode /healthz: %w", err)
	}
	if health.SSH == nil || !health.SSH.Enabled {
		return sshGateway{}, errSSHGatewayOff
	}
	host, port := splitHostPort(health.SSH.AdvertiseAddr)
	// The gateway is up but publishes no reachable address (WARDYN_SSH_ADVERTISE
	// unset — /healthz carries it verbatim). Without this check, the command
	// would build "ssh <run>@ -p" and hand ssh(1) an empty hostname, so the
	// operator would see ssh's own resolver error for a Wardyn misconfiguration.
	if host == "" {
		return sshGateway{}, errors.New("ssh: the gateway is enabled but advertises no address — set WARDYN_SSH_ADVERTISE (the externally-reachable host[:port], e.g. \"wardyn.example.com:2222\") where wardynd runs")
	}
	if err := checkGatewayAddr(host, port); err != nil {
		return sshGateway{}, err
	}
	proxy := health.SSH.ProxyCommand
	// The daemon refuses these at boot; a skewed or hostile one could still
	// publish a value that breaks out of the quoted one-liner or the config line.
	if err := cliutil.CheckSSHProxyCommand(proxy); err != nil {
		return sshGateway{}, fmt.Errorf("ssh: this deployment advertises a ProxyCommand that %v, so it is not shown or run; ask your operator", err)
	}
	return sshGateway{host: host, port: port, fingerprint: health.SSH.HostKeyFingerprint, proxy: proxy, channels: health.SSH.Channels,
		tickets: health.SSH.Tickets, hostKey: health.SSH.HostKey}, nil
}

// checkGatewayAddr refuses an advertised address that is not a DNS name or IP
// literal with a numeric port. The value is spliced into an ssh_config line, a
// pasted shell line and a ProxyCommand's %h and %p, so anything else (a
// newline, a $(...), a quote) would run or inject something.
func checkGatewayAddr(host, port string) error {
	if a, err := netip.ParseAddr(host); err != nil || a.Zone() != "" {
		if len(host) > 253 || !gatewayDNSName.MatchString(host) {
			return fmt.Errorf("ssh: the gateway advertises the host %q, which is not a DNS name or an IP address, so it is not used; ask your operator", host)
		}
	}
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 || strings.Trim(port, "0123456789") != "" {
			return fmt.Errorf("ssh: the gateway advertises the port %q, which is not a number from 1 to 65535, so it is not used; ask your operator", port)
		}
	}
	return nil
}

var gatewayDNSName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$`)

// sshTarget is `wardyn run ssh --json`'s output: everything an external tool needs
// to dial a sandbox over the gateway. Port is always populated (22 when the
// advertised address names none) so a consumer never has to apply ssh's
// default itself; Command is the key-form `ssh` invocation (on the ticket
// path --print shows the ssh-proxy form instead).
type sshTarget struct {
	Host               string `json:"host"`
	Port               int    `json:"port"`
	Username           string `json:"username"`
	HostKeyFingerprint string `json:"host_key_fingerprint,omitempty"`
	ProxyCommand       string `json:"proxy_command,omitempty"`
	Command            string `json:"command"`
}

// sshModes is the command's flags: at most one of print, config and json, and
// advertisedProxy, the consent to run a server-supplied ProxyCommand.
type sshModes struct {
	print, config, json, advertisedProxy, key bool
}

func runSSH(cmd *cobra.Command, c *sdk.Client, runID string, m sshModes) error {
	// The run id is ARGV: it is spliced into ssh(1)'s "<run-id>@<host>"
	// argument, into the ssh_config User/Host block --config emits, and into
	// the command string --print/--json hand an operator to paste. Unvalidated,
	// a leading "-o..." became an ssh OPTION rather than a username
	// (ProxyCommand = arbitrary execution), an embedded newline injected a
	// fresh ssh_config directive, and a ";" rode into a pasted shell line.
	// Validated HERE, before the /healthz call and before any of the four
	// output paths, because all four route through this one function.
	//
	// A UUID is exactly what the gateway itself accepts (sshAuth's uuid.Parse,
	// internal/api/sshgateway.go) — anything else could never have connected,
	// so refusing it costs no legitimate use.
	if _, err := parseID("run", runID); err != nil {
		return err
	}
	// Before the /healthz call: the address, host key fingerprint and
	// ProxyCommand it returns are what this command trusts and may run.
	if err := refusePlainHTTPGateway("ssh", c.BaseURL); err != nil {
		return err
	}
	gw, err := resolveSSHGateway(cmd.Context(), c)
	if err != nil {
		return err
	}
	host, port, proxy := gw.host, gw.port, gw.proxy
	target := fmt.Sprintf("%s@%s", runID, host)
	printed := "ssh "
	if proxy != "" {
		printed += "-o ProxyCommand='" + proxy + "' "
	}
	printed += target
	if port != "" {
		printed += " -p " + port
	}

	// On the ticket path --config and --print show the ssh-proxy form the connection itself uses, with the gateway's
	// host key pinned for it; --key shows the key form.
	onTicket := gw.tickets && !m.key
	if m.config {
		block := sshConfigBlock(gw, runID, "")
		if onTicket {
			if block, err = ticketHostBlock("ssh", c.BaseURL, gw, runID); err != nil {
				return err
			}
		}
		fmt.Fprint(cmd.OutOrStdout(), block)
		return nil
	}

	if m.print {
		if onTicket {
			if printed, err = ticketPrintCommand(c.BaseURL, gw, runID); err != nil {
				return err
			}
		}
		fmt.Fprintln(cmd.OutOrStdout(), printed)
		return nil
	}

	if m.json {
		portNum := 22
		if port != "" {
			n, err := strconv.Atoi(port)
			if err != nil {
				return fmt.Errorf("ssh: advertised port %q is not a number", port)
			}
			portNum = n
		}
		enc := json.NewEncoder(cmd.OutOrStdout())
		return enc.Encode(sshTarget{
			Host: host, Port: portNum, Username: runID,
			HostKeyFingerprint: gw.fingerprint,
			ProxyCommand:       proxy,
			Command:            printed,
		})
	}

	if err := refuseSSHChannelsOff("ssh", gw); err != nil {
		return err
	}
	if onTicket {
		// The ticket path reaches the door over the HTTPS API: no key, and the advertised ProxyCommand is not run.
		return runTicketSSH(cmd.Context(), c, gw, "ssh", runID, url.Values{"purpose": {sshTicketPurposes["ssh"]}}, nil, nil)
	}
	if proxy != "" && !m.advertisedProxy {
		return fmt.Errorf("ssh: this deployment advertises a ProxyCommand, which ssh would run on this computer:\n  %s\n"+
			"run again with --advertised-proxy to connect through it, or use --print or --config to copy it", proxy)
	}

	// -i only on the real connection: --print and --config stay byte-identical
	// to the console card, which cannot know this computer's key file.
	return runSSHBinary(cmd.Context(), sshConnArgs(gw, runID, localSSHKey()))
}

// sshVerbNeeds is the channel kinds each ssh-backed command opens (sync opens the sftp-server), and sshKindWords what each is called to a
// person (the same words the gateway's own refusal uses).
var sshVerbNeeds = map[string][]string{
	"ssh": {"shell"}, "exec": {"exec"}, "forward": {"forward"}, "editor": {"shell", "exec", "sftp", "forward"}, "sync": {"sftp"},
}

var sshKindWords = map[string]string{
	"shell": "a terminal", "exec": "commands (exec)", "sftp": "file transfer (sftp)", "forward": "port forwarding",
}

// refuseSSHChannelsOff is the one-line refusal, before any dial, when the gateway's WARDYN_SSH_CHANNELS leaves
// out a kind verb needs. A gateway that publishes no list serves all four.
func refuseSSHChannelsOff(verb string, gw sshGateway) error {
	if gw.channels == nil {
		return nil
	}
	var off []string
	for _, k := range sshVerbNeeds[verb] {
		if !slices.Contains(gw.channels, k) {
			off = append(off, sshKindWords[k])
		}
	}
	if len(off) == 0 {
		return nil
	}
	return fmt.Errorf("%s: this deployment's SSH gateway does not serve %s (WARDYN_SSH_CHANNELS); ask your operator", verb, strings.Join(off, " or "))
}

// sshAccess is what `run exec|forward|editor` check before they touch ssh(1).
type sshAccess struct {
	gw       sshGateway
	identity string // the CLI's own key file when it exists, else ""
	ticket   bool   // the ticket path: no key, a single-use ticket per connection (ssh_proxy.go)
}

// resolveSSHAccess is the shared front door of exec, forward and editor: a run
// id the gateway could accept, a gateway that is on, and a key on the account.
// Each refusal is one line. It never creates a key: that is `ssh-key ensure`,
// which puts a long-lived private key on this computer and so is the user's call.
func resolveSSHAccess(ctx context.Context, c *sdk.Client, verb, runID string, advertisedProxy bool) (sshAccess, error) {
	return resolveSSHAccessKey(ctx, c, verb, runID, advertisedProxy, false)
}

// resolveSSHAccessKey is resolveSSHAccess with forceKey (--key). With SSH tickets
// on and no forceKey it takes the ticket path instead: the run id, plain-http,
// gateway and channel checks still run; the ProxyCommand consent and the key
// listing do not.
func resolveSSHAccessKey(ctx context.Context, c *sdk.Client, verb, runID string, advertisedProxy, forceKey bool) (sshAccess, error) {
	if _, err := parseID("run", runID); err != nil {
		return sshAccess{}, err
	}
	if err := refusePlainHTTPGateway(verb, c.BaseURL); err != nil {
		return sshAccess{}, err
	}
	gw, err := resolveSSHGateway(ctx, c)
	if errors.Is(err, errSSHGatewayOff) {
		return sshAccess{}, fmt.Errorf("%s: the operator has not turned SSH on for this deployment, so there is no gateway to reach (WARDYN_SSH_LISTEN)", verb)
	}
	if err != nil {
		return sshAccess{}, err
	}
	if err := refuseSSHChannelsOff(verb, gw); err != nil {
		return sshAccess{}, err
	}
	if gw.tickets && !forceKey {
		// The ticket path dials the HTTPS API, never the advertised ProxyCommand.
		return sshAccess{gw: gw, ticket: true}, nil
	}
	if gw.proxy != "" && !advertisedProxy {
		if verb == "editor" {
			// editor writes the command into ~/.wardyn/ssh_config, so unlike exec
			// and forward it outlives this invocation.
			return sshAccess{}, fmt.Errorf("editor: this deployment advertises a ProxyCommand:\n  %s\n"+
				"run again with --advertised-proxy to write it into %s, where VS Code and any `ssh wardyn-<run-id>` "+
				"run it on this computer on every connection until you remove the block", gw.proxy, wardynSSHConfig)
		}
		return sshAccess{}, fmt.Errorf("%s: this deployment advertises a ProxyCommand, which would run on this computer:\n  %s\n"+
			"run again with --advertised-proxy to connect through it", verb, gw.proxy)
	}
	keys, err := c.ListSSHKeys(ctx)
	if err != nil {
		return sshAccess{}, fmt.Errorf("%s: read the SSH keys registered for your account: %w", verb, err)
	}
	if len(keys) == 0 {
		return sshAccess{}, fmt.Errorf("%s: no SSH key is registered for your account: run `wardyn ssh-key ensure` once, then retry", verb)
	}
	return sshAccess{gw: gw, identity: localSSHKey()}, nil
}

// sshConfigBlock is the ssh_config Host block `run ssh --config` prints and
// `run editor` writes; identity adds the CLI's own key (editor only).
func sshConfigBlock(gw sshGateway, runID, identity string) string {
	port := gw.port
	if port == "" {
		port = "22"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Host %s\n  HostName %s\n  Port %s\n  User %s\n", sshHostAlias(runID), gw.host, port, runID)
	if gw.proxy != "" {
		fmt.Fprintf(&b, "  ProxyCommand %s\n", gw.proxy)
	}
	if identity != "" {
		fmt.Fprintf(&b, "  IdentityFile %s\n  IdentitiesOnly yes\n", identity)
	}
	return b.String()
}

// sshConnArgs is ssh(1)'s connection half: the advertised ProxyCommand, the
// CLI's own key when identity is set, then <run-id>@<host> and -p. Options a
// caller needs (-T, -N, -L) go in front of it.
func sshConnArgs(gw sshGateway, runID, identity string) []string {
	var a []string
	if gw.proxy != "" {
		a = append(a, "-o", "ProxyCommand="+gw.proxy)
	}
	if identity != "" {
		a = append(a, "-i", identity, "-o", "IdentitiesOnly=yes")
	}
	a = append(a, runID+"@"+gw.host)
	if gw.port != "" {
		a = append(a, "-p", gw.port)
	}
	return a
}

// localSSHKey is the CLI's own key file when it exists, else "" (ssh then
// offers what the agent holds, as `run ssh` always did). It never creates one.
func localSSHKey() string {
	p, err := expandHome(defaultSSHKeyPath)
	if err != nil {
		return ""
	}
	if _, err := os.Stat(p); err != nil {
		return ""
	}
	return p
}

// runSSHBinary execs ssh(1) on the terminal and passes its exit status through.
func runSSHBinary(ctx context.Context, args []string) error { return runSSHBinaryEnv(ctx, args, nil) }

// runSSHChild runs the ssh(1) child; tests replace it to read the command it was given.
var runSSHChild = (*exec.Cmd).Run

// runSSHBinaryEnv is runSSHBinary with extra added to ssh(1)'s environment after
// the scrub: the ticket path's WARDYN_SSH_TICKET, which this process never sets
// in its own environment.
func runSSHBinaryEnv(ctx context.Context, args, extra []string) error {
	sub := exec.CommandContext(ctx, "ssh", args...)
	// ssh(1) is a third-party binary that runs the operator's own
	// ProxyCommand/LocalCommand children and can SendEnv to the remote host.
	// It has no use for the admin bearer, the age master key or an API key.
	sub.Env = cliutil.ScrubChildEnv(os.Environ())
	sub.Env = append(sub.Env, extra...)
	// A cancelled ssh gets SIGTERM first, so one stopped at a passphrase prompt puts the terminal's echo back; it is
	// killed only if it is still running 2 seconds later (always, on Windows, where Signal refuses SIGTERM).
	sub.Cancel = func() error { return sub.Process.Signal(syscall.SIGTERM) }
	sub.WaitDelay = 2 * time.Second
	sub.Stdin = os.Stdin
	sub.Stdout = os.Stdout
	sub.Stderr = os.Stderr
	if err := runSSHChild(sub); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			// docs/CI.md documents ssh's exit status passing straight through
			// as this command's own exit code. ExitCode() is documented to
			// return -1 for a signal-killed child (a supervisor's SIGTERM, an
			// operator's Ctrl-C reaching ssh directly) — that is not part of
			// the documented taxonomy (every code there is >= 0), and
			// os.Exit(-1) in main.go would not do what a negative "exit
			// code" implies, so it is clamped to the generic local-failure
			// code instead of leaking out unchanged.
			code := exitErr.ExitCode()
			if code < 0 {
				code = 1
			}
			return &exitError{code: code, err: fmt.Errorf("ssh: %w", err)}
		}
		return fmt.Errorf("ssh: %w", err)
	}
	return nil
}

// sshHostAlias is the Host name a run is saved under in ssh_config, the console's Host-block label
// (run-detail-ssh.tsx) too: "wardyn-" and the run's whole id in its canonical form, whichever UUID form
// was typed. Every run has its own, so saving one run's block never replaces another's and a saved
// connection never retargets.
func sshHostAlias(runID string) string {
	if id, err := uuid.Parse(runID); err == nil {
		runID = id.String()
	}
	return "wardyn-" + runID
}

// bracketedHostPort matches a bracketed IPv6 literal with an optional port,
// e.g. "[::1]:2222" or "[2001:db8::1]".
var bracketedHostPort = regexp.MustCompile(`^\[([^\]]+)\](?::(\d+))?$`)

// splitHostPort divides an advertise_addr "host:port" (WARDYN_SSH_ADVERTISE)
// into its parts. A bare host with no port returns an empty port string
// (callers render the conventional default rather than guessing). Mirrors
// ui/src/app/components/screens/run-detail-ssh.tsx's splitHostPort exactly,
// including its bracketed-IPv6 and bare-IPv6 handling: a naive last-colon
// split mangles both a bracketed "[::1]:2222" and a bare "::1"/"2001:db8::1"
// literal, which (unlike a hostname or IPv4 host) always has 2+ colons of its
// own.
func splitHostPort(addr string) (host, port string) {
	if m := bracketedHostPort.FindStringSubmatch(addr); m != nil {
		return m[1], m[2]
	}
	if strings.Count(addr, ":") > 1 {
		return addr, ""
	}
	i := strings.LastIndex(addr, ":")
	if i < 0 {
		return addr, ""
	}
	return addr[:i], addr[i+1:]
}
