package persistence

import (
	"context"
	"time"
)

// RefreshOwner is the preliminary identity observation for a presented refresh
// credential. Callers acquire the account identity guard, then recheck authority.
type RefreshOwner struct {
	AccountID, Subject, GrantID string
	Generation                  int64
}

// RefreshCredential is the locked refresh row and grant projection used by
// Fosite. Expiry is evaluated by the database adapter.
type RefreshCredential struct {
	AccountID, GrantID, ClientType   string
	AccountGeneration, Generation    int64
	Consumed, Active                 bool
	IdleExpiresAt, AbsoluteExpiresAt time.Time
}

// RefreshTransaction owns every refresh read and write in one caller-owned
// transaction. Confirmation is a separate transaction on the admitted operation.
type RefreshTransaction interface {
	AuthorizationTransaction
	RefreshOwner(context.Context, [32]byte) (RefreshOwner, error)
	RecoveryOwner(context.Context, [32]byte) (RefreshOwner, []byte, error)
	LoadRefreshCredential(context.Context, [32]byte) (RefreshCredential, error)
	RotateRefreshCredential(context.Context, [32]byte, string) error
	RevokeRefreshGrant(context.Context, string) (string, error)
	DeleteGrantAccessTokens(context.Context, string) error
	ConfirmRefreshGrantRevoked(context.Context, string) (bool, error)
}

// RefreshOperation declares the persistence required by native refresh and
// replay reconciliation, sharing one admission lifetime across both scopes.
type RefreshOperation interface {
	Context() context.Context
	Close()
	BeginRefresh(context.Context) (RefreshTransaction, error)
}

// RefreshWork admits complete native refresh operations.
type RefreshWork interface {
	StartRefresh(context.Context) (RefreshOperation, error)
}

// LoginGrantRecovery joins the current authorization view with the single
// sealed recovery result retained for a Login Grant.
type LoginGrantRecovery struct {
	ClientType                                                        string
	Active, CanRecover                                                bool
	DeviceKey                                                         []byte
	SecretDigest, ExchangeID, SourceDigest, ProofDigest, SealedTokens []byte
	AccessExpiresAt                                                   time.Time
}
