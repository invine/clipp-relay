package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/url"
)

const (
	recoveryGrantType     = "clipp_recover_login_grant"
	recoveryExchangeField = "recovery_exchange_id"
	recoverySecretField   = "recovery_secret"
	recoveryProofField    = "recovery_proof"
)

type grantRecoveryAttempt struct {
	exchange, secretDigest, proof, sourceDigest [32]byte
}

type recoveryTokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
}

func recoveryBytes(encoded string) ([32]byte, bool) {
	var out [32]byte
	if len(encoded) != base64.RawURLEncoding.EncodedLen(len(out)) {
		return out, false
	}
	n, err := base64.RawURLEncoding.Strict().Decode(out[:], []byte(encoded))
	return out, err == nil && n == len(out)
}

func prepareGrantRecovery(form url.Values, exchange, secret [32]byte) grantRecoveryAttempt {
	mac := hmac.New(sha256.New, secret[:])
	_, _ = mac.Write([]byte("clipp-login-grant-recovery-v1:" + form.Get(recoveryExchangeField)))

	// Bind exact retries to all of the ordinary, already validated form
	// parameters. Nothing from the original form goes into durable storage.
	source := make(url.Values, len(form)-2)
	for key, values := range form {
		if key != recoveryExchangeField && key != recoverySecretField {
			source[key] = values
		}
	}
	attempt := grantRecoveryAttempt{exchange: exchange, secretDigest: sha256.Sum256(secret[:]), sourceDigest: sha256.Sum256([]byte(source.Encode()))}
	copy(attempt.proof[:], mac.Sum(nil))
	return attempt
}

func recoveryCipher(proof [32]byte) (cipher.AEAD, error) {
	mac := hmac.New(sha256.New, proof[:])
	_, _ = mac.Write([]byte("clipp-login-grant-response-v1"))
	block, err := aes.NewCipher(mac.Sum(nil))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func sealRecoveryTokens(exchange, proof [32]byte, tokens recoveryTokens) ([]byte, error) {
	codec, err := recoveryCipher(proof)
	if err != nil {
		return nil, err
	}
	plaintext, err := json.Marshal(tokens)
	if err != nil {
		return nil, err
	}
	return codec.Seal(nil, nil, plaintext, exchange[:]), nil
}

func openRecoveryTokens(exchange, proof [32]byte, sealed []byte) (recoveryTokens, error) {
	var tokens recoveryTokens
	codec, err := recoveryCipher(proof)
	if err != nil {
		return tokens, err
	}
	plaintext, err := codec.Open(nil, nil, sealed, exchange[:])
	if err != nil {
		return tokens, err
	}
	err = json.Unmarshal(plaintext, &tokens)
	return tokens, err
}
