package auth_test

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"clipp-relay/internal/persistence"
)

func TestNativeLoginGrantRecoveryCapability(t *testing.T) {
	// This wire request goes through the main public handler, even when the
	// authentication service is backed by a disposable PostgreSQL fixture.
	_, _, _, _, _, handler := activeNativeFixture(t)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/oauth/token", nil))
	if response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != `{"login_grant_recovery":2}` || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("recovery capability returned HTTP %d, cache-control %q", response.Code, response.Header().Get("Cache-Control"))
	}
}

func TestNativeLoginGrantRecoversCommittedFirstRefreshAfterRestart(t *testing.T) {
	c, db, s, provider, cookie, handler := activeNativeFixture(t)
	const client = "android"
	verifier := strings.Repeat("a", 43)
	code := issueNativeCode(t, handler, s.Origin, cookie, client, c.PublicClients.AndroidRedirect, verifier, "native-recovery-existing-grant")
	access, predecessor := decodeNativeTokens(t, nativeTokenPost(t, handler, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {client}, "code": {code},
		"redirect_uri": {c.PublicClients.AndroidRedirect}, "code_verifier": {verifier},
	}))
	grant, err := s.AuthenticateRelay(context.Background(), access)
	if err != nil {
		t.Fatal(err)
	}

	secret, exchange := recoveryMaterial()
	redeem := url.Values{
		"grant_type": {"refresh_token"}, "client_id": {client}, "refresh_token": {predecessor},
		"recovery_exchange_id": {exchange}, "recovery_secret": {base64.RawURLEncoding.EncodeToString(secret)},
		"recovery_device_key": {testRecoveryPublicKey(secret)},
	}
	recover := recoveryForm(client, exchange, secret)
	assertRecoveryStatus(t, nativeTokenPost(t, handler, recover), http.StatusNotFound, "exchange_not_found")
	_, successor := decodeNativeTokens(t, nativeTokenPost(t, handler, redeem))
	// Deliberately discard the committed response and recreate the HTTP service
	// against the same durable database.
	material, err := c.ReadMaterial()
	if err != nil {
		t.Fatal(err)
	}
	restarted := newTestServer(t, db.Pool, c, material, provider.endpoints())
	handler = restarted.NativeHandlerForTest(bytes.Repeat([]byte{0x73}, 32))
	for range 2 {
		recoveredAccess, recoveredRefresh := decodeDeviceRecovery(t, nativeTokenPost(t, handler, recover), exchange, secret)
		if recoveredRefresh != successor || recoveredRefresh == predecessor {
			t.Fatal("recovery returned a different refresh successor")
		}
		recoveredGrant, err := restarted.AuthenticateRelay(context.Background(), recoveredAccess)
		if err != nil || recoveredGrant.GrantID != grant.GrantID {
			t.Fatalf("recovery failed to authenticate on original grant: %v", err)
		}
	}
}

func recoveryMaterial() ([]byte, string) {
	secret, exchange := make([]byte, 32), make([]byte, 32)
	rand.Read(secret)
	rand.Read(exchange)
	return secret, base64.RawURLEncoding.EncodeToString(exchange)
}

func recoveryForm(client, exchange string, secret []byte) url.Values {
	proof := hmac.New(sha256.New, secret)
	_, _ = proof.Write([]byte("clipp-login-grant-recovery-v2:" + exchange))
	return url.Values{
		"grant_type": {"clipp_recover_login_grant"}, "client_id": {client},
		"recovery_exchange_id": {exchange}, "recovery_proof": {base64.RawURLEncoding.EncodeToString(proof.Sum(nil))},
	}
}

func TestNativeLoginGrantRecoversUnacknowledgedEnrollment(t *testing.T) {
	c, _, s, _, cookie, handler := activeNativeFixture(t)
	const client = "android"
	verifier := strings.Repeat("a", 43)
	code := issueNativeCode(t, handler, s.Origin, cookie, client, c.PublicClients.AndroidRedirect, verifier, "native-recovery-enroll-code")
	secret, exchange := recoveryMaterial()
	enroll := url.Values{
		"grant_type": {"authorization_code"}, "client_id": {client}, "code": {code},
		"redirect_uri": {c.PublicClients.AndroidRedirect}, "code_verifier": {verifier},
		"recovery_exchange_id": {exchange}, "recovery_secret": {base64.RawURLEncoding.EncodeToString(secret)},
		"recovery_device_key": {testRecoveryPublicKey(secret)},
	}
	recover := recoveryForm(client, exchange, secret)

	// A rollback and an unacknowledged commit share HTTP 503. Only the
	// authoritative recovery lookup can distinguish them.
	s.SetAuthorizationCommitHookForTest(func(context.Context, persistence.Transaction) error {
		return persistence.ErrUncertainCommit
	})
	assertRecoveryStatus(t, nativeTokenPost(t, handler, enroll), http.StatusServiceUnavailable, "invalid_grant")
	assertRecoveryStatus(t, nativeTokenPost(t, handler, recover), http.StatusNotFound, "exchange_not_found")
	s.SetAuthorizationCommitHookForTest(commitWithoutAcknowledgment)
	assertRecoveryStatus(t, nativeTokenPost(t, handler, enroll), http.StatusServiceUnavailable, "invalid_grant")
	s.SetAuthorizationCommitHookForTest(nil)
	assertRecoveryStatus(t, nativeTokenPost(t, handler, enroll), http.StatusConflict, "recovery_required")

	wrongVerifier := strings.Repeat("b", 43)
	enroll.Set("code_verifier", wrongVerifier)
	assertRecoveryStatus(t, nativeTokenPost(t, handler, enroll), http.StatusUnauthorized, "invalid_grant")

	s.SetCredentialCommitHookForTest(commitWithoutAcknowledgment)
	assertRecoveryStatus(t, nativeTokenPost(t, handler, recover), http.StatusServiceUnavailable, "invalid_grant")
	s.SetCredentialCommitHookForTest(nil)
	access, _ := decodeDeviceRecovery(t, nativeTokenPost(t, handler, recover), exchange, secret)
	if _, err := s.AuthenticateRelay(context.Background(), access); err != nil {
		t.Fatalf("recovered enrollment access refused: %v", err)
	}
}

func TestNativeLoginGrantRecoveryRejectsUnprovenRequestsAndPreservesLegacyReplay(t *testing.T) {
	c, _, s, _, cookie, handler := activeNativeFixture(t)
	const client = "android"
	verifier := strings.Repeat("a", 43)
	signIn := func(state string) ([]byte, string, string) {
		t.Helper()
		code := issueNativeCode(t, handler, s.Origin, cookie, client, c.PublicClients.AndroidRedirect, verifier, state)
		secret, exchange := recoveryMaterial()
		_, refresh := decodeNativeTokens(t, nativeTokenPost(t, handler, url.Values{
			"grant_type": {"authorization_code"}, "client_id": {client}, "code": {code},
			"redirect_uri": {c.PublicClients.AndroidRedirect}, "code_verifier": {verifier},
			"recovery_exchange_id": {exchange}, "recovery_secret": {base64.RawURLEncoding.EncodeToString(secret)},
			"recovery_device_key": {testRecoveryPublicKey(secret)},
		}))
		return secret, exchange, refresh
	}
	secret, enrollExchange, predecessor := signIn("native-recovery-proof-grant-one")
	otherSecret, otherExchange, _ := signIn("native-recovery-proof-grant-two")
	_, exchange := recoveryMaterial()
	initial := refreshRecoveryForm(client, predecessor, exchange, secret)
	wrongDevice := refreshRecoveryForm(client, predecessor, exchange, secret)
	wrongDevice.Set("recovery_device_key", testRecoveryPublicKey(otherSecret))
	assertRecoveryStatus(t, nativeTokenPost(t, handler, wrongDevice), http.StatusUnauthorized, "invalid_grant")
	access, successor := decodeNativeTokens(t, nativeTokenPost(t, handler, initial))
	intercepted := nativeTokenPost(t, handler, recoveryForm(client, exchange, secret))
	if strings.Contains(intercepted.Body.String(), successor) || strings.Contains(intercepted.Body.String(), access) {
		t.Fatal("replayed proof exposed plaintext credentials")
	}
	if _, err := openTestRecoveryEnvelope(intercepted, exchange, otherSecret); err == nil {
		t.Fatal("a different device opened a captured proof's recovery response")
	}
	assertRecoveryStatus(t, nativeTokenPost(t, handler, recoveryForm(client, enrollExchange, secret)), http.StatusUnauthorized, "invalid_grant")
	assertRecoveryStatus(t, nativeTokenPost(t, handler, recoveryForm(client, exchange, otherSecret)), http.StatusUnauthorized, "invalid_grant")
	assertRecoveryStatus(t, nativeTokenPost(t, handler, recoveryForm("extension", exchange, secret)), http.StatusUnauthorized, "invalid_grant")
	crossExchange := recoveryForm(client, otherExchange, otherSecret)
	crossExchange.Set("recovery_exchange_id", exchange)
	assertRecoveryStatus(t, nativeTokenPost(t, handler, crossExchange), http.StatusUnauthorized, "invalid_grant")
	if _, recovered := decodeDeviceRecovery(t, nativeTokenPost(t, handler, recoveryForm(client, exchange, secret)), exchange, secret); recovered != successor {
		t.Fatal("refused recoveries changed the successor")
	}
	// Legacy clients continue to rotate the current credential normally. A
	// credential-only replay of any consumed generation still revokes.
	legacy := url.Values{"grant_type": {"refresh_token"}, "client_id": {client}, "refresh_token": {successor}}
	legacyAccess, _ := decodeNativeTokens(t, nativeTokenPost(t, handler, legacy))
	assertRecoveryStatus(t, nativeTokenPost(t, handler, recoveryForm(client, exchange, secret)), http.StatusUnauthorized, "invalid_grant")
	if _, err := s.AuthenticateRelay(context.Background(), legacyAccess); err != nil {
		t.Fatalf("superseded exchange action invalidated the grant: %v", err)
	}
	assertRecoveryStatus(t, nativeTokenPost(t, handler, legacy), http.StatusUnauthorized, "invalid_grant")
	for _, token := range []string{access, legacyAccess} {
		if _, err := s.AuthenticateRelay(context.Background(), token); err == nil {
			t.Fatal("legacy replay left the owning grant authorized")
		}
	}
	assertRecoveryStatus(t, nativeTokenPost(t, handler, recoveryForm(client, exchange, secret)), http.StatusUnauthorized, "invalid_grant")
	decodeDeviceRecovery(t, nativeTokenPost(t, handler, recoveryForm(client, otherExchange, otherSecret)), otherExchange, otherSecret)
}

func TestNativeLoginGrantRecoveryAppliesCurrentGrantPolicy(t *testing.T) {
	for name, mutation := range map[string]string{
		"recovery deadline": "UPDATE public.native_login_grants SET recovery_deadline=clock_timestamp() WHERE id=$1",
		"idle expiry":       "UPDATE public.native_login_grants SET idle_expires_at=clock_timestamp() WHERE id=$1",
		"absolute expiry":   "UPDATE public.native_login_grants SET absolute_expires_at=clock_timestamp() WHERE id=$1",
		"grant revocation":  "UPDATE public.native_login_grants SET terminated_at=clock_timestamp() WHERE id=$1",
		"account hold":      "UPDATE public.accounts a SET recovery_review_hold=true FROM public.native_login_grants g WHERE g.account_id=a.id AND g.id=$1",
		"account suspended": "UPDATE public.accounts a SET status='Suspended' FROM public.native_login_grants g WHERE g.account_id=a.id AND g.id=$1",
	} {
		t.Run(name, func(t *testing.T) {
			c, db, s, _, cookie, handler := activeNativeFixture(t)
			const client = "android"
			verifier := strings.Repeat("a", 43)
			code := issueNativeCode(t, handler, s.Origin, cookie, client, c.PublicClients.AndroidRedirect, verifier, "native-recovery-policy-code")
			secret, exchange := recoveryMaterial()
			access, _ := decodeNativeTokens(t, nativeTokenPost(t, handler, url.Values{
				"grant_type": {"authorization_code"}, "client_id": {client}, "code": {code},
				"redirect_uri": {c.PublicClients.AndroidRedirect}, "code_verifier": {verifier},
				"recovery_exchange_id": {exchange}, "recovery_secret": {base64.RawURLEncoding.EncodeToString(secret)},
				"recovery_device_key": {testRecoveryPublicKey(secret)},
			}))
			ctx := context.Background()
			original, err := s.AuthenticateRelay(ctx, access)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = db.Pool.Exec(ctx, mutation, original.GrantID); err != nil {
				t.Fatal(err)
			}
			assertRecoveryStatus(t, nativeTokenPost(t, handler, recoveryForm(client, exchange, secret)), http.StatusUnauthorized, "invalid_grant")
			if name == "grant revocation" {
				var cleared bool
				if err := db.Pool.QueryRow(ctx, `SELECT recovery_sealed_tokens IS NULL AND recovery_secret_digest IS NULL
					AND recovery_proof_digest IS NULL AND recovery_device_key IS NULL AND recovery_deadline IS NULL FROM public.native_login_grants WHERE id=$1`, original.GrantID).Scan(&cleared); err != nil || !cleared {
					t.Fatalf("revoked grant retained recoverable material: %v", err)
				}
			}
		})
	}
}

func TestNativeLoginGrantRecoverySerializesConcurrentRequestsAndRenewsExpiredAccess(t *testing.T) {
	c, db, s, provider, cookie, handler := activeNativeFixture(t)
	const client = "android"
	verifier := strings.Repeat("a", 43)
	code := issueNativeCode(t, handler, s.Origin, cookie, client, c.PublicClients.AndroidRedirect, verifier, "native-recovery-racing-code")
	_, predecessor := decodeNativeTokens(t, nativeTokenPost(t, handler, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {client}, "code": {code},
		"redirect_uri": {c.PublicClients.AndroidRedirect}, "code_verifier": {verifier},
	}))
	material, err := c.ReadMaterial()
	if err != nil {
		t.Fatal(err)
	}
	other := newTestServer(t, db.Pool, c, material, provider.endpoints())
	otherHandler := other.NativeHandlerForTest(bytes.Repeat([]byte{0x73}, 32))
	requestBoth := func(form url.Values) []*httptest.ResponseRecorder {
		requests := make(chan *httptest.ResponseRecorder, 2)
		for _, target := range []http.Handler{handler, otherHandler} {
			go func() { requests <- nativeTokenPost(t, target, form) }()
		}
		return []*httptest.ResponseRecorder{<-requests, <-requests}
	}
	secret, exchange := recoveryMaterial()
	results := requestBoth(refreshRecoveryForm(client, predecessor, exchange, secret))
	if results[0].Code == http.StatusConflict {
		results[0], results[1] = results[1], results[0]
	}
	previousAccess, successor := decodeNativeTokens(t, results[0])
	assertRecoveryStatus(t, results[1], http.StatusConflict, "recovery_required")

	ctx := context.Background()
	original, err := s.AuthenticateRelay(ctx, previousAccess)
	if err != nil {
		t.Fatal(err)
	}
	var deadline time.Time
	if err = db.Pool.QueryRow(ctx, "SELECT recovery_deadline FROM public.native_login_grants WHERE id=$1", original.GrantID).Scan(&deadline); err != nil {
		t.Fatal(err)
	}
	if remaining := time.Until(deadline); remaining < 23*time.Hour || remaining > 24*time.Hour {
		t.Fatalf("unexpected recovery deadline: %v", remaining)
	}
	// Set both access expiration observations into the past without waiting
	// 15 minutes. The original refresh generation and deadlines stay live.
	if _, err = db.Pool.Exec(ctx, "UPDATE public.native_login_grants SET recovery_access_expires_at=clock_timestamp()-interval '1 minute' WHERE id=$1", original.GrantID); err != nil {
		t.Fatal(err)
	}
	results = requestBoth(recoveryForm(client, exchange, secret))
	renewedAccess, recovered := decodeDeviceRecovery(t, results[0], exchange, secret)
	repeatedAccess, repeated := decodeDeviceRecovery(t, results[1], exchange, secret)
	if previousAccess == renewedAccess || renewedAccess != repeatedAccess || successor != recovered || successor != repeated {
		t.Fatal("overlapping recoveries did not return one fresh access token with the original successor")
	}
	var after time.Time
	if err = db.Pool.QueryRow(ctx, "SELECT recovery_deadline FROM public.native_login_grants WHERE id=$1", original.GrantID).Scan(&after); err != nil || !after.Equal(deadline) {
		t.Fatalf("access renewal changed the recovery deadline: %v", err)
	}
	current, err := other.AuthenticateRelay(ctx, renewedAccess)
	if err != nil || current.GrantID != original.GrantID {
		t.Fatalf("recovered access failed original grant authorization: %v", err)
	}
}

func commitWithoutAcknowledgment(ctx context.Context, tx persistence.Transaction) error {
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	return persistence.ErrUncertainCommit
}

func assertRecoveryStatus(t *testing.T, response *httptest.ResponseRecorder, want int, code string) {
	t.Helper()
	if response.Code != want || !strings.Contains(response.Body.String(), `"error":"`+code+`"`) {
		t.Fatalf("recovery returned HTTP %d, want %d with %q", response.Code, want, code)
	}
}

func refreshRecoveryForm(client, token, exchange string, secret []byte) url.Values {
	return url.Values{
		"grant_type": {"refresh_token"}, "client_id": {client}, "refresh_token": {token},
		"recovery_exchange_id": {exchange}, "recovery_secret": {base64.RawURLEncoding.EncodeToString(secret)},
		"recovery_device_key": {testRecoveryPublicKey(secret)},
	}
}

// Deterministic key fixtures keep the test forms small. Production keys are
// generated independently from the recovery secret and only the public key travels.
func testRecoveryPrivateKey(secret []byte) *ecdh.PrivateKey {
	raw := sha256.Sum256(append([]byte("test-recovery-device:"), secret...))
	key, err := ecdh.P256().NewPrivateKey(raw[:])
	if err != nil {
		panic(err)
	}
	return key
}

func testRecoveryPublicKey(secret []byte) string {
	return base64.RawURLEncoding.EncodeToString(testRecoveryPrivateKey(secret).PublicKey().Bytes())
}

func openTestRecoveryEnvelope(response *httptest.ResponseRecorder, exchange string, secret []byte) ([]byte, error) {
	var result struct {
		PublicKey string `json:"recovery_public_key"`
		Sealed    string `json:"recovery_sealed_response"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		return nil, err
	}
	rawPublic, err := base64.RawURLEncoding.DecodeString(result.PublicKey)
	if err != nil {
		return nil, err
	}
	pub, err := ecdh.P256().NewPublicKey(rawPublic)
	if err != nil {
		return nil, err
	}
	shared, err := testRecoveryPrivateKey(secret).ECDH(pub)
	if err != nil {
		return nil, err
	}
	exchangeBytes, err := base64.RawURLEncoding.DecodeString(exchange)
	if err != nil {
		return nil, err
	}
	key, err := hkdf.Key(sha256.New, shared, exchangeBytes, "clipp-login-grant-device-response-v2", 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	sealed, err := base64.RawURLEncoding.DecodeString(result.Sealed)
	if err != nil {
		return nil, err
	}
	return gcm.Open(nil, nil, sealed, exchangeBytes)
}

func decodeDeviceRecovery(t *testing.T, response *httptest.ResponseRecorder, exchange string, secret []byte) (string, string) {
	t.Helper()
	if response.Code != http.StatusOK {
		t.Fatalf("device recovery returned HTTP %d", response.Code)
	}
	body, err := openTestRecoveryEnvelope(response, exchange, secret)
	if err != nil {
		t.Fatalf("could not decrypt recovery: %v", err)
	}
	decoded := httptest.NewRecorder()
	_, _ = decoded.Write(body)
	return decodeNativeTokens(t, decoded)
}
