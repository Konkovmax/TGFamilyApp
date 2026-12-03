// Сервер семейного списка покупок для Telegram Mini App.
//
// Настройки — переменные окружения (см. .env.example):
//
//	BOT_TOKEN         токен бота от @BotFather (нужен для проверки initData)
//	ALLOWED_USER_IDS  Telegram ID через запятую: кому можно пользоваться списком
//	ADDR              адрес HTTP-сервера, по умолчанию :8080
//	DATA_DIR          папка для list.json, по умолчанию ./data
//	INITDATA_MAX_AGE  сколько живёт initData после открытия приложения, по умолчанию 24h
//	DEV_USER_ID       ТОЛЬКО для локального запуска без Telegram: запросы без initData
//	                  считаются запросами этого пользователя. На сервере не задавать!
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Konkovmax/TGFamilyApp/internal/api"
	"github.com/Konkovmax/TGFamilyApp/internal/auth"
	"github.com/Konkovmax/TGFamilyApp/internal/store"
	"github.com/Konkovmax/TGFamilyApp/web"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("сервер остановлен с ошибкой", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	addr := env("ADDR", ":8080")
	dataDir := env("DATA_DIR", "./data")
	token := os.Getenv("BOT_TOKEN")

	maxAge, err := time.ParseDuration(env("INITDATA_MAX_AGE", "24h"))
	if err != nil {
		return fmt.Errorf("INITDATA_MAX_AGE: %w", err)
	}
	allowed, err := parseIDs(os.Getenv("ALLOWED_USER_IDS"))
	if err != nil {
		return fmt.Errorf("ALLOWED_USER_IDS: %w", err)
	}

	var dev *auth.User
	if v := os.Getenv("DEV_USER_ID"); v != "" {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return fmt.Errorf("DEV_USER_ID: %w", err)
		}
		dev = &auth.User{ID: id, FirstName: "Разработчик"}
		allowed[id] = true
		log.Warn("РЕЖИМ РАЗРАБОТКИ: запросы без initData пускаются как DEV_USER_ID. Не включай на сервере!", "id", id)
	}
	if token == "" && dev == nil {
		return errors.New("не задан BOT_TOKEN")
	}
	if len(allowed) == 0 {
		log.Warn("ALLOWED_USER_IDS пуст: никто не получит доступ. Открой приложение — на экране будет твой ID")
	}

	st, err := store.Open(filepath.Join(dataDir, "list.json"))
	if err != nil {
		return err
	}

	srv := &api.Server{
		Store:     st,
		Validator: auth.NewValidator(token, maxAge),
		Allowed:   allowed,
		DevUser:   dev,
		Log:       log,
	}
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv.Routes(http.FileServerFS(web.FS)),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		log.Info("сервер запущен", "addr", addr, "data", dataDir, "allowed", len(allowed))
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
