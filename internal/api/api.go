// Package api — HTTP-обработчики: проверка пользователя и операции со списком.
package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/Konkovmax/TGFamilyApp/internal/auth"
	"github.com/Konkovmax/TGFamilyApp/internal/store"
)

// Server связывает хранилище, проверку initData и список разрешённых пользователей.
type Server struct {
	Store     *store.Store
	Validator *auth.Validator
	Allowed   map[int64]bool
	// DevUser — только для запуска на своём компьютере без Telegram.
	// Если задан, запросы без initData считаются запросами от этого пользователя.
	DevUser *auth.User
	Log     *slog.Logger
}

// Routes собирает все маршруты. static отдаёт страницу приложения.
func (s *Server) Routes(static http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /", noCache(static))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })

	mux.HandleFunc("GET /api/me", s.withUser(false, s.me))
	mux.HandleFunc("GET /api/items", s.withUser(true, s.list))
	mux.HandleFunc("POST /api/items", s.withUser(true, s.add))
	mux.HandleFunc("PATCH /api/items/{id}", s.withUser(true, s.setDone))
	mux.HandleFunc("DELETE /api/items/{id}", s.withUser(true, s.delete))
	mux.HandleFunc("POST /api/items/clear-done", s.withUser(true, s.clearDone))
	return mux
}

type handler func(w http.ResponseWriter, r *http.Request, u auth.User)

// withUser достаёт пользователя из заголовка "Authorization: tma <initData>" и проверяет его.
// mustBeAllowed=false — для /api/me: туда пускаем всех с верной подписью,
// чтобы человек без доступа увидел свой ID.
func (s *Server) withUser(mustBeAllowed bool, h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "tma ")
		var u auth.User
		switch {
		case ok && raw != "":
			d, err := s.Validator.Validate(raw)
			if err != nil {
				code := "bad_init_data"
				if errors.Is(err, auth.ErrExpired) {
					code = "expired"
				}
				s.Log.Warn("initData отклонён", "err", err, "ip", r.RemoteAddr)
				writeError(w, http.StatusUnauthorized, code)
				return
			}
			u = d.User
		case s.DevUser != nil:
			u = *s.DevUser
		default:
			writeError(w, http.StatusUnauthorized, "no_init_data")
			return
		}

		if mustBeAllowed && !s.Allowed[u.ID] {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "not_allowed", "user_id": u.ID})
			return
		}
		h(w, r, u)
	}
}

type listResponse struct {
	Rev   int64        `json:"rev"`
	Items []store.Item `json:"items"`
}

func (s *Server) me(w http.ResponseWriter, _ *http.Request, u auth.User) {
	writeJSON(w, http.StatusOK, map[string]any{
		"id":      u.ID,
		"name":    displayName(u),
		"allowed": s.Allowed[u.ID],
	})
}

func (s *Server) list(w http.ResponseWriter, _ *http.Request, _ auth.User) {
	rev, items := s.Store.List()
	writeJSON(w, http.StatusOK, listResponse{Rev: rev, Items: items})
}

func (s *Server) add(w http.ResponseWriter, r *http.Request, u auth.User) {
	var body struct {
		Texts []string `json:"texts"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	rev, items, err := s.Store.Add(body.Texts, u.ID, displayName(u))
	s.respond(w, rev, items, err)
}

func (s *Server) setDone(w http.ResponseWriter, r *http.Request, _ auth.User) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var body struct {
		Done bool `json:"done"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	rev, items, err := s.Store.SetDone(id, body.Done)
	s.respond(w, rev, items, err)
}

func (s *Server) delete(w http.ResponseWriter, r *http.Request, _ auth.User) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	rev, items, err := s.Store.Delete(id)
	s.respond(w, rev, items, err)
}

func (s *Server) clearDone(w http.ResponseWriter, _ *http.Request, _ auth.User) {
	rev, items, err := s.Store.ClearDone()
	s.respond(w, rev, items, err)
}

// respond отдаёт весь список после изменения — страница просто заменяет своё состояние.
func (s *Server) respond(w http.ResponseWriter, rev int64, items []store.Item, err error) {
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, listResponse{Rev: rev, Items: items})
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found")
	case errors.Is(err, store.ErrEmpty):
		writeError(w, http.StatusBadRequest, "empty")
	case errors.Is(err, store.ErrTooMany):
		writeError(w, http.StatusBadRequest, "too_many")
	default:
		s.Log.Error("ошибка хранилища", "err", err)
		writeError(w, http.StatusInternalServerError, "internal")
	}
}

func displayName(u auth.User) string {
	if u.FirstName != "" {
		return u.FirstName
	}
	if u.Username != "" {
		return "@" + u.Username
	}
	return "ID " + strconv.FormatInt(u.ID, 10)
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "bad_id")
		return 0, false
	}
	return id, true
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code})
}

// noCache — чтобы после обновления сервера Telegram сразу показывал новую страницу.
func noCache(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		h.ServeHTTP(w, r)
	})
}
