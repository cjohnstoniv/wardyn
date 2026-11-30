// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import "fmt"

// ApprovalPolicyStamp is the policy an approval is raised under: the run's proxy generation and digest, or,
// for an MCP server's proxy, that server's key and its sandbox's digest with generation 0. The zero value
// is the stamp of a kind no proxy policy judges.
type ApprovalPolicyStamp struct {
	Generation int
	Digest     string
	MCPServer  string
}

// PolicyExemptKind reports whether no proxy policy judges approvals of kind k. Such an approval carries no
// stamp and is never refused for a changed policy. It must list exactly the kinds the approval_policy_exempt
// SQL function (migration 0454) lists; a test compares the two.
func PolicyExemptKind(k ApprovalKind) bool {
	switch k {
	case ApprovalCredentialReauth, ApprovalHumanTakeover, ApprovalFileDownload:
		return true
	}
	return false
}

// ApprovalPolicyChangedError is the refusal of a decision on an approval raised under a policy that is no
// longer in force. It matches ErrApprovalPolicyChanged with errors.Is. MCPServer is set when the policy is an
// MCP server's, and the generations are then zero.
type ApprovalPolicyChangedError struct {
	RaisedGeneration, CurrentGeneration int
	RaisedDigest, CurrentDigest         string
	MCPServer                           string
}

func (e *ApprovalPolicyChangedError) Error() string {
	if e.MCPServer != "" {
		return fmt.Sprintf("approval raised under an earlier policy of MCP server %q (digest %q, now %q)",
			e.MCPServer, e.RaisedDigest, e.CurrentDigest)
	}
	return fmt.Sprintf("approval raised under an earlier policy (generation %d, now %d)",
		e.RaisedGeneration, e.CurrentGeneration)
}

// Is makes the error match ErrApprovalPolicyChanged.
func (e *ApprovalPolicyChangedError) Is(target error) bool { return target == ErrApprovalPolicyChanged }
