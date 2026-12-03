package postgres

import (
	"context"
	"errors"

	"clipp-relay/internal/persistence"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

func (t *transaction) RecoveryOwner(ctx context.Context, exchange [32]byte) (persistence.RefreshOwner, []byte, error) {
	var owner persistence.RefreshOwner
	var proof []byte
	err := t.tx.QueryRow(ctx, `SELECT g.account_id::text,a.subject,g.id::text,g.credential_generation,
		CASE WHEN g.recovery_exchange_id=f.recovery_exchange_id THEN g.recovery_proof_digest END
		FROM public.native_refresh_generations f JOIN public.native_login_grants g ON g.id=f.grant_id
		JOIN public.accounts a ON a.id=g.account_id WHERE f.recovery_exchange_id=$1`, exchange[:]).
		Scan(&owner.AccountID, &owner.Subject, &owner.GrantID, &owner.Generation, &proof)
	if errors.Is(err, pgx.ErrNoRows) {
		return persistence.RefreshOwner{}, nil, persistence.ErrInvalidCredential
	}
	if err != nil {
		return persistence.RefreshOwner{}, nil, unavailable(err)
	}
	return owner, proof, nil
}

func (t *transaction) LockLoginGrantRecovery(ctx context.Context, grantID string) (persistence.LoginGrantRecovery, error) {
	var recovery persistence.LoginGrantRecovery
	var expiry pgtype.Timestamptz
	err := t.tx.QueryRow(ctx, `SELECT g.client_type,
		(g.terminated_at IS NULL AND g.idle_expires_at>clock_timestamp() AND g.absolute_expires_at>clock_timestamp()
		 AND a.status='Active' AND NOT a.recovery_review_hold AND a.credential_generation=g.credential_generation),
		g.recovery_secret_digest,g.recovery_exchange_id,g.recovery_source_digest,g.recovery_proof_digest,
		g.recovery_sealed_tokens,g.recovery_access_expires_at
		FROM public.native_login_grants g JOIN public.accounts a ON a.id=g.account_id
		WHERE g.id=$1 FOR UPDATE OF g`, grantID).
		Scan(&recovery.ClientType, &recovery.Active, &recovery.SecretDigest, &recovery.ExchangeID, &recovery.SourceDigest,
			&recovery.ProofDigest, &recovery.SealedTokens, &expiry)
	if errors.Is(err, pgx.ErrNoRows) {
		return persistence.LoginGrantRecovery{}, persistence.ErrInvalidCredential
	}
	if err != nil {
		return persistence.LoginGrantRecovery{}, unavailable(err)
	}
	if expiry.Valid {
		recovery.AccessExpiresAt = expiry.Time
	}
	return recovery, nil
}

func (t *transaction) StoreLoginGrantRecovery(ctx context.Context, grantID string, recovery persistence.LoginGrantRecovery) error {
	tag, err := t.tx.Exec(ctx, `WITH receipt AS (
		UPDATE public.native_refresh_generations f SET recovery_exchange_id=$3 FROM public.native_login_grants current_grant
		WHERE current_grant.id=$1 AND f.grant_id=current_grant.id AND f.generation=current_grant.current_refresh_generation
		AND f.consumed_at IS NULL AND (f.recovery_exchange_id IS NULL OR f.recovery_exchange_id=$3) RETURNING f.grant_id
	)
	UPDATE public.native_login_grants g SET
		recovery_secret_digest=$2,recovery_exchange_id=$3,recovery_source_digest=$4,recovery_proof_digest=$5,
		recovery_sealed_tokens=$6,recovery_access_expires_at=$7
		WHERE id IN (SELECT grant_id FROM receipt) AND terminated_at IS NULL AND idle_expires_at>clock_timestamp() AND absolute_expires_at>clock_timestamp()
		AND (recovery_secret_digest IS NULL OR recovery_secret_digest=$2)
		AND EXISTS (SELECT 1 FROM public.accounts a WHERE a.id=g.account_id AND a.status='Active'
		  AND NOT a.recovery_review_hold AND a.credential_generation=g.credential_generation)`,
		grantID, recovery.SecretDigest, recovery.ExchangeID, recovery.SourceDigest, recovery.ProofDigest, recovery.SealedTokens, recovery.AccessExpiresAt)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "native_refresh_generations_recovery_exchange" {
		return persistence.ErrInvalidCredential
	}
	if err != nil {
		return unavailable(err)
	}
	if tag.RowsAffected() != 1 {
		return persistence.ErrInvalidCredential
	}
	return nil
}
