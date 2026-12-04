package auth

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"clipp-relay/internal/auth/issuer"
	"clipp-relay/internal/persistence"
	"github.com/ory/fosite"
)

func (s *Server) nativeRecoveryCapability(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" || r.Header.Get("Authorization") != "" {
		s.oauthError(w, http.StatusBadRequest)
		return
	}
	if s.nativeIssuer == nil || s.authorization == nil || s.refresh == nil || s.grantRevoked == nil || s.grantRevocationFallback == nil || s.grantRevocationComplete == nil {
		s.oauthError(w, http.StatusServiceUnavailable)
		return
	}
	writeRecoveryResponse(w, http.StatusOK, map[string]int{"login_grant_recovery": 2})
}

func writeRecoveryResponse(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func recoveryRequired(w http.ResponseWriter) {
	writeRecoveryResponse(w, http.StatusConflict, map[string]string{"error": "recovery_required"})
}

func recoveryAttemptMatches(recovery persistence.LoginGrantRecovery, attempt grantRecoveryAttempt) bool {
	return recovery.Active && recovery.CanRecover && bytes.Equal(recovery.ExchangeID, attempt.exchange[:]) &&
		hmac.Equal(recovery.SecretDigest, attempt.secretDigest[:]) &&
		hmac.Equal(recovery.SourceDigest, attempt.sourceDigest[:])
}

func (s *Server) storeRecoverableResult(ctx context.Context, tx persistence.AuthorizationTransaction, grantID string, attempt grantRecoveryAttempt, request fosite.AccessRequester, response fosite.AccessResponder) error {
	refresh, _ := response.GetExtra("refresh_token").(string)
	tokens := recoveryTokens{Access: response.GetAccessToken(), Refresh: refresh}
	expiry := request.GetSession().GetExpiresAt(fosite.AccessToken)
	if tokens.Access == "" || tokens.Refresh == "" || expiry.IsZero() {
		return errors.New("native token response is incomplete")
	}
	sealed, err := sealRecoveryTokens(s.nativeRecoveryKey, attempt.exchange, attempt.proof, tokens)
	if err != nil {
		return err
	}
	proofDigest := sha256.Sum256(attempt.proof[:])
	return tx.StoreLoginGrantRecovery(ctx, grantID, persistence.LoginGrantRecovery{
		SecretDigest: attempt.secretDigest[:], SourceDigest: attempt.sourceDigest[:], DeviceKey: attempt.deviceKey,
		ExchangeID: attempt.exchange[:], ProofDigest: proofDigest[:], SealedTokens: sealed, AccessExpiresAt: expiry,
	})
}

func (s *Server) recoveryPersistenceError(w http.ResponseWriter, err error) {
	if errors.Is(err, persistence.ErrInvalidCredential) {
		s.oauthError(w, http.StatusUnauthorized)
	} else {
		s.oauthError(w, http.StatusServiceUnavailable)
	}
}

func (s *Server) nativeRecoverGrant(w http.ResponseWriter, r *http.Request, client issuer.ClientType, exchange, proof [32]byte) {
	op, err := s.refresh.StartRefresh(r.Context())
	if err != nil {
		s.oauthError(w, http.StatusServiceUnavailable)
		return
	}
	defer op.Close()
	ctx := op.Context()
	lookup, err := beginRefreshTransaction(op)
	if err != nil {
		s.oauthError(w, http.StatusServiceUnavailable)
		return
	}
	owner, expectedProof, err := lookup.RecoveryOwner(ctx, exchange)
	if err != nil {
		_ = lookup.Rollback(ctx)
		if errors.Is(err, persistence.ErrInvalidCredential) {
			writeRecoveryResponse(w, http.StatusNotFound, map[string]string{"error": "exchange_not_found"})
			return
		}
		s.oauthError(w, http.StatusServiceUnavailable)
		return
	}
	if err = lookup.Commit(ctx); err != nil {
		s.oauthError(w, http.StatusServiceUnavailable)
		return
	}
	proofDigest := sha256.Sum256(proof[:])
	if !hmac.Equal(expectedProof, proofDigest[:]) {
		s.oauthError(w, http.StatusUnauthorized)
		return
	}

	guard := s.identityGuard(s.identityKey(owner.Subject))
	if !lockIdentity(ctx, guard) {
		s.oauthError(w, http.StatusServiceUnavailable)
		return
	}
	defer guard.Unlock()
	if !s.allowAccount(owner.Subject) {
		s.oauthError(w, http.StatusTooManyRequests)
		return
	}

	tx, err := beginRefreshTransaction(op)
	if err != nil {
		s.oauthError(w, http.StatusServiceUnavailable)
		return
	}
	defer tx.Rollback(ctx)
	account, err := tx.LockAccountAuthorization(ctx, owner.AccountID)
	if err != nil {
		s.recoveryPersistenceError(w, err)
		return
	}
	if account.Status != "Active" || account.Generation != owner.Generation {
		s.oauthError(w, http.StatusUnauthorized)
		return
	}
	recovery, err := tx.LockLoginGrantRecovery(ctx, owner.GrantID)
	if err != nil {
		s.recoveryPersistenceError(w, err)
		return
	}
	if !recovery.Active || !recovery.CanRecover || recovery.ClientType != string(client) ||
		!bytes.Equal(recovery.ExchangeID, exchange[:]) || !hmac.Equal(recovery.ProofDigest, proofDigest[:]) {
		s.oauthError(w, http.StatusUnauthorized)
		return
	}
	tokens, err := openRecoveryTokens(s.nativeRecoveryKey, exchange, proof, recovery.SealedTokens)
	if err != nil {
		s.oauthError(w, http.StatusServiceUnavailable)
		return
	}
	if time.Until(recovery.AccessExpiresAt) < time.Second {
		tokens.Access, recovery.AccessExpiresAt, err = s.nativeIssuer.IssueRecoveryAccess(ctx, tx, owner.GrantID)
		if err != nil {
			s.recoveryPersistenceError(w, err)
			return
		}
		recovery.SealedTokens, err = sealRecoveryTokens(s.nativeRecoveryKey, exchange, proof, tokens)
		if err != nil {
			s.oauthError(w, http.StatusServiceUnavailable)
			return
		}
		if err = tx.StoreLoginGrantRecovery(ctx, owner.GrantID, recovery); err != nil {
			s.recoveryPersistenceError(w, err)
			return
		}
	}
	result, err := encryptDeviceRecovery(exchange, recovery.DeviceKey, deviceRecoveryTokens{
		recoveryTokens: tokens, TokenType: "Bearer", ExpiresIn: max(0, int64(time.Until(recovery.AccessExpiresAt)/time.Second)),
	})
	if err != nil {
		s.oauthError(w, http.StatusServiceUnavailable)
		return
	}
	if err = s.commitRefreshTx(ctx, tx); err != nil {
		markDiagnostic(r, "uncertain", "commit_unconfirmed")
		s.oauthError(w, http.StatusServiceUnavailable)
		return
	}
	writeRecoveryResponse(w, http.StatusOK, result)
}
