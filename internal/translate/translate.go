// Package translate — перевод RU ↔ EN через внешние сервисы.
//
// По умолчанию MyMemory: бесплатно, без регистрации, но с дневным лимитом
// (с email в параметре de лимит выше). Если задан ключ DeepL — используется DeepL.
package translate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Translator переводит текст с языка from на язык to ("ru" или "en").
type Translator interface {
	Translate(ctx context.Context, text, from, to string) (string, error)
	Name() string
}

// ErrQuota — дневной или месячный лимит исчерпан.
var ErrQuota = errors.New("лимит переводов исчерпан")

// HasCyrillic — есть ли в тексте русские буквы.
func HasCyrillic(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Cyrillic, r) {
			return true
		}
	}
	return false
}

// matchCase: если исходный текст начинался со строчной буквы, делаем так же в переводе
// (переводчики любят начинать с заглавной: «молоко» → «Milk»).
func matchCase(src, dst string) string {
	dst = strings.TrimSpace(dst)
	r, _ := utf8.DecodeRuneInString(src)
	d, size := utf8.DecodeRuneInString(dst)
	if unicode.IsLower(r) && unicode.IsUpper(d) {
		return string(unicode.ToLower(d)) + dst[size:]
	}
	return dst
}

// ---------- MyMemory ----------

// MyMemory — https://mymemory.translated.net/doc/spec.php
type MyMemory struct {
	Email   string // необязательно: с ним лимит выше
	BaseURL string // для тестов; по умолчанию https://api.mymemory.translated.net
	Client  *http.Client
}

func (m *MyMemory) Name() string { return "MyMemory" }

func (m *MyMemory) Translate(ctx context.Context, text, from, to string) (string, error) {
	base := m.BaseURL
	if base == "" {
		base = "https://api.mymemory.translated.net"
	}
	q := url.Values{"q": {text}, "langpair": {from + "|" + to}}
	if m.Email != "" {
		q.Set("de", m.Email)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/get?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	resp, err := client(m.Client).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusTooManyRequests {
		return "", ErrQuota
	}
	var out struct {
		ResponseData struct {
			TranslatedText string `json:"translatedText"`
		} `json:"responseData"`
		ResponseStatus  any    `json:"responseStatus"` // бывает и числом, и строкой
		ResponseDetails string `json:"responseDetails"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("MyMemory: HTTP %d: %w", resp.StatusCode, err)
	}
	status := fmt.Sprint(out.ResponseStatus)
	res := strings.TrimSpace(out.ResponseData.TranslatedText)
	switch {
	case strings.Contains(strings.ToUpper(res), "MYMEMORY WARNING"), status == "429":
		return "", ErrQuota
	case status != "200" && status != "200.0":
		return "", fmt.Errorf("MyMemory: статус %s: %s", status, out.ResponseDetails)
	case res == "":
		return "", errors.New("MyMemory: пустой перевод")
	}
	return matchCase(text, res), nil
}

// ---------- DeepL ----------

// DeepL — https://developers.deepl.com. Ключи бесплатного плана заканчиваются на ":fx".
type DeepL struct {
	Key     string
	BaseURL string // для тестов
	Client  *http.Client
}

func (d *DeepL) Name() string { return "DeepL" }

func (d *DeepL) Translate(ctx context.Context, text, from, to string) (string, error) {
	base := d.BaseURL
	if base == "" {
		base = "https://api.deepl.com"
		if strings.HasSuffix(d.Key, ":fx") {
			base = "https://api-free.deepl.com"
		}
	}
	target := strings.ToUpper(to)
	if target == "EN" {
		target = "EN-US"
	}
	payload, _ := json.Marshal(map[string]any{
		"text": []string{text}, "source_lang": strings.ToUpper(from), "target_lang": target,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v2/translate", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "DeepL-Auth-Key "+d.Key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client(d.Client).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == 456 || resp.StatusCode == http.StatusTooManyRequests {
		return "", ErrQuota
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("DeepL: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		Translations []struct {
			Text string `json:"text"`
		} `json:"translations"`
	}
	if err := json.Unmarshal(body, &out); err != nil || len(out.Translations) == 0 {
		return "", fmt.Errorf("DeepL: непонятный ответ: %s", body)
	}
	return matchCase(text, out.Translations[0].Text), nil
}

func client(c *http.Client) *http.Client {
	if c != nil {
		return c
	}
	return &http.Client{Timeout: 10 * time.Second}
}
