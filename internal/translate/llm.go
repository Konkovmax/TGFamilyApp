package translate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
)

// LLM переводит через языковую модель с OpenAI-совместимым API (Groq, Gemini и т.п.).
// В отличие от словарных сервисов понимает контекст: это список покупок и дел,
// поэтому «хурма» → persimmon, «макароны» → pasta.
type LLM struct {
	Label           string // для показа: Groq, Gemini
	URL             string // …/chat/completions
	Key             string
	Model           string
	ReasoningEffort string // для «думающих» моделей: low — быстрее и дешевле; пусто — не передавать
	Client          *http.Client
}

// Groq — https://console.groq.com, бесплатный план без карты.
func Groq(key, model string) *LLM {
	if model == "" {
		model = "openai/gpt-oss-120b"
	}
	return &LLM{Label: "Groq", URL: "https://api.groq.com/openai/v1/chat/completions", Key: key, Model: model, ReasoningEffort: "low"}
}

// Gemini — ключ из Google AI Studio, через OpenAI-совместимый адрес.
func Gemini(key, model string) *LLM {
	if model == "" {
		model = "gemini-3.8-flash"
	}
	return &LLM{Label: "Gemini", URL: "https://generativelanguage.googleapis.com/v1beta/openai/chat/completions", Key: key, Model: model, ReasoningEffort: "low"}
}

func (l *LLM) Name() string { return l.Label + " (" + l.Model + ")" }

const llmPrompt = `You translate short entries of a family app between Russian and English: shopping list items, household chores, to-dos and event names.
Use the everyday word a native speaker would use in a shop or at home, not a dictionary or botanical term. Examples: «хурма» → persimmon, «макароны» → pasta, «молоко» → milk, «разобрать посудомойку» → unload the dishwasher.
Keep numbers and quantities: «4 банки нута» → chickpeas, 4 cans.
Answer with the translation only — no quotes, no explanations, no trailing period. Use lowercase unless it is a proper name.`

var langNames = map[string]string{"ru": "Russian", "en": "English"}

func (l *LLM) Translate(ctx context.Context, text, from, to string) (string, error) {
	body := map[string]any{
		"model":       l.Model,
		"temperature": 0,
		"max_tokens":  400, // с запасом: у «думающих» моделей рассуждение тоже тратит токены
		"messages": []map[string]string{
			{"role": "system", "content": llmPrompt},
			{"role": "user", "content": fmt.Sprintf("%s → %s: %s", langNames[from], langNames[to], text)},
		},
	}
	if l.ReasoningEffort != "" {
		body["reasoning_effort"] = l.ReasoningEffort
	}
	payload, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.URL, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+l.Key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client(l.Client).Do(req)
	if err != nil {
		return "", fmt.Errorf("%s: %w", l.Label, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusTooManyRequests {
		return "", ErrQuota
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: HTTP %d: %s", l.Label, resp.StatusCode, shorten(string(raw), 300))
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Choices) == 0 {
		return "", fmt.Errorf("%s: непонятный ответ: %s", l.Label, shorten(string(raw), 300))
	}
	res := cleanLLM(out.Choices[0].Message.Content)
	if res == "" {
		return "", fmt.Errorf("%s: пустой ответ", l.Label)
	}
	return matchCase(text, res), nil
}

var thinkRe = regexp.MustCompile(`(?s)<think>.*?</think>`)

// cleanLLM убирает рассуждения, кавычки, точку в конце и всё после первой строки.
func cleanLLM(s string) string {
	s = thinkRe.ReplaceAllString(s, "")
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	s = strings.Trim(s, "\"'«»“”`")
	s = strings.TrimSuffix(s, ".")
	return strings.TrimSpace(s)
}

func shorten(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
