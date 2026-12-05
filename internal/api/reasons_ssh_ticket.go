// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// SSH over an attach ticket (sshgateway_ticket.go, attach_ticket_purpose.go): the ticket mint's purposes and the
// GET /runs/{id}/ssh door. Sentences are capitalised inline literals at their writeErrorReason calls.
const (
	reasonAttachTicketPurposeInvalid = "attach_ticket_purpose_invalid" // 400: purpose names no door (ssh-exec, ssh-forward, ssh-editor, attach-forward)
	reasonAttachTicketPortsInvalid   = "attach_ticket_ports_invalid"   // 400: ports are not 1 to 16 distinct ports from 1 to 65535, or ride a purpose that takes none
	reasonSSHTicketUnsupportedCaller = "ssh_ticket_unsupported_caller" // 403: an SSH ticket is for a person signed in directly
	reasonSSHGatewayOff              = "ssh_gateway_off"               // 409: the SSH gateway is off (WARDYN_SSH_LISTEN)
	reasonSSHTicketsOff              = "ssh_tickets_off"               // 409: WARDYN_SSH_TICKETS is off
	reasonSSHTicketChannelOff        = "ssh_ticket_channel_off"        // 409: a kind the purpose needs is left out of WARDYN_SSH_CHANNELS
	reasonSSHGatewayUnavailable      = "ssh_gateway_unavailable"       // 503: the gateway's serve loop is not up on this replica
	reasonSSHGatewayBusy             = "ssh_gateway_busy"              // 503: the handshake bounds are full
	reasonSSHTicketUnverifiable      = "ssh_ticket_unverifiable"       // 503: the run or the governance profile could not be read
)

// Port forwarding over the organisation (attach_forward.go): GET /runs/{id}/attach/forward.
const (
	reasonRunForwardOff            = "run_forward_off"             // 409: the switch is off, or the operator left forward out of WARDYN_SSH_CHANNELS
	reasonRunForwardTicketRequired = "run_forward_ticket_required" // 400: the request carries no attach ticket; every forward needs one
	reasonRunForwardInvalid        = "run_forward_invalid"         // 400: port is not a whole number from 1 to 65535
	reasonRunForwardPortRefused    = "run_forward_port_refused"    // 403: a macOS VM's Screen Sharing ports (5900-5909)
	reasonRunForwardUnavailable    = "run_forward_unavailable"     // 409: the run cannot take a forward now: no runner, not running, ended, or paused and not resumed
	reasonRunForwardBusy           = "run_forward_busy"            // 429: the run already holds its most SSH channels, commands and forwards
	reasonRunForwardFailed         = "run_forward_failed"          // 502: the runner could not start the relay
)
