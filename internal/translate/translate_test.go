package translate

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMyMemory(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("langpair") != "ru|en" || q.Get("de") != "me@example.com" {
			t.Errorf("неверные параметры: %v", q)
		}
		switch q.Get("q") {
		case "молоко":
			w.Write([]byte(`{"responseData":{"translatedText":"Milk","match":1},"responseStatus":200}`))
		case "лимит":
			w.Write([]byte(`{"responseData":{"translatedText":"MYMEMORY WARNING: YOU USED ALL AVAILABLE FREE TRANSLATIONS FOR TODAY."},"responseStatus":"429"}`))
		default:
			w.Write([]byte(`{"responseData":{"translatedText":""},"responseStatus":"403","responseDetails":"bad"}`))
		}
	}))
	defer srv.Close()

	m := &MyMemory{Email: "me@example.com", BaseURL: srv.URL}
	got, err := m.Translate(context.Background(), "молоко", "ru", "en")
	if err != nil || got != "milk" {
		t.Fatalf("ожидали milk, получили %q, %v", got, err)
	}
	if _, err := m.Translate(context.Background(), "лимит", "ru", "en"); !errors.Is(err, ErrQuota) {
		t.Fatalf("ожидали ErrQuota, получили %v", err)
	}
	if _, err := m.Translate(context.Background(), "ошибка", "ru", "en"); err == nil {
		t.Fatal("ожидали ошибку")
	}
}

func TestDeepL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "DeepL-Auth-Key k:fx" {
			t.Errorf("заголовок: %q", r.Header.Get("Authorization"))
		}
		w.Write([]byte(`{"translations":[{"text":"Chickpeas, 4 cans"}]}`))
	}))
	defer srv.Close()
	d := &DeepL{Key: "k:fx", BaseURL: srv.URL}
	got, err := d.Translate(context.Background(), "4 банки нута", "ru", "en")
	if err != nil || got != "Chickpeas, 4 cans" { // начинается с цифры — регистр не трогаем
		t.Fatalf("получили %q, %v", got, err)
	}
}

func TestHelpers(t *testing.T) {
	if !HasCyrillic("milk и хлеб") || HasCyrillic("milk") {
		t.Fatal("HasCyrillic")
	}
	if matchCase("молоко", "Milk") != "milk" || matchCase("Молоко", "Milk") != "Milk" {
		t.Fatal("matchCase")
	}
}

func TestLLM(t *testing.T) {
	var gotModel, gotEffort string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer KEY" {
			t.Errorf("заголовок: %q", r.Header.Get("Authorization"))
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		gotModel, _ = body["model"].(string)
		gotEffort, _ = body["reasoning_effort"].(string)
		msgs := body["messages"].([]any)
		user := msgs[1].(map[string]any)["content"].(string)
		switch {
		case strings.HasSuffix(user, "хурма"):
			w.Write([]byte(`{"choices":[{"message":{"content":"<think>фрукт</think>\n\"Persimmon.\"\n"}}]}`))
		case strings.HasSuffix(user, "лимит"):
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"error":{"message":"model not found"}}`))
		}
	}))
	defer srv.Close()

	l := Groq("KEY", "")
	l.URL = srv.URL
	got, err := l.Translate(context.Background(), "хурма", "ru", "en")
	if err != nil || got != "persimmon" {
		t.Fatalf("получили %q, %v", got, err)
	}
	if gotModel != "openai/gpt-oss-120b" || gotEffort != "low" {
		t.Fatalf("модель %q, effort %q", gotModel, gotEffort)
	}
	if _, err := l.Translate(context.Background(), "лимит", "ru", "en"); !errors.Is(err, ErrQuota) {
		t.Fatalf("ожидали ErrQuota, получили %v", err)
	}
	if _, err := l.Translate(context.Background(), "что-то", "ru", "en"); err == nil || !strings.Contains(err.Error(), "model not found") {
		t.Fatalf("ожидали ошибку с текстом ответа, получили %v", err)
	}
	if Gemini("k", "").Name() != "Gemini (gemini-3.8-flash)" {
		t.Fatal("имя Gemini")
	}
}
