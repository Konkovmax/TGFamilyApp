// Package auth проверяет initData — строку, которую Telegram передаёт Mini App при запуске.
//
// Страница отправляет её на сервер в заголовке "Authorization: tma <initData>".
// Сервер пересчитывает подпись токеном бота и только после этого верит,
// что запрос пришёл от этого пользователя Telegram.
// Алгоритм: https://core.telegram.org/bots/webapps#validating-data-received-via-the-mini-app
package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// User — пользователь Telegram из initData (только нужные нам поля).
type User struct {
	ID           int64  `json:"id"`
	FirstName    string `json:"first_name"`
	LastName     string `json:"last_name,omitempty"`
	Username     string `json:"username,omitempty"`
	LanguageCode string `json:"language_code,omitempty"`
}

// InitData — проверенные данные запуска.
type InitData struct {
	User     User
	AuthDate time.Time
}

var (
	ErrNoHash  = errors.New("initData: нет поля hash")
	ErrBadHash = errors.New("initData: подпись не совпала")
	ErrExpired = errors.New("initData: данные устарели, открой приложение заново")
	ErrNoUser  = errors.New("initData: нет пользователя")
)

// Validator проверяет initData для одного бота.
type Validator struct {
	secret []byte
	maxAge time.Duration
	now    func() time.Time
}

// NewValidator готовит секретный ключ: HMAC-SHA256(ключ "WebAppData", сообщение = токен бота).
// maxAge — сколько времени после открытия приложения принимаем его initData (0 — без ограничения).
func NewValidator(botToken string, maxAge time.Duration) *Validator {
	m := hmac.New(sha256.New, []byte("WebAppData"))
	m.Write([]byte(botToken))
	return &Validator{secret: m.Sum(nil), maxAge: maxAge, now: time.Now}
}

// Validate проверяет подпись и срок, затем достаёт пользователя.
func (v *Validator) Validate(raw string) (InitData, error) {
	vals, err := url.ParseQuery(raw)
	if err != nil {
		return InitData{}, fmt.Errorf("initData: %w", err)
	}
	hash := vals.Get("hash")
	if hash == "" {
		return InitData{}, ErrNoHash
	}
	got, err := hex.DecodeString(hash)
	if err != nil {
		return InitData{}, ErrBadHash
	}

	// С Bot API 8.0 в initData есть ещё поле signature (для проверки сторонними сервисами).
	// В описаниях встречается и вариант, где оно входит в строку для HMAC, и где исключается,
	// поэтому принимаем оба. Это безопасно: без токена бота правильный HMAC не подделать.
	ok := hmac.Equal(v.sign(vals, "hash"), got)
	if !ok && vals.Has("signature") {
		ok = hmac.Equal(v.sign(vals, "hash", "signature"), got)
	}
	if !ok {
		return InitData{}, ErrBadHash
	}

	sec, err := strconv.ParseInt(vals.Get("auth_date"), 10, 64)
	if err != nil {
		return InitData{}, fmt.Errorf("initData: auth_date: %w", err)
	}
	authDate := time.Unix(sec, 0)
	if v.maxAge > 0 && v.now().Sub(authDate) > v.maxAge {
		return InitData{}, ErrExpired
	}

	var u User
	if err := json.Unmarshal([]byte(vals.Get("user")), &u); err != nil || u.ID == 0 {
		return InitData{}, ErrNoUser
	}
	return InitData{User: u, AuthDate: authDate}, nil
}

// sign строит data-check-string (все поля, кроме skip, по алфавиту, "key=value" через \n)
// и считает от неё HMAC-SHA256 секретным ключом.
func (v *Validator) sign(vals url.Values, skip ...string) []byte {
	keys := make([]string, 0, len(vals))
	for k := range vals {
		if !slices.Contains(skip, k) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)

	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(vals.Get(k))
	}
	m := hmac.New(sha256.New, v.secret)
	m.Write([]byte(b.String()))
	return m.Sum(nil)
}
