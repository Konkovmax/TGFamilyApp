// Package tg — маленький клиент Telegram Bot API: только то, что нужно приложению.
// Документация: https://core.telegram.org/bots/api
package tg

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Bot — клиент одного бота.
type Bot struct {
	token   string
	baseURL string
	hc      *http.Client
}

// New создаёт клиента. baseURL пустой — https://api.telegram.org (другой нужен для тестов).
func New(token, baseURL string) *Bot {
	if baseURL == "" {
		baseURL = "https://api.telegram.org"
	}
	return &Bot{token: token, baseURL: strings.TrimRight(baseURL, "/"), hc: &http.Client{Timeout: 70 * time.Second}}
}

// APIError — ошибка, которую вернул Telegram.
type APIError struct {
	Method string
	Code   int
	Desc   string
}

func (e *APIError) Error() string { return fmt.Sprintf("telegram %s: %d %s", e.Method, e.Code, e.Desc) }

// Forbidden — бот не может писать этому пользователю (не нажимал Start или заблокировал бота).
func (e *APIError) Forbidden() bool { return e.Code == 403 }

func (b *Bot) call(ctx context.Context, method string, params, out any) error {
	body, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return b.do(ctx, method, bytes.NewReader(body), "application/json", out)
}

// SendDocument присылает файл (до 50 МБ) с подписью.
func (b *Bot) SendDocument(ctx context.Context, chatID int64, fileName string, data []byte, caption string) error {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	w.WriteField("chat_id", strconv.FormatInt(chatID, 10))
	if caption != "" {
		w.WriteField("caption", caption)
		w.WriteField("parse_mode", "HTML")
	}
	fw, err := w.CreateFormFile("document", fileName)
	if err != nil {
		return err
	}
	fw.Write(data)
	if err := w.Close(); err != nil {
		return err
	}
	return b.do(ctx, "sendDocument", &buf, w.FormDataContentType(), nil)
}

func (b *Bot) do(ctx context.Context, method string, body io.Reader, contentType string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.baseURL+"/bot"+b.token+"/"+method, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := b.hc.Do(req)
	if err != nil {
		// Не показываем URL: в нём токен.
		return fmt.Errorf("telegram %s: сеть: %w", method, unwrapURLError(err))
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var r struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		ErrorCode   int             `json:"error_code"`
		Description string          `json:"description"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return fmt.Errorf("telegram %s: HTTP %d", method, resp.StatusCode)
	}
	if !r.OK {
		return &APIError{Method: method, Code: r.ErrorCode, Desc: r.Description}
	}
	if out != nil {
		return json.Unmarshal(r.Result, out)
	}
	return nil
}

func unwrapURLError(err error) error {
	type unwrapper interface{ Unwrap() error }
	if u, ok := err.(unwrapper); ok && u.Unwrap() != nil {
		return u.Unwrap()
	}
	return err
}

// ---------- Типы ----------

type User struct {
	ID        int64  `json:"id"`
	IsBot     bool   `json:"is_bot"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name,omitempty"`
	Username  string `json:"username,omitempty"`
}

type Chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

type Message struct {
	MessageID     int64           `json:"message_id"`
	From          *User           `json:"from,omitempty"`
	Chat          Chat            `json:"chat"`
	Text          string          `json:"text,omitempty"`
	Caption       string          `json:"caption,omitempty"`
	ForwardOrigin json.RawMessage `json:"forward_origin,omitempty"`
}

type CallbackQuery struct {
	ID      string   `json:"id"`
	From    User     `json:"from"`
	Message *Message `json:"message,omitempty"`
	Data    string   `json:"data"`
}

type Update struct {
	UpdateID      int64          `json:"update_id"`
	Message       *Message       `json:"message,omitempty"`
	CallbackQuery *CallbackQuery `json:"callback_query,omitempty"`
}

type WebAppInfo struct {
	URL string `json:"url"`
}

type Button struct {
	Text         string      `json:"text"`
	CallbackData string      `json:"callback_data,omitempty"`
	WebApp       *WebAppInfo `json:"web_app,omitempty"`
}

type Keyboard struct {
	InlineKeyboard [][]Button `json:"inline_keyboard"`
}

// ---------- Методы ----------

func (b *Bot) GetMe(ctx context.Context) (User, error) {
	var u User
	err := b.call(ctx, "getMe", map[string]any{}, &u)
	return u, err
}

// DeleteWebhook — на случай, если у бота когда-то был вебхук: с ним getUpdates не работает.
func (b *Bot) DeleteWebhook(ctx context.Context) error {
	return b.call(ctx, "deleteWebhook", map[string]any{}, nil)
}

// GetUpdates — long polling: ждёт новых сообщений до timeout секунд.
func (b *Bot) GetUpdates(ctx context.Context, offset int64, timeout int) ([]Update, error) {
	var ups []Update
	err := b.call(ctx, "getUpdates", map[string]any{
		"offset": offset, "timeout": timeout, "allowed_updates": []string{"message", "callback_query"},
	}, &ups)
	return ups, err
}

// SendHTML отправляет сообщение с HTML-разметкой. kb может быть nil.
func (b *Bot) SendHTML(ctx context.Context, chatID int64, html string, kb *Keyboard) (int64, error) {
	p := map[string]any{"chat_id": chatID, "text": html, "parse_mode": "HTML", "link_preview_options": map[string]bool{"is_disabled": true}}
	if kb != nil {
		p["reply_markup"] = kb
	}
	var m Message
	err := b.call(ctx, "sendMessage", p, &m)
	return m.MessageID, err
}

// EditHTML меняет текст ранее отправленного сообщения (и убирает кнопки, если kb == nil).
func (b *Bot) EditHTML(ctx context.Context, chatID, msgID int64, html string, kb *Keyboard) error {
	p := map[string]any{"chat_id": chatID, "message_id": msgID, "text": html, "parse_mode": "HTML"}
	if kb != nil {
		p["reply_markup"] = kb
	}
	return b.call(ctx, "editMessageText", p, nil)
}

// AnswerCallback убирает «часики» на нажатой кнопке и показывает короткий текст.
func (b *Bot) AnswerCallback(ctx context.Context, id, text string) error {
	return b.call(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": id, "text": text}, nil)
}

// React ставит реакцию на сообщение — тихое «принято» без лишних сообщений.
func (b *Bot) React(ctx context.Context, chatID, msgID int64, emoji string) error {
	return b.call(ctx, "setMessageReaction", map[string]any{
		"chat_id": chatID, "message_id": msgID,
		"reaction": []map[string]string{{"type": "emoji", "emoji": emoji}},
	}, nil)
}

// Esc экранирует текст для parse_mode=HTML.
func Esc(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}
