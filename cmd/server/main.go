// Сервер семейного приложения для Telegram: покупки, дела, дела детей, события, английский.
//
// Настройки — переменные окружения (см. .env.example):
//
//	BOT_TOKEN          токен бота от @BotFather
//	ALLOWED_USER_IDS   Telegram ID администраторов через запятую (всегда с доступом)
//	DOMAIN             домен приложения, например family.boost2b.pro (для кнопки «Открыть» в боте)
//	FAMILY_TZ          часовой пояс для событий, по умолчанию Europe/Lisbon
//	MYMEMORY_EMAIL     необязательно: email для MyMemory — лимит переводов выше
//	GROQ_API_KEY       необязательно: переводит ИИ через Groq (бесплатный план), понимает контекст
//	GEMINI_API_KEY     необязательно: то же через Google Gemini (ключ из AI Studio)
//	LLM_MODEL          необязательно: другая модель для Groq/Gemini
//	DEEPL_API_KEY      необязательно: если задан, переводит DeepL вместо MyMemory
//	TRANSLATE          off — выключить перевод
//	NOTIFY_DELAY       сколько ждать тишины перед уведомлением, по умолчанию 10m
//	ADDR, DATA_DIR, CONTROL_DIR, INITDATA_MAX_AGE, GITHUB_REPO, TELEGRAM_API_URL, MYMEMORY_URL — служебные
//	DEV_USER_ID        ТОЛЬКО для локального запуска без Telegram. На сервере не задавать!
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // часовые пояса внутри бинарника — не зависим от образа

	"github.com/Konkovmax/TGFamilyApp/internal/api"
	"github.com/Konkovmax/TGFamilyApp/internal/app"
	"github.com/Konkovmax/TGFamilyApp/internal/auth"
	"github.com/Konkovmax/TGFamilyApp/internal/state"
	"github.com/Konkovmax/TGFamilyApp/internal/tg"
	"github.com/Konkovmax/TGFamilyApp/internal/translate"
	"github.com/Konkovmax/TGFamilyApp/web"
)

// commit подставляется при сборке: -ldflags "-X main.commit=abc1234".
var commit = "dev"

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("сервер остановлен с ошибкой", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	token := os.Getenv("BOT_TOKEN")
	admins, err := parseIDs(os.Getenv("ALLOWED_USER_IDS"))
	if err != nil {
		return fmt.Errorf("ALLOWED_USER_IDS: %w", err)
	}
	maxAge, err := time.ParseDuration(env("INITDATA_MAX_AGE", "24h"))
	if err != nil {
		return fmt.Errorf("INITDATA_MAX_AGE: %w", err)
	}
	notifyDelay, err := time.ParseDuration(env("NOTIFY_DELAY", "10m"))
	if err != nil {
		return fmt.Errorf("NOTIFY_DELAY: %w", err)
	}
	loc, err := time.LoadLocation(env("FAMILY_TZ", "Europe/Lisbon"))
	if err != nil {
		return fmt.Errorf("FAMILY_TZ: %w", err)
	}

	var dev *auth.User
	if v := os.Getenv("DEV_USER_ID"); v != "" {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return fmt.Errorf("DEV_USER_ID: %w", err)
		}
		dev = &auth.User{ID: id, FirstName: "Разработчик"}
		admins[id] = true
		log.Warn("РЕЖИМ РАЗРАБОТКИ: запросы без initData пускаются как DEV_USER_ID. Не включай на сервере!", "id", id)
	}
	if token == "" && dev == nil {
		return errors.New("не задан BOT_TOKEN")
	}
	if len(admins) == 0 {
		log.Warn("ALLOWED_USER_IDS пуст: нет администратора, некому одобрять запросы доступа")
	}

	st, err := state.Open(env("DATA_DIR", "./data"))
	if err != nil {
		return err
	}

	var tr translate.Translator
	switch {
	case strings.EqualFold(os.Getenv("TRANSLATE"), "off"):
		log.Info("перевод выключен")
	case os.Getenv("GROQ_API_KEY") != "":
		tr = translate.Groq(os.Getenv("GROQ_API_KEY"), os.Getenv("LLM_MODEL"))
	case os.Getenv("GEMINI_API_KEY") != "":
		tr = translate.Gemini(os.Getenv("GEMINI_API_KEY"), os.Getenv("LLM_MODEL"))
	case os.Getenv("DEEPL_API_KEY") != "":
		tr = &translate.DeepL{Key: os.Getenv("DEEPL_API_KEY")}
	default:
		tr = &translate.MyMemory{Email: os.Getenv("MYMEMORY_EMAIL"), BaseURL: os.Getenv("MYMEMORY_URL")}
	}

	var bot *tg.Bot
	if token != "" {
		bot = tg.New(token, os.Getenv("TELEGRAM_API_URL"))
	}

	appURL := os.Getenv("APP_URL")
	if appURL == "" && os.Getenv("DOMAIN") != "" {
		appURL = "https://" + os.Getenv("DOMAIN")
	}
	controlDir := os.Getenv("CONTROL_DIR")
	if controlDir != "" {
		if fi, err := os.Stat(controlDir); err != nil || !fi.IsDir() {
			log.Warn("папка CONTROL_DIR не найдена — кнопка «Обновить» работать не будет", "dir", controlDir)
		}
	}

	a := app.New(app.Config{
		Admins: admins, Loc: loc, AppURL: appURL, Commit: commit,
		Repo: env("GITHUB_REPO", "Konkovmax/TGFamilyApp"), ControlDir: controlDir,
		NotifyDelay: notifyDelay,
	}, st, tr, bot, log)

	srv := &api.Server{App: a, Validator: auth.NewValidator(token, maxAge), DevUser: dev, Log: log}
	addr := env("ADDR", ":8080")
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv.Routes(http.FileServerFS(web.FS)),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go a.Run(ctx)

	errCh := make(chan error, 1)
	go func() {
		log.Info("сервер запущен", "addr", addr, "version", commit, "admins", len(admins), "tz", loc.String())
		errCh <- httpSrv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-ctx.Done():
		log.Info("останавливаюсь…")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return httpSrv.Shutdown(shutdownCtx)
	}
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// parseIDs разбирает "123, 456" в множество ID.
func parseIDs(s string) (map[int64]bool, error) {
	ids := make(map[int64]bool)
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%q — не число", part)
		}
		ids[id] = true
	}
	return ids, nil
}
