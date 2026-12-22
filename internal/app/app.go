// Package app — вся логика приложения: участники, списки, события, карточки.
// HTTP-обработчики (internal/api) и бот (botfront.go) только вызывают методы App.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Konkovmax/TGFamilyApp/internal/auth"
	"github.com/Konkovmax/TGFamilyApp/internal/state"
	"github.com/Konkovmax/TGFamilyApp/internal/tg"
	"github.com/Konkovmax/TGFamilyApp/internal/translate"
)

// Config — настройки из окружения.
type Config struct {
	Admins        map[int64]bool // ID из ALLOWED_USER_IDS: всегда с доступом и правами администратора
	Loc           *time.Location // часовой пояс семьи (для событий)
	AppURL        string         // https://family.boost2b.pro — для кнопки «Открыть» в боте
	Commit        string         // версия сборки
	Repo          string         // Konkovmax/TGFamilyApp — где проверять обновления
	ControlDir    string         // папка, через которую просим сервер обновиться
	NotifyDelay   time.Duration  // сколько ждать тишины перед уведомлением (10 минут)
	NotifyMaxWait time.Duration  // но не дольше этого с первого добавления
}

// App связывает хранилище, переводчик и бота.
type App struct {
	cfg   Config
	store *state.Store
	tr    translate.Translator // nil — без перевода
	bot   *tg.Bot              // nil — без бота (локальный запуск)
	log   *slog.Logger
	now   func() time.Time

	notifier *notifier

	accessMu   sync.Mutex
	accessMsgs map[int64][]msgRef // запрос доступа → сообщения админам с кнопками

	verMu    sync.Mutex
	latest   string
	latestAt time.Time

	botMu   sync.Mutex
	botName string // username бота — для прямой ссылки на приложение

	trMu             sync.Mutex
	trBackoff        time.Time // до этого времени не повторяем переводы (упёрлись в лимит)
	trLastErr        string
	trLastErrAt      time.Time
	retranslating    bool
	retranslatePause time.Duration
}

type msgRef struct{ chat, msg int64 }

// New собирает приложение.
func New(cfg Config, st *state.Store, tr translate.Translator, bot *tg.Bot, log *slog.Logger) *App {
	if cfg.Loc == nil {
		cfg.Loc = time.UTC
	}
	if cfg.NotifyDelay == 0 {
		cfg.NotifyDelay = 10 * time.Minute
	}
	if cfg.NotifyMaxWait == 0 {
		cfg.NotifyMaxWait = 30 * time.Minute
	}
	return &App{
		cfg: cfg, store: st, tr: tr, bot: bot, log: log, now: time.Now,
		notifier:         newNotifier(cfg.NotifyDelay, cfg.NotifyMaxWait),
		accessMsgs:       map[int64][]msgRef{},
		retranslatePause: 2500 * time.Millisecond,
	}
}

// Run запускает фоновые задачи: бота, уведомления, напоминания, повтор переводов.
func (a *App) Run(ctx context.Context) {
	if a.bot != nil {
		go a.pollBot(ctx)
	}
	// Вскоре после запуска досделать переводы (например, перенесённые из старой версии).
	go func() {
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
			a.retryTranslations(ctx)
		}
	}()
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	trTick := time.NewTicker(2 * time.Minute)
	defer trTick.Stop()
	// Резервная копия: первая проверка через пару минут после запуска, потом раз в час.
	backupTick := time.NewTimer(2 * time.Minute)
	defer backupTick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			a.flushNotifications(ctx)
			a.checkReminders(ctx)
			a.checkTodoNotices(ctx)
		case <-trTick.C:
			a.retryTranslations(ctx)
		case <-backupTick.C:
			a.autoBackup(ctx)
			backupTick.Reset(time.Hour)
		}
	}
}

// ---------- Участники ----------

func displayName(u auth.User) string {
	switch {
	case u.FirstName != "":
		return u.FirstName
	case u.Username != "":
		return "@" + u.Username
	default:
		return fmt.Sprintf("ID %d", u.ID)
	}
}

// Touch возвращает участника по пользователю Telegram. Администраторов из настроек
// заводит автоматически, остальным, кто ещё не просил доступ, возвращает статус none.
func (a *App) Touch(u auth.User) (state.Member, error) {
	name, isAdmin := displayName(u), a.cfg.Admins[u.ID]
	st := a.store.Snapshot()
	m := st.Member(u.ID)
	switch {
	case m == nil && !isAdmin:
		return state.Member{ID: u.ID, Name: name, Username: u.Username, Status: state.StatusNone}, nil
	case m != nil && m.Name == name && m.Username == u.Username && (!isAdmin || (m.Admin && m.Status == state.StatusApproved)):
		return *m, nil
	}
	var out state.Member
	_, err := a.store.Update(func(st *state.State) error {
		m := st.Member(u.ID)
		if m == nil {
			now := a.now().UTC()
			st.Members = append(st.Members, state.Member{
				ID: u.ID, Status: state.StatusApproved, Admin: true, Notify: true,
				CanMessage: st.BotChats[fmt.Sprint(u.ID)], JoinedAt: &now,
			})
			m = &st.Members[len(st.Members)-1]
		}
		m.Name, m.Username = name, u.Username
		if isAdmin {
			m.Admin, m.Status = true, state.StatusApproved
		}
		out = *m
		return nil
	})
	return out, err
}

// Member — копия участника по ID или nil.
func (a *App) Member(id int64) *state.Member {
	if m := a.store.Snapshot().Member(id); m != nil {
		c := *m
		return &c
	}
	return nil
}

// RequestAccess — пользователь без доступа нажал «Запросить доступ».
func (a *App) RequestAccess(ctx context.Context, u auth.User, canMessage bool) (state.Member, error) {
	var out state.Member
	_, err := a.store.Update(func(st *state.State) error {
		m := st.Member(u.ID)
		if m == nil {
			st.Members = append(st.Members, state.Member{ID: u.ID, Notify: true})
			m = &st.Members[len(st.Members)-1]
		}
		if m.Status == state.StatusApproved {
			out = *m
			return nil
		}
		now := a.now().UTC()
		m.Name, m.Username, m.Status, m.RequestedAt = displayName(u), u.Username, state.StatusPending, &now
		m.CanMessage = m.CanMessage || canMessage || st.BotChats[fmt.Sprint(u.ID)]
		out = *m
		return nil
	})
	if err != nil || out.Status != state.StatusPending {
		return out, err
	}
	a.notifyAdminsAboutRequest(ctx, out)
	return out, nil
}

func (a *App) notifyAdminsAboutRequest(ctx context.Context, m state.Member) {
	if a.bot == nil {
		return
	}
	who := tg.Esc(m.Name)
	if m.Username != "" {
		who += " (@" + tg.Esc(m.Username) + ")"
	}
	text := fmt.Sprintf("🔔 <b>%s</b> просит доступ к семейному приложению.\nID: <code>%d</code>", who, m.ID)
	kb := &tg.Keyboard{InlineKeyboard: [][]tg.Button{
		{
			{Text: "✅ Взрослый", CallbackData: fmt.Sprintf("acc:ok:%d", m.ID)},
			{Text: "👶 Ребёнок", CallbackData: fmt.Sprintf("acc:kid:%d", m.ID)},
		},
		{{Text: "❌ Отклонить", CallbackData: fmt.Sprintf("acc:no:%d", m.ID)}},
	}}
	var refs []msgRef
	for _, admin := range a.store.Snapshot().Approved() {
		if !admin.Admin {
			continue
		}
		id, err := a.bot.SendHTML(ctx, admin.ID, text, kb)
		if err != nil {
			a.handleSendError(admin.ID, err)
			continue
		}
		refs = append(refs, msgRef{admin.ID, id})
	}
	if len(refs) == 0 {
		a.log.Warn("некому отправить запрос доступа: ни один администратор не нажал Start у бота", "user", m.ID)
	}
	a.accessMu.Lock()
	a.accessMsgs[m.ID] = refs
	a.accessMu.Unlock()
}

// Decide — администратор разрешил или отклонил доступ.
// kid=true — одобрить как ребёнка.
func (a *App) Decide(ctx context.Context, adminID, userID int64, approve, kid bool) (state.Member, error) {
	var target, admin state.Member
	_, err := a.store.Update(func(st *state.State) error {
		ad := st.Member(adminID)
		if ad == nil || !ad.Admin || ad.Status != state.StatusApproved {
			return state.ErrForbidden
		}
		m := st.Member(userID)
		if m == nil {
			return state.ErrNotFound
		}
		if a.cfg.Admins[userID] && !approve {
			return fmt.Errorf("%w: это администратор из настроек сервера", state.ErrInvalid)
		}
		if approve {
			if m.Status != state.StatusApproved {
				now := a.now().UTC()
				m.JoinedAt = &now
			}
			m.Status = state.StatusApproved
			m.Kid = kid && !a.cfg.Admins[userID]
			if m.Kid {
				m.Admin = false
			}
		} else {
			m.Status, m.Admin = state.StatusDenied, false
		}
		target, admin = *m, *ad
		return nil
	})
	if err != nil || a.bot == nil {
		return target, err
	}

	verdict := "✅ Доступ открыт"
	if approve && target.Kid {
		verdict = "👶 Доступ открыт (ребёнок)"
	}
	if !approve {
		verdict = "❌ Доступ отклонён"
	}
	text := fmt.Sprintf("%s: <b>%s</b> (решение: %s)", verdict, tg.Esc(target.Name), tg.Esc(admin.Name))
	a.accessMu.Lock()
	refs := a.accessMsgs[userID]
	delete(a.accessMsgs, userID)
	a.accessMu.Unlock()
	for _, r := range refs {
		if err := a.bot.EditHTML(ctx, r.chat, r.msg, text, nil); err != nil {
			a.log.Debug("не удалось обновить сообщение о доступе", "err", err)
		}
	}
	if approve && target.CanMessage {
		_, err := a.bot.SendHTML(ctx, userID, "🎉 Доступ к семейному приложению открыт! Нажми кнопку, чтобы открыть.", a.openKeyboard())
		a.handleSendError(userID, err)
	}
	return target, nil
}

// SetMember — администратор меняет статус или права участника из настроек.
func (a *App) SetMember(adminID, userID int64, status *state.Status, admin, kid *bool) error {
	_, err := a.store.Update(func(st *state.State) error {
		ad := st.Member(adminID)
		if ad == nil || !ad.Admin || ad.Status != state.StatusApproved {
			return state.ErrForbidden
		}
		m := st.Member(userID)
		if m == nil {
			return state.ErrNotFound
		}
		if a.cfg.Admins[userID] {
			return fmt.Errorf("%w: этого администратора задаёт файл .env на сервере", state.ErrInvalid)
		}
		if status != nil {
			if *status != state.StatusApproved && *status != state.StatusDenied {
				return state.ErrInvalid
			}
			m.Status = *status
			if *status == state.StatusDenied {
				m.Admin = false
			}
		}
		if kid != nil {
			m.Kid = *kid
		}
		if admin != nil {
			m.Admin = *admin && m.Status == state.StatusApproved
		}
		if m.Kid {
			m.Admin = false // у ребёнка нет прав администратора
		}
		return nil
	})
	return err
}

// SetMySettings — свои настройки уведомлений.
func (a *App) SetMySettings(uid int64, notify, canMessage *bool) error {
	_, err := a.store.Update(func(st *state.State) error {
		m := st.Member(uid)
		if m == nil {
			return state.ErrNotFound
		}
		if notify != nil {
			m.Notify = *notify
		}
		if canMessage != nil {
			m.CanMessage = *canMessage
		}
		return nil
	})
	return err
}

// SetCollapsed сворачивает или разворачивает категорию — только у этого человека.
func (a *App) SetCollapsed(uid int64, list, category string, collapsed bool) error {
	if list != state.ListShop && list != state.ListTodo {
		return state.ErrInvalid
	}
	key := state.CollapseKey(list, category)
	_, err := a.store.Update(func(st *state.State) error {
		m := st.Member(uid)
		if m == nil {
			return state.ErrNotFound
		}
		kept := []string{}
		for _, k := range m.Collapsed {
			if k != key {
				kept = append(kept, k)
			}
		}
		if collapsed {
			kept = append(kept, key)
		}
		m.Collapsed = kept
		if len(kept) == 0 {
			m.Collapsed = nil
		}
		return nil
	})
	return err
}

// renameCollapsed переименовывает (to != "") или убирает свёрнутую категорию у всех.
func renameCollapsed(st *state.State, from, to string) {
	for i := range st.Members {
		m := &st.Members[i]
		kept := m.Collapsed[:0]
		for _, k := range m.Collapsed {
			switch {
			case k != from:
				kept = append(kept, k)
			case to != "":
				kept = append(kept, to)
			}
		}
		m.Collapsed = kept
		if len(kept) == 0 {
			m.Collapsed = nil
		}
	}
}

// handleSendError: если пользователь не разрешил боту писать, запоминаем это.
func (a *App) handleSendError(uid int64, err error) {
	if err == nil {
		return
	}
	var apiErr *tg.APIError
	if errors.As(err, &apiErr) && apiErr.Forbidden() {
		a.log.Info("бот не может писать пользователю", "user", uid)
		a.store.Update(func(st *state.State) error {
			if m := st.Member(uid); m != nil {
				m.CanMessage = false
			}
			return nil
		})
		return
	}
	a.log.Warn("не удалось отправить сообщение", "user", uid, "err", err)
}

// ---------- Позиции списков ----------

// CleanText убирает лишние пробелы и обрезает до 100 символов.
func CleanText(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > 100 {
		s = string([]rune(s)[:100])
	}
	return s
}

// SplitTexts делит «молоко, хлеб\nяйца» на позиции.
func SplitTexts(s string) []string {
	var out []string
	for _, p := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ';' || r == '\n' }) {
		if p = CleanText(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// AddReq — что добавить.
type AddReq struct {
	List     string   `json:"list"`
	Texts    []string `json:"texts"`
	Category string   `json:"category"`
	Points   int      `json:"points"`
	Always   bool     `json:"always"`
	Owner    int64    `json:"owner"`    // желание: для какого ребёнка
	Priority int      `json:"priority"` // желание: 1…3
}

// AddItems добавляет позиции: переводит, раскладывает по категориям, ставит в очередь уведомлений.
func (a *App) AddItems(ctx context.Context, u state.Member, r AddReq) ([]int64, error) {
	if !state.ValidList(r.List) {
		return nil, state.ErrInvalid
	}
	var texts []string
	for _, t := range r.Texts {
		if t = CleanText(t); t != "" {
			texts = append(texts, t)
		}
	}
	if len(texts) == 0 {
		return nil, state.ErrEmpty
	}
	if len(texts) > 30 {
		texts = texts[:30]
	}
	if r.Points < 1 {
		r.Points = 1
	}
	if r.Points > 100 {
		r.Points = 100
	}
	if r.Priority < 1 || r.Priority > 3 {
		r.Priority = 2
	}

	tctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	snap := a.store.Snapshot()
	newCache := map[string]string{}
	type tr struct {
		en, ru  string
		pending bool
	}
	trs := make([]tr, len(texts))
	for i, t := range texts {
		en, ru, p := a.translatePair(tctx, snap, newCache, t)
		trs[i] = tr{en, ru, p}
	}

	var ids []int64
	_, err := a.store.Update(func(st *state.State) error {
		if r.List == state.ListWish {
			o := st.Member(r.Owner)
			if o == nil || o.Status != state.StatusApproved || !o.Kid {
				return fmt.Errorf("%w: выбери, для какого ребёнка желание", state.ErrInvalid)
			}
			r.Category = ""
		}
		for k, v := range newCache {
			st.TrCache[k] = v
		}
		now := a.now().UTC()
		for _, t := range trs {
			cat := r.Category
			if !st.HasCategory(r.List, cat) {
				cat = ""
			}
			if cat == "" && r.List != state.ListWish {
				if c, ok := st.CatMemory[state.MemoryKey(r.List, t.en)]; ok && st.HasCategory(r.List, c) {
					cat = c
				}
			}
			it := state.Item{
				ID: st.NewID(), List: r.List, Category: cat, Order: st.NextOrder(r.List, cat),
				Text: t.en, TextRU: t.ru, Pending: t.pending,
				AddedBy: u.ID, AddedName: u.Name, CreatedAt: now,
			}
			if r.List == state.ListKids {
				it.Points, it.Always = r.Points, r.Always
			}
			if r.List == state.ListWish {
				it.Owner, it.Priority = r.Owner, r.Priority
			}
			st.Items = append(st.Items, it)
			ids = append(ids, it.ID)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if r.List == state.ListShop || r.List == state.ListTodo {
		a.notifier.add(u.ID, ids, a.now())
	}
	return ids, nil
}

// ItemPatch — что поменять в позиции (nil — не менять).
type ItemPatch struct {
	Done     *bool    `json:"done"`
	Category *string  `json:"category"`
	Order    *float64 `json:"order"`
	Text     *string  `json:"text"`    // новый текст — перевести заново
	TextEN   *string  `json:"text_en"` // ручное исправление: английский
	TextRU   *string  `json:"text_ru"` // ручное исправление: русский
	Points   *int     `json:"points"`
	Always   *bool    `json:"always"`
	Priority *int     `json:"priority"`
}

// UpdateItem меняет позицию. u — кто меняет (дети не могут отмечать желания подаренными).
func (a *App) UpdateItem(ctx context.Context, u state.Member, id int64, p ItemPatch) error {
	var en, ru string
	var pending bool
	newCache := map[string]string{}
	if p.Text != nil {
		t := CleanText(*p.Text)
		if t == "" {
			return state.ErrEmpty
		}
		tctx, cancel := context.WithTimeout(ctx, 6*time.Second)
		defer cancel()
		en, ru, pending = a.translatePair(tctx, a.store.Snapshot(), newCache, t)
	}
	_, err := a.store.Update(func(st *state.State) error {
		it := st.Item(id)
		if it == nil {
			return state.ErrNotFound
		}
		if it.List == state.ListWish && p.Done != nil && u.Kid {
			return fmt.Errorf("%w: отмечать подарки могут только взрослые", state.ErrForbidden)
		}
		for k, v := range newCache {
			st.TrCache[k] = v
		}
		if p.Text != nil {
			it.Text, it.TextRU, it.Pending, it.Fixed = en, ru, pending, false
		}
		if p.Priority != nil && *p.Priority >= 1 && *p.Priority <= 3 {
			it.Priority = *p.Priority
		}
		if p.TextEN != nil || p.TextRU != nil {
			newEN, newRU := it.Text, it.TextRU
			if p.TextEN != nil {
				newEN = CleanText(*p.TextEN)
			}
			if p.TextRU != nil {
				newRU = CleanText(*p.TextRU)
			}
			if newEN == "" {
				return state.ErrEmpty
			}
			it.Text, it.TextRU, it.Pending, it.Fixed = newEN, newRU, false, true
			rememberFix(st, newEN, newRU) // в следующий раз это слово переведётся так же
		}
		if p.Category != nil {
			if !st.HasCategory(it.List, *p.Category) {
				return fmt.Errorf("%w: нет такой категории", state.ErrInvalid)
			}
			it.Category = *p.Category
			if !it.Pending {
				st.CatMemory[state.MemoryKey(it.List, it.Text)] = *p.Category
			}
		}
		if p.Order != nil {
			it.Order = *p.Order
		}
		if p.Done != nil {
			if it.List == state.ListTodo && it.Done != *p.Done {
				kind := "undone"
				if *p.Done {
					kind = "done"
				}
				it.Log = append(it.Log, state.ItemLog{At: a.now().UTC(), By: u.ID, ByName: u.Name, Kind: kind})
			}
			it.Done = *p.Done
			if it.Done {
				now := a.now().UTC()
				it.DoneAt = &now
			} else {
				it.DoneAt = nil
			}
		}
		if p.Points != nil && *p.Points >= 1 && *p.Points <= 100 {
			it.Points = *p.Points
		}
		if p.Always != nil {
			it.Always = *p.Always
		}
		return nil
	})
	return err
}

// DeleteItem удаляет позицию.
func (a *App) DeleteItem(id int64) error {
	_, err := a.store.Update(func(st *state.State) error {
		for i := range st.Items {
			if st.Items[i].ID == id {
				st.Items = append(st.Items[:i], st.Items[i+1:]...)
				return nil
			}
		}
		return state.ErrNotFound
	})
	return err
}

// ClearDone убирает выполненное из списка.
func (a *App) ClearDone(list string) error {
	if !state.ValidList(list) {
		return state.ErrInvalid
	}
	_, err := a.store.Update(func(st *state.State) error {
		kept := st.Items[:0]
		for _, it := range st.Items {
			if !(it.List == list && it.Done) {
				kept = append(kept, it)
			}
		}
		st.Items = kept
		return nil
	})
	return err
}

// Complete — кто-то выполнил детское дело: начисляем баллы.
// Дело с пометкой «всегда» остаётся в списке, остальные отмечаются выполненными.
func (a *App) Complete(u state.Member, id int64) error {
	_, err := a.store.Update(func(st *state.State) error {
		it := st.Item(id)
		if it == nil || it.List != state.ListKids {
			return state.ErrNotFound
		}
		if it.Done {
			return fmt.Errorf("%w: уже выполнено", state.ErrInvalid)
		}
		pts := it.Points
		if pts < 1 {
			pts = 1
		}
		now := a.now().UTC()
		st.Completions = append(st.Completions, state.Completion{
			ID: st.NewID(), ItemID: it.ID, Text: it.Text, UserID: u.ID, UserName: u.Name, Points: pts, At: now,
		})
		if !it.Always {
			it.Done, it.DoneAt = true, &now
		}
		// Храним историю за 2 года.
		cut := now.AddDate(-2, 0, 0)
		kept := st.Completions[:0]
		for _, c := range st.Completions {
			if c.At.After(cut) {
				kept = append(kept, c)
			}
		}
		st.Completions = kept
		return nil
	})
	return err
}

// DeleteCompletion отменяет начисление (своё или любое — для администратора).
func (a *App) DeleteCompletion(u state.Member, id int64) error {
	_, err := a.store.Update(func(st *state.State) error {
		for i, c := range st.Completions {
			if c.ID != id {
				continue
			}
			if c.UserID != u.ID && !u.Admin {
				return state.ErrForbidden
			}
			if it := st.Item(c.ItemID); it != nil && !it.Always && it.Done {
				it.Done, it.DoneAt = false, nil // вернуть дело в список
			}
			st.Completions = append(st.Completions[:i], st.Completions[i+1:]...)
			return nil
		}
		return state.ErrNotFound
	})
	return err
}

// ---------- Категории ----------

// CategoryReq — операция с категорией: add, rename, delete, up.
type CategoryReq struct {
	List    string `json:"list"`
	Op      string `json:"op"`
	Name    string `json:"name"`
	NewName string `json:"new_name"`
}

func (a *App) Category(u state.Member, r CategoryReq) error {
	if !state.ValidCategoryList(r.List) {
		return state.ErrInvalid
	}
	if r.List == state.ListJournal && u.Kid {
		return state.ErrForbidden
	}
	r.Name, r.NewName = CleanText(r.Name), CleanText(r.NewName)
	_, err := a.store.Update(func(st *state.State) error {
		cats := st.Categories[r.List]
		idx := -1
		for i, c := range cats {
			if c == r.Name {
				idx = i
			}
		}
		switch r.Op {
		case "add":
			if r.Name == "" || idx >= 0 || utf8.RuneCountInString(r.Name) > 30 {
				return fmt.Errorf("%w: пустое, слишком длинное или уже есть", state.ErrInvalid)
			}
			st.Categories[r.List] = append(cats, r.Name)
		case "rename":
			if idx < 0 {
				return state.ErrNotFound
			}
			if r.NewName == "" || st.HasCategory(r.List, r.NewName) {
				return fmt.Errorf("%w: пустое имя или такая категория уже есть", state.ErrInvalid)
			}
			cats[idx] = r.NewName
			for i := range st.Items {
				if st.Items[i].List == r.List && st.Items[i].Category == r.Name {
					st.Items[i].Category = r.NewName
				}
			}
			if r.List == state.ListJournal {
				for i := range st.Journal {
					for j, t := range st.Journal[i].Tags {
						if t == r.Name {
							st.Journal[i].Tags[j] = r.NewName
						}
					}
				}
			}
			renameCollapsed(st, state.CollapseKey(r.List, r.Name), state.CollapseKey(r.List, r.NewName))
			for k, v := range st.CatMemory {
				if v == r.Name && strings.HasPrefix(k, r.List+"|") {
					st.CatMemory[k] = r.NewName
				}
			}
		case "delete":
			if idx < 0 {
				return state.ErrNotFound
			}
			st.Categories[r.List] = append(cats[:idx], cats[idx+1:]...)
			for i := range st.Items {
				if st.Items[i].List == r.List && st.Items[i].Category == r.Name {
					st.Items[i].Category = ""
				}
			}
			if r.List == state.ListJournal {
				for i := range st.Journal {
					e := &st.Journal[i]
					kept := e.Tags[:0]
					for _, t := range e.Tags {
						if t != r.Name {
							kept = append(kept, t) // записи остаются, только без этого тега
						}
					}
					e.Tags = kept
					if len(e.Tags) == 0 {
						e.Tags = nil
					}
				}
			}
			renameCollapsed(st, state.CollapseKey(r.List, r.Name), "")
			for k, v := range st.CatMemory {
				if v == r.Name && strings.HasPrefix(k, r.List+"|") {
					delete(st.CatMemory, k)
				}
			}
		case "up":
			if idx < 0 {
				return state.ErrNotFound
			}
			if idx > 0 {
				cats[idx-1], cats[idx] = cats[idx], cats[idx-1]
			}
		default:
			return state.ErrInvalid
		}
		return nil
	})
	return err
}

// ---------- События ----------

// EventReq — поля события из формы.
type EventReq struct {
	Title     string           `json:"title"`
	TitleEN   string           `json:"title_en"` // ручное исправление английского названия
	Weekly    bool             `json:"weekly"`
	Weekday   int              `json:"weekday"`
	Date      string           `json:"date"`
	Time      string           `json:"time"`
	Car       bool             `json:"car"`
	Who       []int64          `json:"who"`
	Reminders []state.Reminder `json:"reminders"`
}

// SaveEvent создаёт (id == 0) или меняет событие.
func (a *App) SaveEvent(ctx context.Context, u state.Member, id int64, r EventReq) (int64, error) {
	title := CleanText(r.Title)
	if title == "" {
		return 0, state.ErrEmpty
	}
	e := state.Event{
		Title: title, Weekly: r.Weekly, Weekday: r.Weekday, Date: r.Date, Time: r.Time,
		Car: r.Car, Who: r.Who, Reminders: r.Reminders,
	}
	if err := e.Validate(); err != nil {
		return 0, err
	}
	tctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	newCache := map[string]string{}
	snap := a.store.Snapshot()
	old := snap.Event(id)
	titleEN := CleanText(r.TitleEN)
	switch {
	case titleEN != "" && (old == nil || titleEN != old.Title):
		// Английское название исправили вручную.
		e.Title, e.TitleRU, e.Fixed = titleEN, title, true
		if !translate.HasCyrillic(title) {
			e.TitleRU = ""
		}
	case old != nil && (old.Title == title || old.TitleRU == title):
		e.Title, e.TitleRU, e.Pending, e.Fixed = old.Title, old.TitleRU, old.Pending, old.Fixed // название не меняли
	default:
		e.Title, e.TitleRU, e.Pending = a.translatePair(tctx, snap, newCache, title)
	}

	_, err := a.store.Update(func(st *state.State) error {
		for k, v := range newCache {
			st.TrCache[k] = v
		}
		if e.Fixed {
			rememberFix(st, e.Title, e.TitleRU)
		}
		var who []int64
		for _, w := range e.Who {
			if m := st.Member(w); m != nil && m.Status == state.StatusApproved {
				who = append(who, w)
			}
		}
		e.Who = who
		if id == 0 {
			e.ID, e.CreatedBy, e.CreatedAt = st.NewID(), u.ID, a.now().UTC()
			st.Events = append(st.Events, e)
			id = e.ID
			return nil
		}
		old := st.Event(id)
		if old == nil {
			return state.ErrNotFound
		}
		e.ID, e.CreatedBy, e.CreatedAt = old.ID, old.CreatedBy, old.CreatedAt
		*old = e
		return nil
	})
	return id, err
}

// DeleteEvent удаляет событие.
func (a *App) DeleteEvent(id int64) error {
	_, err := a.store.Update(func(st *state.State) error {
		for i := range st.Events {
			if st.Events[i].ID == id {
				st.Events = append(st.Events[:i], st.Events[i+1:]...)
				return nil
			}
		}
		return state.ErrNotFound
	})
	return err
}

// ---------- Карточки слов ----------

var cardIntervals = map[int]time.Duration{1: 24 * time.Hour, 2: 48 * time.Hour, 3: 96 * time.Hour, 4: 8 * 24 * time.Hour, 5: 16 * 24 * time.Hour}

// Reveal — пользователь нажал «перевести» на позиции или событии: заводим карточку.
func (a *App) Reveal(u state.Member, itemID, eventID int64) error {
	_, err := a.store.Update(func(st *state.State) error {
		var en, ru string
		switch {
		case itemID != 0:
			it := st.Item(itemID)
			if it == nil {
				return state.ErrNotFound
			}
			en, ru = it.Text, it.TextRU
			if it.Pending {
				return nil // перевода ещё нет — карточку заведём, когда нажмут снова
			}
		case eventID != 0:
			e := st.Event(eventID)
			if e == nil {
				return state.ErrNotFound
			}
			en, ru = e.Title, e.TitleRU
			if e.Pending {
				return nil
			}
		default:
			return state.ErrInvalid
		}
		if en == "" || ru == "" || strings.EqualFold(en, ru) {
			return nil
		}
		now := a.now().UTC()
		for i := range st.Cards {
			c := &st.Cards[i]
			if c.UserID == u.ID && strings.EqualFold(c.EN, en) {
				c.Reveals++
				c.Box, c.Due, c.RU = 1, now, ru // снова подсмотрел — значит, пока не запомнил
				return nil
			}
		}
		st.Cards = append(st.Cards, state.Card{ID: st.NewID(), UserID: u.ID, EN: en, RU: ru, Box: 1, Due: now, Reveals: 1, Added: now})
		return nil
	})
	return err
}

// AnswerCard — «помню» / «не помню».
func (a *App) AnswerCard(u state.Member, id int64, ok bool) error {
	_, err := a.store.Update(func(st *state.State) error {
		for i := range st.Cards {
			c := &st.Cards[i]
			if c.ID != id || c.UserID != u.ID {
				continue
			}
			now := a.now().UTC()
			if ok {
				if c.Box < 5 {
					c.Box++
				}
				c.Due = now.Add(cardIntervals[c.Box])
			} else {
				c.Box, c.Due = 1, now.Add(10*time.Minute)
			}
			return nil
		}
		return state.ErrNotFound
	})
	return err
}

// DeleteCard удаляет свою карточку.
func (a *App) DeleteCard(u state.Member, id int64) error {
	_, err := a.store.Update(func(st *state.State) error {
		for i, c := range st.Cards {
			if c.ID == id && c.UserID == u.ID {
				st.Cards = append(st.Cards[:i], st.Cards[i+1:]...)
				return nil
			}
		}
		return state.ErrNotFound
	})
	return err
}

// ---------- То, что видит страница ----------

// MemberView — участник глазами других.
type MemberView struct {
	ID         int64        `json:"id"`
	Name       string       `json:"name"`
	Username   string       `json:"username,omitempty"`
	Status     state.Status `json:"status"`
	Admin      bool         `json:"admin"`
	Kid        bool         `json:"kid,omitempty"`
	CanMessage bool         `json:"can_message"`
	Fixed      bool         `json:"fixed,omitempty"` // администратор из .env — менять нельзя
}

// View — всё состояние для одного пользователя.
type View struct {
	Rev         int64               `json:"rev"`
	Me          state.Member        `json:"me"`
	Members     []MemberView        `json:"members"`
	Items       []state.Item        `json:"items"`
	Categories  map[string][]string `json:"categories"`
	Completions []state.Completion  `json:"completions"`
	Events      []state.Event       `json:"events"`
	Cards       []state.Card        `json:"cards"`
	Journal     []state.Entry       `json:"journal,omitempty"` // только взрослым
	Translator  string              `json:"translator"`
	TrError     string              `json:"translator_error,omitempty"`
	BotUsername string              `json:"bot_username,omitempty"`
}

// Rev — текущая версия данных (для опроса).
func (a *App) Rev() int64 { return a.store.Snapshot().Rev }

// ViewFor собирает данные для пользователя.
func (a *App) ViewFor(uid int64) (View, error) {
	st := a.store.Snapshot()
	me := st.Member(uid)
	if me == nil || me.Status != state.StatusApproved {
		return View{}, state.ErrForbidden
	}
	v := View{
		Rev: st.Rev, Me: *me, Items: st.Items, Categories: st.Categories,
		Completions: st.Completions, Events: st.Events, Cards: []state.Card{}, Members: []MemberView{},
	}
	// Личные напоминания о делах каждый видит только свои.
	v.Items = make([]state.Item, len(st.Items))
	copy(v.Items, st.Items)
	for i := range v.Items {
		if rs := v.Items[i].Reminders; rs != nil {
			var mine []state.ItemReminder
			for _, r := range rs {
				if r.User == me.ID {
					mine = append(mine, r)
				}
			}
			v.Items[i].Reminders = mine
		}
	}
	if me.Kid {
		// Детям — без журнала, а подаренные желания выглядят как ещё не подаренные (сюрприз).
		v.Categories = map[string][]string{}
		for k, c := range st.Categories {
			if k != state.ListJournal {
				v.Categories[k] = c
			}
		}
		for i := range v.Items {
			if v.Items[i].List == state.ListWish && v.Items[i].Done {
				v.Items[i].Done, v.Items[i].DoneAt = false, nil
			}
		}
	} else {
		v.Journal = st.Journal
	}
	if a.tr != nil {
		v.Translator = a.tr.Name()
		v.TrError = a.TranslatorError()
	}
	a.botMu.Lock()
	v.BotUsername = a.botName
	a.botMu.Unlock()
	for _, m := range st.Members {
		if m.Status == state.StatusApproved || me.Admin {
			v.Members = append(v.Members, MemberView{
				ID: m.ID, Name: m.Name, Username: m.Username, Status: m.Status,
				Admin: m.Admin, Kid: m.Kid, CanMessage: m.CanMessage, Fixed: a.cfg.Admins[m.ID],
			})
		}
	}
	sort.SliceStable(v.Members, func(i, j int) bool { return v.Members[i].Status < v.Members[j].Status })
	for _, c := range st.Cards {
		if c.UserID == uid {
			v.Cards = append(v.Cards, c)
		}
	}
	return v, nil
}

// ---------- Обновление с GitHub ----------

// VersionInfo — версия сервера и состояние обновления.
type VersionInfo struct {
	Commit    string `json:"commit"`
	Latest    string `json:"latest"`
	Status    string `json:"status"`
	Requested bool   `json:"requested"`
	Enabled   bool   `json:"enabled"` // папка control подключена
}

// Version читает версию, последний коммит на GitHub и статус обновления.
func (a *App) Version(ctx context.Context) VersionInfo {
	v := VersionInfo{Commit: a.cfg.Commit, Latest: a.latestCommit(ctx)}
	if a.cfg.ControlDir != "" {
		if st, err := os.Stat(a.cfg.ControlDir); err == nil && st.IsDir() {
			v.Enabled = true
		}
		if b, err := os.ReadFile(filepath.Join(a.cfg.ControlDir, "status")); err == nil {
			v.Status = strings.TrimSpace(string(b))
		}
		if _, err := os.Stat(filepath.Join(a.cfg.ControlDir, "update-requested")); err == nil {
			v.Requested = true
		}
	}
	return v
}

// RequestUpdate кладёт файл-флаг: скрипт на сервере (deploy/update.sh по cron) увидит его
// и сделает git pull + пересборку. Сам контейнер Docker не трогает — так безопаснее.
func (a *App) RequestUpdate(u state.Member) error {
	if !u.Admin {
		return state.ErrForbidden
	}
	if a.cfg.ControlDir == "" {
		return fmt.Errorf("%w: обновление из приложения не настроено (нет CONTROL_DIR)", state.ErrInvalid)
	}
	msg := fmt.Sprintf("%s %s\n", a.now().UTC().Format(time.RFC3339), u.Name)
	if err := os.WriteFile(filepath.Join(a.cfg.ControlDir, "update-requested"), []byte(msg), 0o666); err != nil {
		return fmt.Errorf("не могу записать флаг обновления (права на папку control?): %w", err)
	}
	a.log.Info("запрошено обновление", "by", u.Name)
	return nil
}

func (a *App) latestCommit(ctx context.Context) string {
	if a.cfg.Repo == "" {
		return ""
	}
	a.verMu.Lock()
	defer a.verMu.Unlock()
	if time.Since(a.latestAt) < time.Minute {
		return a.latest
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/repos/"+a.cfg.Repo+"/commits/main", nil)
	req.Header.Set("Accept", "application/vnd.github.sha")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.log.Warn("не удалось проверить GitHub", "err", err)
		return a.latest
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 100))
	if resp.StatusCode == http.StatusOK && len(b) >= 7 {
		a.latest, a.latestAt = strings.TrimSpace(string(b))[:7], time.Now()
	}
	return a.latest
}
