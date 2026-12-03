// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"errors"
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/google/uuid"
)

var errMintChanged = errors.New("broker: grant or approval changed during credential preparation")

// errLeaseEnded is a hinted mint's answer when the approval it names ended for a changed policy: the system closed
// it, or it is a lease whose stamp is no longer current. MintForGrant raises once more and answers with the
// replacement approval. Should it escape, it still answers 503 (it wraps types.ErrApprovalPolicyUnknown).
var errLeaseEnded = fmt.Errorf("broker: the run lease ended for a changed policy: %w", types.ErrApprovalPolicyUnknown)

func (b *Broker) mint(ctx context.Context, caller *identity.Claims, grantID, approvalHint uuid.UUID) (Minted, error) {
	// Bound contention without pinning a connection during stored-secret reads.
	for attempt := 0; attempt < 3; attempt++ {
		before, err := b.mintSnapshot(ctx, caller, grantID, approvalHint)
		if err != nil {
			return Minted{}, err
		}
		minted, err := b.prepareMint(ctx, caller, grantID, before)
		if err != nil {
			return Minted{}, err
		}
		out, err := b.commitMint(ctx, caller, grantID, approvalHint, before, minted)
		if !errors.Is(err, errMintChanged) {
			return out, err
		}
	}
	return Minted{}, errMintChanged
}

// prepareMint issues the credential and puts every value it carries on the
// masking record before the transaction that burns the approval opens: a value
// that cannot be recorded is never handed out, so its approval must stay
// unburnt. Recording here, not under that transaction, keeps the mask store's
// own pool connection from waiting behind the one the transaction holds. A
// value recorded for a preparation that is later abandoned stays recorded;
// masking an undelivered value costs nothing and the value may be shared.
func (b *Broker) prepareMint(ctx context.Context, caller *identity.Claims, grantID uuid.UUID, before grantApprovalRow) (Minted, error) {
	minted, err := b.mintKind(ctx, caller, before.grantSpec)
	if err == nil {
		if err = b.maskMinted(caller.RunID, minted); err != nil {
			b.discardMinted(ctx, caller.RunID, grantID, minted)
		}
	}
	// The sealed copy the hand-back worker presents to GitHub after a revoke is made here too, before the mint
	// transaction, for the same reason: the key service reads on its own pool connection.
	if err == nil && minted.Kind == types.GrantGitHubToken && b.tokenSeal != nil {
		if minted.seal, err = b.tokenSeal.prepare(ctx, caller.RunID, minted.JTI, minted.Token, minted.ExpiresAt); err != nil {
			b.discardMinted(ctx, caller.RunID, grantID, minted)
		}
	}
	if err != nil {
		b.auditMint(ctx, caller, grantID, before.approvalID, "", before.grantSpec.Scope, "failure")
		return Minted{}, err
	}
	return minted, nil
}

func (b *Broker) mintSnapshot(ctx context.Context, caller *identity.Claims, grantID, approvalHint uuid.UUID) (grantApprovalRow, error) {
	tx, err := b.db.BeginReadCommitted(ctx)
	if err != nil {
		return grantApprovalRow{}, fmt.Errorf("broker: begin tx: %w", err)
	}
	defer db.Rollback(ctx, tx)
	row, _, err := b.checkedMintRow(ctx, tx, caller, grantID, approvalHint)
	return row, err
}

// Both reads enforce all authorization gates. Only the second transaction burns
// the approval and records success; changed authority discards the preparation.
func (b *Broker) checkedMintRow(ctx context.Context, tx Tx, caller *identity.Claims, grantID, approvalHint uuid.UUID) (grantApprovalRow, bool, error) {
	row, err := selectGrantApprovalForUpdate(ctx, tx, grantID, approvalHint)
	if err != nil {
		return grantApprovalRow{}, false, err
	}
	if row.grantRunID != caller.RunID {
		return grantApprovalRow{}, false, ErrRunMismatch
	}

	if row.grantSpec.Kind == types.GrantCloudSTS {
		b.auditRefusedMint(ctx, tx, caller, grantID, row.approvalID, row.grantSpec.Scope, "denied")
		return grantApprovalRow{}, false, ErrRequiresSPIRE
	}

	// Single-use guard: a written minted_jti blocks re-mint — UNLESS the human
	// scoped their decision to the whole run, which is the B2 lease (see
	// leaseCoversRemint). `leased` rides the rest of this function: it suppresses
	// the minted_jti burn below (already burnt, and the conditional UPDATE would
	// return 0 rows and fail the mint closed) and it is stamped on the audit
	// event, because a lease widens what ONE approval authorizes and the stream
	// has to say which mints were the human's and which were the lease's.
	if approvalHint != uuid.Nil && row.hasApproval && row.policyClosed {
		return grantApprovalRow{}, false, errLeaseEnded // the system closed it for a changed policy: another raise answers
	}
	leased := false
	if row.mintedJTI != "" {
		if !leaseCoversRemint(row) {
			return grantApprovalRow{}, false, ErrAlreadyMinted
		}
		leased = true
	}

	// Chokepoint self-enforcement: an approval-required grant must carry an
	// approval row. MintForGrant's routing guarantees this, but re-check it in
	// the tx so the mint is self-contained for EVERY entry point (a caller
	// passing a Nil approval hint would otherwise auto-mint an approval-gated
	// grant that has no approval row). Fail closed.
	if row.grantSpec.RequiresApproval && !row.hasApproval {
		b.auditRefusedMint(ctx, tx, caller, grantID, uuid.Nil, row.grantSpec.Scope, "denied")
		return grantApprovalRow{}, false, ErrNotApproved
	}

	if row.hasApproval {
		// Anything that is not APPROVED refuses here, so DENIED, EXPIRED and
		// CANCELLED all land on ErrNotApproved — the mint chokepoint's
		// fail-closed default needs no per-state arm, and a state it has never
		// heard of refuses too.
		if row.approvalState != types.ApprovalApproved {
			if row.approvalState == types.ApprovalPending {
				return grantApprovalRow{}, false, ErrApprovalPending{ApprovalID: row.approvalID}
			}
			return grantApprovalRow{}, false, ErrNotApproved
		}
		if row.approvalRunID != caller.RunID {
			return grantApprovalRow{}, false, ErrRunMismatch
		}
		// No-widening: the approver saw exactly requested_scope; it must
		// deep-equal the grant spec scope.
		if !jsonScopeEqual(row.requestedScope, row.grantSpec.Scope) {
			b.auditRefusedMint(ctx, tx, caller, grantID, row.approvalID, row.grantSpec.Scope, "denied")
			return grantApprovalRow{}, false, ErrScopeMismatch
		}
		if leaseCoversRemint(row) && !row.policyCurrent {
			// A lease decided under a policy no longer in force has ended, minted or not.
			return grantApprovalRow{}, false, errLeaseEnded
		}
	}

	// Kill-switch: refuse to mint for a run that has already been revoked. The
	// check runs inside the mint tx so a durably-recorded revocation blocks a
	// subsequent mint — closing the gap where a mint reaching the broker after
	// the run was killed still produced a live credential. The sub-RTT concurrent
	// case (a revoke committing during this tx, after the check) is the published
	// 1h-minted-token residual, not closed here. See threatmodel §5 #7.
	if revoked, err := runRevoked(ctx, tx, row.grantRunID); err != nil {
		return grantApprovalRow{}, false, err
	} else if revoked {
		b.auditRefusedMint(ctx, tx, caller, grantID, row.approvalID, row.grantSpec.Scope, "denied")
		return grantApprovalRow{}, false, ErrRunRevoked
	}

	// An ssh_key is issued once per run. An approval-gated one is already bound
	// by minted_jti above; an auto-mint one is bound by the run's own success
	// row for this grant, read after the grant lock so a concurrent winner's
	// committed row is seen. A failed preparation records "failure" and does
	// not count.
	if row.grantSpec.Kind == types.GrantSSHKey && !row.hasApproval {
		var minted bool
		if err := tx.QueryRow(ctx, sshKeyMintedSQL, row.grantRunID, grantID.String()).Scan(&minted); err != nil {
			return grantApprovalRow{}, false, fmt.Errorf("broker: read the run's ssh_key mint: %w", err)
		}
		if minted {
			b.auditRefusedMint(ctx, tx, caller, grantID, uuid.Nil, row.grantSpec.Scope, "denied")
			return grantApprovalRow{}, false, ErrAlreadyMinted
		}
	}

	return row, leased, nil
}

// sshKeyMintedSQL reports whether the run already holds a successful mint of
// the grant, from the same rows mintedCredentialsSQL reads.
const sshKeyMintedSQL = `SELECT EXISTS(SELECT 1 FROM audit_events
	 WHERE run_id = $1 AND action = 'credential.mint' AND outcome = 'success' AND target = $2)`
