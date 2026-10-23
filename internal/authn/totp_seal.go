package authn

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"strings"
)

// totpSealPrefix marks an envelope-encrypted authenticator seed. Legacy rows
// store the raw base32 secret and stay readable.
const totpSealPrefix = "e1."

// sealTOTPSecret envelope-encrypts a TOTP seed. A random data key encrypts the
// seed; that key is wrapped by a key derived from the session secret. Rotating
// the session secret makes stored seeds unreadable, which is the same outcome
// as invalidating sessions.
func sealTOTPSecret(sessionSecret, plaintext string) (string, error) {
	if plaintext == "" {
		return "", errors.New("authn: empty totp secret")
	}
	kek := totpKEK(sessionSecret)
	dek := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, dek); err != nil {
		return "", err
	}
	wrapped, err := aesGCMSeal(kek, dek)
	if err != nil {
		return "", err
	}
	body, err := aesGCMSeal(dek, []byte(plaintext))
	if err != nil {
		return "", err
	}
	return totpSealPrefix +
		base64.RawURLEncoding.EncodeToString(wrapped) + "." +
		base64.RawURLEncoding.EncodeToString(body), nil
}

// openTOTPSecret reverses sealTOTPSecret. Values without the envelope prefix
// are returned unchanged so authenticators enrolled before encryption still verify.
func openTOTPSecret(sessionSecret, stored string) (string, error) {
	if !strings.HasPrefix(stored, totpSealPrefix) {
		return stored, nil
	}
	wrapB64, bodyB64, ok := strings.Cut(stored[len(totpSealPrefix):], ".")
	if !ok || wrapB64 == "" || bodyB64 == "" {
		return "", errors.New("authn: malformed totp envelope")
	}
	wrapped, err := base64.RawURLEncoding.DecodeString(wrapB64)
	if err != nil {
		return "", err
	}
	body, err := base64.RawURLEncoding.DecodeString(bodyB64)
	if err != nil {
		return "", err
	}
	dek, err := aesGCMOpen(totpKEK(sessionSecret), wrapped)
	if err != nil {
		return "", err
	}
	plain, err := aesGCMOpen(dek, body)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func (s *Service) sessionSecret() string {
	if s == nil || s.cfg == nil {
		return ""
	}
	return s.cfg.SessionSecret
}

func (s *Service) sealTOTP(plain string) (string, error) {
	return sealTOTPSecret(s.sessionSecret(), plain)
}

func (s *Service) openTOTP(stored string) (string, error) {
	return openTOTPSecret(s.sessionSecret(), stored)
}

func totpKEK(sessionSecret string) []byte {
	mac := hmac.New(sha256.New, []byte(sessionSecret))
	_, _ = mac.Write([]byte("quikticket-totp-kek-v1"))
	return mac.Sum(nil)
}

func aesGCMSeal(key, plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, plaintext, nil), nil
}

func aesGCMOpen(key, blob []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	ns := gcm.NonceSize()
	if len(blob) < ns {
		return nil, errors.New("authn: totp envelope is truncated")
	}
	return gcm.Open(nil, blob[:ns], blob[ns:], nil)
}
