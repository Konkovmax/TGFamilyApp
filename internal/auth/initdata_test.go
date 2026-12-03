package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

const testToken = "123456:TEST-token"

// makeInitData подписывает поля так же, как это делает Telegram (написано независимо от sign()).
func makeInitData(t *testing.T, fields map[string]string, includeInHMAC func(k string) bool) string {
	t.Helper()
	secret := hmac.New(sha256.New, []byte("WebAppData"))
	secret.Write([]byte(testToken))

	var keys []string
	for k := range fields {
		if includeInHMAC(k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var lines []string
	for _, k := range keys {
		lines = append(lines, k+"="+fields[k])
	}
	m := hmac.New(sha256.New, secret.Sum(nil))
	m.Write([]byte(strings.Join(lines, "\n")))

	q := url.Values{}
	for k, v := range fields {
		q.Set(k, v)
	}
	q.Set("hash", hex.EncodeToString(m.Sum(nil)))
	return q.Encode()
}

func baseFields(authDate time.Time) map[string]string {
	return map[string]string{
		"query_id":  "AAH-test",
		"user":      `{"id":42,"first_name":"Макс","username":"max"}`,
		"auth_date": strconv.FormatInt(authDate.Unix(), 10),
	}
}

func all(string) bool { return true }

func TestValidateOK(t *testing.T) {
	v := NewValidator(testToken, 24*time.Hour)
	raw := makeInitData(t, baseFields(time.Now()), all)

	d, err := v.Validate(raw)
	if err != nil {
		t.Fatalf("ожидали успех, получили %v", err)
	}
	if d.User.ID != 42 || d.User.FirstName != "Макс" {
		t.Fatalf("неверный пользователь: %+v", d.User)
	}
}

func TestValidateSignatureVariants(t *testing.T) {
	v := NewValidator(testToken, 24*time.Hour)
	f := baseFields(time.Now())
	f["signature"] = "some-ed25519-signature"

	withSig := makeInitData(t, f, all)
	withoutSig := makeInitData(t, f, func(k string) bool { return k != "signature" })

	if _, err := v.Validate(withSig); err != nil {
		t.Errorf("signature в строке проверки: %v", err)
	}
	if _, err := v.Validate(withoutSig); err != nil {
		t.Errorf("signature вне строки проверки: %v", err)
	}
}

func TestValidateTampered(t *testing.T) {
	v := NewValidator(testToken, 24*time.Hour)
	raw := makeInitData(t, baseFields(time.Now()), all)
	// Подменяем id пользователя — подпись должна перестать сходиться.
	tampered := strings.Replace(raw, "42", "43", 1)

	if _, err := v.Validate(tampered); !errors.Is(err, ErrBadHash) {
		t.Fatalf("ожидали ErrBadHash, получили %v", err)
	}
}

func TestValidateWrongToken(t *testing.T) {
	v := NewValidator("other:token", 24*time.Hour)
	raw := makeInitData(t, baseFields(time.Now()), all)
	if _, err := v.Validate(raw); !errors.Is(err, ErrBadHash) {
		t.Fatalf("ожидали ErrBadHash, получили %v", err)
	}
}

func TestValidateExpired(t *testing.T) {
	v := NewValidator(testToken, time.Hour)
	raw := makeInitData(t, baseFields(time.Now().Add(-2*time.Hour)), all)
	if _, err := v.Validate(raw); !errors.Is(err, ErrExpired) {
		t.Fatalf("ожидали ErrExpired, получили %v", err)
	}
}

func TestValidateNoHash(t *testing.T) {
	v := NewValidator(testToken, time.Hour)
	if _, err := v.Validate("auth_date=1&user=%7B%7D"); !errors.Is(err, ErrNoHash) {
		t.Fatalf("ожидали ErrNoHash, получили %v", err)
	}
}
