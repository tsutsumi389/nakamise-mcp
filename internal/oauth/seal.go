package oauth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"
)

// sealer は、値を暗号にして相手に預ける。DBを持たずに、登録やログインの途中を続けるために使う。
type sealer struct{ aead cipher.AEAD }

// newSealer は、このサーバーの URL だけで使える鍵を作る。同じ値の secret を使う別のサーバーの値は開けない。
func newSealer(secret, url string) (*sealer, error) {
	if len(secret) < 32 {
		return nil, errors.New("SEAL_KEY は32文字以上にしてください")
	}
	key, err := hkdf.Key(sha256.New, []byte(secret), nil, "nakamise-mcp "+url, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &sealer{aead}, nil
}

type envelope struct {
	Expires int64           `json:"e"`
	Value   json.RawMessage `json:"v"`
}

var errSealed = errors.New("値が正しくないか、期限が切れています")

// seal は、v を purpose の用途だけで開ける値にする。
func (s *sealer) seal(purpose string, v any, expires time.Time) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	if b, err = json.Marshal(envelope{Expires: expires.Unix(), Value: b}); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(s.aead.Seal(nil, nil, b, []byte(purpose))), nil
}

// open は seal の値を v に戻し、期限を返す。
func (s *sealer) open(purpose, sealed string, v any) (time.Time, error) {
	b, err := base64.RawURLEncoding.DecodeString(sealed)
	if err != nil {
		return time.Time{}, errSealed
	}
	if b, err = s.aead.Open(nil, nil, b, []byte(purpose)); err != nil {
		return time.Time{}, errSealed
	}
	var e envelope
	if json.Unmarshal(b, &e) != nil {
		return time.Time{}, errSealed
	}
	expires := time.Unix(e.Expires, 0)
	if !time.Now().Before(expires) || json.Unmarshal(e.Value, v) != nil {
		return time.Time{}, errSealed
	}
	return expires, nil
}

func randomID() string { return rand.Text() }
