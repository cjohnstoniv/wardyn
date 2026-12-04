// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/auditreceipt"
	"github.com/cjohnstoniv/wardyn/internal/auditsign"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/store"
)

// secretAuditReceiptHybridKey holds the ML-DSA-87 half of the hybrid audit checkpoint key, apart from
// secretAuditReceiptKey, whose value an earlier release reads strictly (attachAuditReceiptHybridKey).
const secretAuditReceiptHybridKey = "wardyn-audit-receipt-hybrid-key"

// exitOnBadCheckpointInterval refuses to boot on a WARDYN_AUDIT_CHECKPOINT_INTERVAL that is negative or under
// 10s (0 is off), exit 2 like every other malformed setting.
func exitOnBadCheckpointInterval(f *bootFlags) {
	if err := auditsign.CheckInterval(*f.auditCheckpointInterval); err != nil {
		fmt.Fprintf(flag.CommandLine.Output(), "invalid WARDYN_AUDIT_CHECKPOINT_INTERVAL=%q: %v\n", f.auditCheckpointInterval.String(), err)
		os.Exit(2)
	}
}

// exitOnRequireHybridInFIPS refuses to boot, exit 2, on WARDYN_AUDIT_REQUIRE_HYBRID where this process cannot
// sign a hybrid checkpoint (FIPS mode, or a build without ML-DSA): a FIPS replica signs checkpoint/2 only, so
// requiring hybrid there would stop signing for good.
func exitOnRequireHybridInFIPS(f *bootFlags) {
	if *f.auditRequireHybrid && !auditsign.HybridCapable() {
		fmt.Fprintln(flag.CommandLine.Output(), "invalid WARDYN_AUDIT_REQUIRE_HYBRID=true: this wardynd runs in FIPS mode or its build has no ML-DSA, "+
			"so it signs audit checkpoints with Ed25519 only (wardyn-audit-checkpoint/2); unset it")
		os.Exit(2)
	}
}

// loadOrCreateAuditReceiptKey returns the audit checkpoint signing key, made on first boot like every boot key.
// valid is true for any stored row: a false one is what makes loadOrCreateSecret write a new key, and a key
// minted over the stored one would orphan every checkpoint already sent off-box. A row that fails to decrypt
// or to parse is a refusal, never replaced.
func loadOrCreateAuditReceiptKey(ctx context.Context, secrets bootKeyStore) (*auditsign.Key, error) {
	raw, err := loadOrCreateSecret(ctx, secrets, secretAuditReceiptKey,
		func([]byte) bool { return true },
		func() ([]byte, error) {
			slog.Info("wardynd: generated and persisted the audit receipt key")
			return auditsign.NewKey(time.Now())
		},
	)
	if err != nil {
		return nil, err
	}
	return auditsign.Load(raw)
}

// attachAuditReceiptHybridKey loads the hybrid key's separate secret, made on first boot like the Ed25519 key
// and paired with it, and attaches it to key. It never fails the boot and never replaces a stored value: a
// FIPS replica cannot make one and signs checkpoint/2; a value that cannot be read, or whose pair names a
// replaced Ed25519 key (an earlier release rotated it), logs one ERROR and leaves this replica on checkpoint/2.
// Either way key still verifies every pair the value records.
func attachAuditReceiptHybridKey(ctx context.Context, secrets bootKeyStore, key *auditsign.Key) {
	raw, err := loadOrCreateSecret(ctx, secrets, secretAuditReceiptHybridKey,
		func([]byte) bool { return true },
		func() ([]byte, error) {
			v, err := auditsign.NewHybrid(key, time.Now())
			if err == nil {
				slog.Info("wardynd: generated and persisted the audit receipt hybrid key")
			}
			return v, err
		},
	)
	switch {
	case err != nil && !auditsign.HybridCapable():
		slog.InfoContext(ctx, "wardynd: audit checkpoints on this replica are Ed25519 only: FIPS mode is on or the build has no ML-DSA",
			slog.String("secret", secretAuditReceiptHybridKey))
		return
	case err != nil:
		slog.ErrorContext(ctx, "wardynd: audit checkpoints on this replica are Ed25519 only: the audit receipt hybrid key could not be loaded or made",
			slog.String("secret", secretAuditReceiptHybridKey), slog.Any("err", err))
		return
	}
	if err := key.AttachHybrid(raw); err != nil {
		slog.ErrorContext(ctx, "wardynd: audit checkpoints on this replica are Ed25519 only", slog.String("secret", secretAuditReceiptHybridKey), slog.Any("err", err))
	}
}

// startAuditCheckpoints starts the checkpoint signer in the serving process and returns what the API reads:
// the public keys (nil while signing is off) and the signer's status for the metrics (nil when the interval
// is 0). It never fails the boot. Default on: it refuses nothing an install did before, and a chain signed
// only after an incident proves nothing, so it has to be running already. A key that cannot be loaded or
// made (a decrypt error, or an external store that refuses the new name) logs one ERROR, counts
// key_unavailable, and leaves signing off.
//
// Every replica also writes its capability row (auditsign.RunCapability): the hybrid set when it can sign
// checkpoint/3, Ed25519 when it cannot, none while it signs nothing. With requireHybrid the signer writes no
// checkpoint/2 (the boot already refused it where this replica cannot sign hybrid).
func startAuditCheckpoints(ctx context.Context, interval time.Duration, requireHybrid bool, secrets bootKeyStore, cps store.AuditCheckpointer, rec audit.Recorder) (func() []auditreceipt.PublicKey, *auditsign.Status) {
	caps, _ := cps.(store.AuditSignerCapabilities)
	if interval == 0 {
		announceAuditSigner(ctx, caps, auditsign.CapNone)
		return nil, nil
	}
	status := &auditsign.Status{}
	key, err := loadOrCreateAuditReceiptKey(ctx, secrets)
	if err != nil {
		status.KeyUnavailable()
		slog.ErrorContext(ctx, "wardynd: audit checkpoint signing is off: the audit receipt key could not be loaded or made",
			slog.String("secret", secretAuditReceiptKey), slog.Any("err", err))
		announceAuditSigner(ctx, caps, auditsign.CapNone)
		return nil, status
	}
	attachAuditReceiptHybridKey(ctx, secrets, key)
	if cps == nil {
		return nil, status
	}
	announceAuditSigner(ctx, caps, auditsign.CapabilityOf(key))
	var locker db.Locker
	if l, ok := cps.(interface{ Locker() db.Locker }); ok {
		locker = l.Locker()
	}
	if locker == nil {
		locker = db.NewLocalLocker()
	}
	signer := &auditsign.Signer{
		Store:   checkpointStore{cps},
		Key:     key,
		Locker:  locker,
		Record:  rec,
		MaxRows: store.AuditCheckpointMaxRows,
		Now:     time.Now,
		Status:  status,

		RequireHybrid: requireHybrid,
	}
	if caps != nil {
		signer.Capability = signerCapability{s: caps, replica: replicaID()}
	}
	go signer.Run(ctx, interval)
	keys := key.PublicKeys()
	return func() []auditreceipt.PublicKey { return keys }, status
}

// announceAuditSigner keeps this replica's capability row fresh, when the store has the table.
func announceAuditSigner(ctx context.Context, caps store.AuditSignerCapabilities, algSet string) {
	if caps != nil {
		go auditsign.RunCapability(ctx, signerCapability{s: caps, replica: replicaID()}, algSet)
	}
}

// signerCapability adapts the store's capability rows to the signer's Capability, under this replica's id (the
// one its database label carries).
type signerCapability struct {
	s       store.AuditSignerCapabilities
	replica string
}

func (c signerCapability) Announce(ctx context.Context, algSet string) error {
	return c.s.AnnounceAuditSigner(ctx, c.replica, algSet)
}

func (c signerCapability) AllHybrid(ctx context.Context, fresh time.Duration) (all, starting bool, err error) {
	return c.s.AuditSignersAllHybrid(ctx, fresh, []string{auditreceipt.AlgHybrid, auditsign.CapNone})
}

// checkpointStore adapts the Postgres store to the signer's Store.
type checkpointStore struct{ s store.AuditCheckpointer }

func (c checkpointStore) ChainHead(ctx context.Context) (int64, string, error) {
	return c.s.AuditChainHead(ctx)
}

func (c checkpointStore) Range(ctx context.Context, afterSeq int64, afterHash string, max int) ([]auditsign.Row, int64, error) {
	rows, hw, err := c.s.AuditCheckpointRange(ctx, afterSeq, afterHash, max)
	var br *store.AuditCheckpointBreak
	if errors.As(err, &br) {
		return nil, 0, &auditsign.ChainBreak{Seq: br.Seq, Reason: br.Reason}
	}
	if err != nil {
		return nil, 0, err
	}
	out := make([]auditsign.Row, len(rows))
	for i, r := range rows {
		out[i] = auditsign.Row{Seq: r.Seq, RowHash: r.RowHash}
	}
	return out, hw, nil
}

func (c checkpointStore) Insert(ctx context.Context, cp auditsign.Checkpoint) (auditsign.Checkpoint, error) {
	existing, err := c.s.InsertAuditCheckpoint(ctx, store.AuditCheckpoint{
		SeqLo: cp.SeqLo, SeqHi: cp.SeqHi, Kid: cp.Kid, Statement: cp.Statement, Signature: cp.Signature,
		AlgSet: cp.AlgSet, SignatureMLDSA: cp.SignatureMLDSA,
	})
	if errors.Is(err, store.ErrAuditCheckpointExists) {
		return fromStored(existing), auditsign.ErrExists
	}
	return auditsign.Checkpoint{}, err
}

func (c checkpointStore) Latest(ctx context.Context) (auditsign.Checkpoint, bool, error) {
	cp, found, err := c.s.LatestAuditCheckpoint(ctx)
	return fromStored(cp), found, err
}

func (c checkpointStore) EventSeq(ctx context.Context, id uuid.UUID, afterSeq int64) (int64, bool, error) {
	rows, err := c.s.AuditReceiptRows(ctx, []uuid.UUID{id}, nil, afterSeq, 1)
	if err != nil || len(rows) == 0 {
		return 0, false, err
	}
	return rows[0].Seq, true, nil
}

func fromStored(c store.AuditCheckpoint) auditsign.Checkpoint {
	return auditsign.Checkpoint{SeqLo: c.SeqLo, SeqHi: c.SeqHi, Kid: c.Kid, Statement: c.Statement, Signature: c.Signature,
		AlgSet: c.AlgSet, SignatureMLDSA: c.SignatureMLDSA}
}
