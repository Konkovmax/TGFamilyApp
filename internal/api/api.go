// Package api — HTTP-обработчики: проверка пользователя и вызов методов app.App.
package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/Konkovmax/TGFamilyApp/internal/app"
	"github.com/Konkovmax/TGFamilyApp/internal/auth"
	"github.com/Konkovmax/TGFamilyApp/internal/state"
)

// Server — HTTP-слой.
type Server struct {
	App       *app.App
	Validator *auth.Validator
	// DevUser — только для запуска на своём компьютере без Telegram.
	DevUser *auth.User
	Log     *slog.Logger
}

// Routes собирает маршруты. static отдаёт страницу приложения.
func (s *Server) Routes(static http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /", noCache(static))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })

	// Доступно всем с верной подписью Telegram — чтобы попросить доступ.
	mux.HandleFunc("GET /api/me", s.user(false, s.me))
	mux.HandleFunc("POST /api/access/request", s.user(false, s.requestAccess))

	// Только участникам с доступом.
	mux.HandleFunc("GET /api/state", s.user(true, s.state))
	mux.HandleFunc("POST /api/me", s.user(true, s.mySettings))
	mux.HandleFunc("POST /api/items", s.user(true, s.addItems))
	mux.HandleFunc("PATCH /api/items/{id}", s.user(true, s.updateItem))
	mux.HandleFunc("DELETE /api/items/{id}", s.user(true, s.deleteItem))
	mux.HandleFunc("POST /api/items/{id}/complete", s.user(true, s.complete))
	mux.HandleFunc("POST /api/lists/{list}/clear-done", s.user(true, s.clearDone))
	mux.HandleFunc("DELETE /api/completions/{id}", s.user(true, s.deleteCompletion))
	mux.HandleFunc("POST /api/categories", s.user(true, s.category))
	mux.HandleFunc("POST /api/events", s.user(true, s.saveEvent))
	mux.HandleFunc("PUT /api/events/{id}", s.user(true, s.saveEvent))
	mux.HandleFunc("DELETE /api/events/{id}", s.user(true, s.deleteEvent))
	mux.HandleFunc("POST /api/cards", s.user(true, s.reveal))
	mux.HandleFunc("POST /api/cards/{id}/answer", s.user(true, s.answerCard))
	mux.HandleFunc("DELETE /api/cards/{id}", s.user(true, s.deleteCard))
	mux.HandleFunc("POST /api/journal", s.user(true, s.addEntry))
	mux.HandleFunc("POST /api/me/collapse", s.user(true, s.collapse))
	mux.HandleFunc("PUT /api/items/{id}/status", s.user(true, s.todoStatus))
	mux.HandleFunc("POST /api/items/{id}/reminders", s.user(true, s.addTodoReminder))
	mux.HandleFunc("DELETE /api/items/{id}/reminders/{rid}", s.user(true, s.deleteTodoReminder))
	mux.HandleFunc("POST /api/admin/backup", s.user(true, s.backup))
	mux.HandleFunc("POST /api/journal/{id}/append", s.user(true, s.appendEntry))
	mux.HandleFunc("PUT /api/journal/{id}/tags", s.user(true, s.entryTags))

	// Только администраторам.
	mux.HandleFunc("POST /api/members/{id}", s.user(true, s.setMember))
	mux.HandleFunc("GET /api/admin/version", s.user(true, s.version))
	mux.HandleFunc("POST /api/admin/update", s.user(true, s.requestUpdate))
	mux.HandleFunc("POST /api/admin/retranslate", s.user(true, s.retranslate))
	return mux
}

type ctxUser struct {
	tg     auth.User
	member state.Member
}

type handler func(w http.ResponseWriter, r *http.Request, u ctxUser)

// user проверяет initData из заголовка "Authorization: tma <initData>".
// approved=true — пускаем только участников с доступом.
func (s *Server) user(approved bool, h handler) http.HandlerFunc {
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
		m, err := s.App.Touch(u)
		if err != nil {
			s.fail(w, err)
			return
		}
		if approved && m.Status != state.StatusApproved {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "not_allowed", "user_id": u.ID, "status": m.Status})
			return
		}
		h(w, r, ctxUser{tg: u, member: m})
	}
}

// ---------- Вход и доступ ----------

func (s *Server) me(w http.ResponseWriter, _ *http.Request, u ctxUser) {
	writeJSON(w, http.StatusOK, map[string]any{
		"id": u.member.ID, "name": u.member.Name, "status": u.member.Status, "admin": u.member.Admin, "kid": u.member.Kid,
	})
}

func (s *Server) requestAccess(w http.ResponseWriter, r *http.Request, u ctxUser) {
	var body struct {
		CanMessage bool `json:"can_message"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	m, err := s.App.RequestAccess(r.Context(), u.tg, body.CanMessage)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": m.ID, "name": m.Name, "status": m.Status, "admin": m.Admin})
}

// ---------- Состояние ----------

func (s *Server) state(w http.ResponseWriter, r *http.Request, u ctxUser) {
	// Если у страницы уже эта версия — отвечаем коротко, без данных.
	if rev, err := strconv.ParseInt(r.URL.Query().Get("rev"), 10, 64); err == nil && rev == s.App.Rev() {
		writeJSON(w, http.StatusOK, map[string]any{"rev": rev, "same": true})
		return
	}
	s.view(w, u)
}

func (s *Server) view(w http.ResponseWriter, u ctxUser) {
	v, err := s.App.ViewFor(u.member.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// done — общий ответ на изменения: ошибка или свежее состояние.
func (s *Server) done(w http.ResponseWriter, u ctxUser, err error) {
	if err != nil {
		s.fail(w, err)
		return
	}
	s.view(w, u)
}

func (s *Server) mySettings(w http.ResponseWriter, r *http.Request, u ctxUser) {
	var body struct {
		Notify     *bool `json:"notify"`
		CanMessage *bool `json:"can_message"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	s.done(w, u, s.App.SetMySettings(u.member.ID, body.Notify, body.CanMessage))
}

// ---------- Списки ----------

func (s *Server) addItems(w http.ResponseWriter, r *http.Request, u ctxUser) {
	var body app.AddReq
	if !readJSON(w, r, &body) {
		return
	}
	_, err := s.App.AddItems(r.Context(), u.member, body)
	s.done(w, u, err)
}

func (s *Server) updateItem(w http.ResponseWriter, r *http.Request, u ctxUser) {
	id, ok := pathID(w, r)
	var body app.ItemPatch
	if !ok || !readJSON(w, r, &body) {
		return
	}
	s.done(w, u, s.App.UpdateItem(r.Context(), u.member, id, body))
}

func (s *Server) deleteItem(w http.ResponseWriter, r *http.Request, u ctxUser) {
	if id, ok := pathID(w, r); ok {
		s.done(w, u, s.App.DeleteItem(id))
	}
}

func (s *Server) complete(w http.ResponseWriter, r *http.Request, u ctxUser) {
	if id, ok := pathID(w, r); ok {
		s.done(w, u, s.App.Complete(u.member, id))
	}
}

func (s *Server) clearDone(w http.ResponseWriter, r *http.Request, u ctxUser) {
	if u.member.Kid && r.PathValue("list") == state.ListWish {
		writeError(w, http.StatusForbidden, "forbidden") // ребёнок не видит подаренное — и не удаляет его
		return
	}
	s.done(w, u, s.App.ClearDone(r.PathValue("list")))
}

func (s *Server) deleteCompletion(w http.ResponseWriter, r *http.Request, u ctxUser) {
	if id, ok := pathID(w, r); ok {
		s.done(w, u, s.App.DeleteCompletion(u.member, id))
	}
}

func (s *Server) category(w http.ResponseWriter, r *http.Request, u ctxUser) {
	var body app.CategoryReq
	if readJSON(w, r, &body) {
		s.done(w, u, s.App.Category(u.member, body))
	}
}

// ---------- События ----------

func (s *Server) saveEvent(w http.ResponseWriter, r *http.Request, u ctxUser) {
	var id int64
	if r.Method == http.MethodPut {
		var ok bool
		if id, ok = pathID(w, r); !ok {
			return
		}
	}
	var body app.EventReq
	if !readJSON(w, r, &body) {
		return
	}
	_, err := s.App.SaveEvent(r.Context(), u.member, id, body)
	s.done(w, u, err)
}

func (s *Server) deleteEvent(w http.ResponseWriter, r *http.Request, u ctxUser) {
	if id, ok := pathID(w, r); ok {
		s.done(w, u, s.App.DeleteEvent(id))
	}
}

// ---------- Дела: статусы и личные напоминания ----------

func (s *Server) todoStatus(w http.ResponseWriter, r *http.Request, u ctxUser) {
	var body app.StatusReq
	if id, ok := pathID(w, r); ok && readJSON(w, r, &body) {
		s.done(w, u, s.App.SetTodoStatus(u.member, id, body))
	}
}

func (s *Server) addTodoReminder(w http.ResponseWriter, r *http.Request, u ctxUser) {
	var body struct {
		At string `json:"at"`
	}
	if id, ok := pathID(w, r); ok && readJSON(w, r, &body) {
		s.done(w, u, s.App.AddTodoReminder(u.member, id, body.At))
	}
}

func (s *Server) deleteTodoReminder(w http.ResponseWriter, r *http.Request, u ctxUser) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	rid, err := strconv.ParseInt(r.PathValue("rid"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad id")
		return
	}
	s.done(w, u, s.App.DeleteTodoReminder(u.member, id, rid))
}

// ---------- Свёрнутые категории и резервная копия ----------

func (s *Server) collapse(w http.ResponseWriter, r *http.Request, u ctxUser) {
	var body struct {
		List      string `json:"list"`
		Category  string `json:"category"`
		Collapsed bool   `json:"collapsed"`
	}
	if readJSON(w, r, &body) {
		s.done(w, u, s.App.SetCollapsed(u.member.ID, body.List, body.Category, body.Collapsed))
	}
}

func (s *Server) backup(w http.ResponseWriter, r *http.Request, u ctxUser) {
	s.done(w, u, s.App.SendBackup(r.Context(), u.member))
}

// ---------- Журнал ----------

func (s *Server) addEntry(w http.ResponseWriter, r *http.Request, u ctxUser) {
	var body app.EntryReq
	if readJSON(w, r, &body) {
		s.done(w, u, s.App.AddEntry(u.member, body))
	}
}

func (s *Server) appendEntry(w http.ResponseWriter, r *http.Request, u ctxUser) {
	var body struct {
		Text string `json:"text"`
	}
	if id, ok := pathID(w, r); ok && readJSON(w, r, &body) {
		s.done(w, u, s.App.AppendEntry(u.member, id, body.Text))
	}
}

func (s *Server) entryTags(w http.ResponseWriter, r *http.Request, u ctxUser) {
	var body struct {
		Tags []string `json:"tags"`
	}
	if id, ok := pathID(w, r); ok && readJSON(w, r, &body) {
		s.done(w, u, s.App.SetEntryTags(u.member, id, body.Tags))
	}
}

// ---------- Карточки ----------

func (s *Server) reveal(w http.ResponseWriter, r *http.Request, u ctxUser) {
	var body struct {
		ItemID  int64 `json:"item_id"`
		EventID int64 `json:"event_id"`
	}
	if readJSON(w, r, &body) {
		s.done(w, u, s.App.Reveal(u.member, body.ItemID, body.EventID))
	}
}

func (s *Server) answerCard(w http.ResponseWriter, r *http.Request, u ctxUser) {
	id, ok := pathID(w, r)
	var body struct {
		OK bool `json:"ok"`
	}
	if ok && readJSON(w, r, &body) {
		s.done(w, u, s.App.AnswerCard(u.member, id, body.OK))
	}
}

func (s *Server) deleteCard(w http.ResponseWriter, r *http.Request, u ctxUser) {
	if id, ok := pathID(w, r); ok {
		s.done(w, u, s.App.DeleteCard(u.member, id))
	}
}

// ---------- Администратор ----------

func (s *Server) setMember(w http.ResponseWriter, r *http.Request, u ctxUser) {
	id, ok := pathID(w, r)
	var body struct {
		Status *state.Status `json:"status"`
		Admin  *bool         `json:"admin"`
		Kid    *bool         `json:"kid"`
	}
	if !ok || !readJSON(w, r, &body) {
		return
	}
	// Одобрение через приложение идёт тем же путём, что и кнопка в боте.
	if body.Status != nil && body.Admin == nil {
		m := s.App.Member(id)
		if m != nil && m.Status == state.StatusPending {
			kid := body.Kid != nil && *body.Kid
			_, err := s.App.Decide(r.Context(), u.member.ID, id, *body.Status == state.StatusApproved, kid)
			s.done(w, u, err)
			return
		}
	}
	s.done(w, u, s.App.SetMember(u.member.ID, id, body.Status, body.Admin, body.Kid))
}

func (s *Server) version(w http.ResponseWriter, r *http.Request, u ctxUser) {
	if !u.member.Admin {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	writeJSON(w, http.StatusOK, s.App.Version(r.Context()))
}

func (s *Server) requestUpdate(w http.ResponseWriter, r *http.Request, u ctxUser) {
	if err := s.App.RequestUpdate(u.member); err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.App.Version(r.Context()))
}

func (s *Server) retranslate(w http.ResponseWriter, _ *http.Request, u ctxUser) {
	n, err := s.App.RetranslateAll(u.member)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"count": n})
}

// ---------- Помощники ----------

func (s *Server) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, state.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "message": err.Error()})
	case errors.Is(err, state.ErrForbidden):
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden", "message": err.Error()})
	case errors.Is(err, state.ErrEmpty), errors.Is(err, state.ErrInvalid):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid", "message": err.Error()})
	default:
		s.Log.Error("ошибка", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal", "message": err.Error()})
	}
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
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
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
