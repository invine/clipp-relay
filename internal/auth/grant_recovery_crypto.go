package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/url"
)

const (
	recoveryGrantType      = "clipp_recover_login_grant"
	recoveryExchangeField  = "recovery_exchange_id"
	recoverySecretField    = "recovery_secret"
	recoveryProofField     = "recovery_proof"
	recoveryDeviceKeyField = "recovery_device_key"
)

type grantRecoveryAttempt struct {
	exchange, secretDigest, proof, sourceDigest [32]byte
	deviceKey                                   []byte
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

func prepareGrantRecovery(form url.Values, exchange, secret [32]byte, deviceKey *ecdh.PublicKey) grantRecoveryAttempt {
	mac := hmac.New(sha256.New, secret[:])
	_, _ = mac.Write([]byte("clipp-login-grant-recovery-v2:" + form.Get(recoveryExchangeField)))

	// Bind exact retries to all of the ordinary, already validated form
	// parameters. Nothing from the original form goes into durable storage.
	source := make(url.Values, len(form)-2)
	for key, values := range form {
		if key != recoveryExchangeField && key != recoverySecretField {
			source[key] = values
		}
	}
	attempt := grantRecoveryAttempt{exchange: exchange, secretDigest: sha256.Sum256(secret[:]), sourceDigest: sha256.Sum256([]byte(source.Encode())), deviceKey: deviceKey.Bytes()}
	copy(attempt.proof[:], mac.Sum(nil))
	return attempt
}

func recoveryCipher(relayKey, proof [32]byte) (cipher.AEAD, error) {
	key, err := hkdf.Key(sha256.New, relayKey[:], proof[:], "clipp-login-grant-storage-v2", 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func sealRecoveryTokens(relayKey, exchange, proof [32]byte, tokens recoveryTokens) ([]byte, error) {
	codec, err := recoveryCipher(relayKey, proof)
	if err != nil {
		return nil, err
	}
	plaintext, err := json.Marshal(tokens)
	if err != nil {
		return nil, err
	}
	return codec.Seal(nil, nil, plaintext, exchange[:]), nil
}

func openRecoveryTokens(relayKey, exchange, proof [32]byte, sealed []byte) (recoveryTokens, error) {
	var tokens recoveryTokens
	codec, err := recoveryCipher(relayKey, proof)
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

type deviceRecoveryTokens struct {
	recoveryTokens
	TokenType string `json:"token_type"`
	ExpiresIn int64  `json:"expires_in"`
}

type deviceRecoveryEnvelope struct {
	PublicKey string `json:"recovery_public_key"`
	Sealed    string `json:"recovery_sealed_response"`
}

func deviceRecoveryCipher(shared []byte, exchange [32]byte) (cipher.AEAD, error) {
	key, err := hkdf.Key(sha256.New, shared, exchange[:], "clipp-login-grant-device-response-v2", 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// Only the private key stored alongside the grant on the client can open the
// response. An intercepted recovery request can obtain only fresh ciphertext.
func encryptDeviceRecovery(exchange [32]byte, deviceKey []byte, tokens deviceRecoveryTokens) (deviceRecoveryEnvelope, error) {
	var result deviceRecoveryEnvelope
	publicKey, err := ecdh.P256().NewPublicKey(deviceKey)
	if err != nil {
		return result, err
	}
	ephemeral, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return result, err
	}
	shared, err := ephemeral.ECDH(publicKey)
	if err != nil {
		return result, err
	}
	codec, err := deviceRecoveryCipher(shared, exchange)
	if err != nil {
		return result, err
	}
	plaintext, err := json.Marshal(tokens)
	if err != nil {
		return result, err
	}
	return deviceRecoveryEnvelope{
		PublicKey: base64.RawURLEncoding.EncodeToString(ephemeral.PublicKey().Bytes()),
		Sealed:    base64.RawURLEncoding.EncodeToString(codec.Seal(nil, nil, plaintext, exchange[:])),
	}, nil
}
