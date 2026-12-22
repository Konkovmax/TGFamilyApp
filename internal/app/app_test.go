package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Konkovmax/TGFamilyApp/internal/auth"
	"github.com/Konkovmax/TGFamilyApp/internal/state"
	"github.com/Konkovmax/TGFamilyApp/internal/tg"
)

// fakeTelegram записывает все вызовы Bot API.
type fakeTelegram struct {
	mu    sync.Mutex
	calls []call
	deny  map[int64]bool // этим пользователям «бот не может писать»
}

type call struct {
	Method string
	Params map[string]any
}

func (f *fakeTelegram) handler(w http.ResponseWriter, r *http.Request) {
	method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	var p map[string]any
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		// sendDocument: поля формы и файл.
		r.ParseMultipartForm(10 << 20)
		p = map[string]any{}
		for k, v := range r.MultipartForm.Value {
			p[k] = v[0]
		}
		for k, fh := range r.MultipartForm.File {
			f, _ := fh[0].Open()
			b, _ := io.ReadAll(f)
			f.Close()
			p[k], p["filename"] = string(b), fh[0].Filename
		}
	} else {
		body, _ := io.ReadAll(r.Body)
		json.Unmarshal(body, &p)
	}
	f.mu.Lock()
	f.calls = append(f.calls, call{method, p})
	f.mu.Unlock()
	if chat, ok := p["chat_id"].(float64); ok && method == "sendMessage" && f.deny[int64(chat)] {
		w.Write([]byte(`{"ok":false,"error_code":403,"description":"Forbidden: bot can't initiate conversation with a user"}`))
		return
	}
	w.Write([]byte(`{"ok":true,"result":{"message_id":77,"chat":{"id":1,"type":"private"}}}`))
}

func (f *fakeTelegram) sent(method string) []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []call
	for _, c := range f.calls {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeTelegram) reset() {
	f.mu.Lock()
	f.calls = nil
	f.mu.Unlock()
}

type fakeTr map[string]string

// otherTr — «другой сервис»: у него своё имя, значит и свой кеш.
type otherTr map[string]string

func (f otherTr) Name() string { return "other" }
func (f otherTr) Translate(ctx context.Context, text, from, to string) (string, error) {
	return fakeTr(f).Translate(ctx, text, from, to)
}

func (f fakeTr) Name() string { return "fake" }
func (f fakeTr) Translate(_ context.Context, text, from, to string) (string, error) {
	if v, ok := f[text]; ok {
		return v, nil
	}
	return "[" + text + "]", nil
}

const (
	adminID = 100
	wifeID  = 200
	kidID   = 300
)

func setup(t *testing.T) (*App, *fakeTelegram, *time.Time) {
	t.Helper()
	ft := &fakeTelegram{deny: map[int64]bool{}}
	srv := httptest.NewServer(http.HandlerFunc(ft.handler))
	t.Cleanup(srv.Close)
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	loc, _ := time.LoadLocation("Europe/Lisbon")
	now := time.Date(2026, 12, 3, 19, 0, 0, 0, loc) // четверг
	a := New(Config{Admins: map[int64]bool{adminID: true}, Loc: loc, AppURL: "https://family.example"},
		st, fakeTr{"молоко": "milk", "хлеб": "bread", "4 банки нута": "chickpeas, 4 cans", "Лошади": "Horses", "посудомойка": "dishwasher"},
		tg.New("TOKEN", srv.URL), slog.New(slog.NewTextHandler(io.Discard, nil)))
	a.now = func() time.Time { return now }
	return a, ft, &now
}

func msgUpdate(from int64, name, text string) tg.Update {
	return tg.Update{Message: &tg.Message{MessageID: 5, From: &tg.User{ID: from, FirstName: name}, Chat: tg.Chat{ID: from, Type: "private"}, Text: text}}
}

func TestAccessRequestFlow(t *testing.T) {
	a, ft, _ := setup(t)
	ctx := context.Background()

	// Админ открыл приложение и нажал Start у бота.
	if m, _ := a.Touch(auth.User{ID: adminID, FirstName: "Макс"}); m.Status != state.StatusApproved || !m.Admin {
		t.Fatalf("админ из настроек: %+v", m)
	}
	a.HandleUpdate(ctx, msgUpdate(adminID, "Макс", "/start"))

	// Жена без доступа.
	if m, _ := a.Touch(auth.User{ID: wifeID, FirstName: "Анна"}); m.Status != state.StatusNone {
		t.Fatalf("ожидали none: %+v", m)
	}
	ft.reset()
	if _, err := a.RequestAccess(ctx, auth.User{ID: wifeID, FirstName: "Анна", Username: "anna"}, true); err != nil {
		t.Fatal(err)
	}
	sent := ft.sent("sendMessage")
	if len(sent) != 1 || sent[0].Params["chat_id"].(float64) != adminID || !strings.Contains(sent[0].Params["text"].(string), "просит доступ") {
		t.Fatalf("админу не пришёл запрос: %+v", sent)
	}
	kb, _ := json.Marshal(sent[0].Params["reply_markup"])
	if !strings.Contains(string(kb), "acc:ok:200") {
		t.Fatalf("нет кнопки Разрешить: %s", kb)
	}

	// Чужой не может одобрить.
	ft.reset()
	a.HandleUpdate(ctx, tg.Update{CallbackQuery: &tg.CallbackQuery{ID: "q0", From: tg.User{ID: kidID}, Data: "acc:ok:200"}})
	if a.store.Snapshot().Member(wifeID).Status != state.StatusPending {
		t.Fatal("одобрил не админ")
	}

	// Админ нажал «Разрешить».
	ft.reset()
	a.HandleUpdate(ctx, tg.Update{CallbackQuery: &tg.CallbackQuery{ID: "q1", From: tg.User{ID: adminID}, Data: "acc:ok:200"}})
	if m := a.store.Snapshot().Member(wifeID); m.Status != state.StatusApproved {
		t.Fatalf("не одобрено: %+v", m)
	}
	if len(ft.sent("editMessageText")) != 1 || len(ft.sent("answerCallbackQuery")) != 1 {
		t.Fatalf("сообщение админу не обновлено: %+v", ft.calls)
	}
	if s := ft.sent("sendMessage"); len(s) != 1 || s[0].Params["chat_id"].(float64) != wifeID {
		t.Fatalf("жене не сообщили об одобрении: %+v", s)
	}
}

func TestBotAddAndBatchedNotification(t *testing.T) {
	a, ft, now := setup(t)
	ctx := context.Background()
	admin, _ := a.Touch(auth.User{ID: adminID, FirstName: "Макс"})
	a.HandleUpdate(ctx, msgUpdate(adminID, "Макс", "/start"))
	a.RequestAccess(ctx, auth.User{ID: wifeID, FirstName: "Анна"}, true)
	a.Decide(ctx, adminID, wifeID, true, false)

	// Жена пишет боту два сообщения подряд.
	ft.reset()
	a.HandleUpdate(ctx, msgUpdate(wifeID, "Анна", "молоко, хлеб"))
	*now = now.Add(3 * time.Minute)
	a.HandleUpdate(ctx, msgUpdate(wifeID, "Анна", "4 банки нута"))
	if len(ft.sent("setMessageReaction")) != 2 {
		t.Fatalf("ожидали 2 реакции: %+v", ft.calls)
	}
	st := a.store.Snapshot()
	if len(st.Items) != 3 || st.Items[0].Text != "milk" || st.Items[0].TextRU != "молоко" || st.Items[2].Text != "chickpeas, 4 cans" {
		t.Fatalf("позиции: %+v", st.Items)
	}

	// Через 5 минут тишины — ещё рано.
	*now = now.Add(5 * time.Minute)
	ft.reset()
	a.flushNotifications(ctx)
	if len(ft.sent("sendMessage")) != 0 {
		t.Fatal("уведомление ушло раньше 10 минут")
	}
	// Хлеб успели купить — его в уведомлении быть не должно.
	breadID := st.Items[1].ID
	done := true
	a.UpdateItem(ctx, admin, breadID, ItemPatch{Done: &done})

	*now = now.Add(6 * time.Minute)
	a.flushNotifications(ctx)
	sent := ft.sent("sendMessage")
	if len(sent) != 1 || sent[0].Params["chat_id"].(float64) != adminID {
		t.Fatalf("уведомление должно уйти одно и только админу: %+v", sent)
	}
	text := sent[0].Params["text"].(string)
	for _, want := range []string{"Анна", "milk <tg-spoiler>молоко</tg-spoiler>", "chickpeas"} {
		if !strings.Contains(text, want) {
			t.Errorf("в уведомлении нет %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "bread") {
		t.Errorf("купленное попало в уведомление:\n%s", text)
	}
}

func TestNonMemberCannotAddViaBot(t *testing.T) {
	a, ft, _ := setup(t)
	a.HandleUpdate(context.Background(), msgUpdate(kidID, "Чужой", "молоко"))
	if len(a.store.Snapshot().Items) != 0 {
		t.Fatal("чужой добавил позицию")
	}
	if s := ft.sent("sendMessage"); len(s) != 1 || !strings.Contains(s[0].Params["text"].(string), "нет доступа") {
		t.Fatalf("ожидали отказ: %+v", s)
	}
}

func TestReminders(t *testing.T) {
	a, ft, now := setup(t)
	ctx := context.Background()
	admin, _ := a.Touch(auth.User{ID: adminID, FirstName: "Макс"})
	a.HandleUpdate(ctx, msgUpdate(adminID, "Макс", "/start"))
	// Каждую пятницу в 19:00, напомнить за день (по умолчанию) и за 3 часа.
	rem := state.DefaultReminders()
	rem[1].On = true
	if _, err := a.SaveEvent(ctx, admin, 0, EventReq{Title: "Лошади", Weekly: true, Weekday: 5, Time: "19:00", Car: true, Reminders: rem}); err != nil {
		t.Fatal(err)
	}
	ft.reset()
	a.checkReminders(ctx) // четверг 19:00 — ровно за сутки
	sent := ft.sent("sendMessage")
	if len(sent) != 1 || !strings.Contains(sent[0].Params["text"].(string), "Завтра в 19:00") || !strings.Contains(sent[0].Params["text"].(string), "Horses") || !strings.Contains(sent[0].Params["text"].(string), "машина") {
		t.Fatalf("напоминание за день: %+v", sent)
	}
	ft.reset()
	a.checkReminders(ctx)
	if len(ft.sent("sendMessage")) != 0 {
		t.Fatal("напоминание отправлено повторно")
	}
	*now = now.Add(21 * time.Hour) // пятница 16:00 — за 3 часа
	a.checkReminders(ctx)
	if s := ft.sent("sendMessage"); len(s) != 1 || !strings.Contains(s[0].Params["text"].(string), "Сегодня в 19:00 (через 3 ч)") {
		t.Fatalf("напоминание за 3 часа: %+v", s)
	}
}

func TestKidsPointsAndAlways(t *testing.T) {
	a, _, _ := setup(t)
	ctx := context.Background()
	admin, _ := a.Touch(auth.User{ID: adminID, FirstName: "Макс"})
	ids, err := a.AddItems(ctx, admin, AddReq{List: state.ListKids, Texts: []string{"посудомойка"}, Points: 2, Always: true})
	if err != nil {
		t.Fatal(err)
	}
	once, _ := a.AddItems(ctx, admin, AddReq{List: state.ListKids, Texts: []string{"хлеб"}, Points: 1})
	for i := 0; i < 2; i++ {
		if err := a.Complete(admin, ids[0]); err != nil {
			t.Fatal(err)
		}
	}
	a.Complete(admin, once[0])
	if err := a.Complete(admin, once[0]); err == nil {
		t.Fatal("разовое дело выполнено дважды")
	}
	st := a.store.Snapshot()
	total := 0
	for _, c := range st.Completions {
		total += c.Points
	}
	if total != 5 || st.Item(ids[0]).Done || !st.Item(once[0]).Done {
		t.Fatalf("баллы %d, всегда-дело done=%v, разовое done=%v", total, st.Item(ids[0]).Done, st.Item(once[0]).Done)
	}
	// Отмена начисления возвращает разовое дело в список.
	last := st.Completions[len(st.Completions)-1]
	if err := a.DeleteCompletion(admin, last.ID); err != nil {
		t.Fatal(err)
	}
	if a.store.Snapshot().Item(once[0]).Done {
		t.Fatal("разовое дело не вернулось после отмены")
	}
}

func TestCategoriesAndMemory(t *testing.T) {
	a, _, _ := setup(t)
	ctx := context.Background()
	admin, _ := a.Touch(auth.User{ID: adminID, FirstName: "Макс"})
	ids, _ := a.AddItems(ctx, admin, AddReq{List: state.ListShop, Texts: []string{"молоко"}})
	cat := "Продукты"
	a.UpdateItem(ctx, admin, ids[0], ItemPatch{Category: &cat})
	// В следующий раз молоко само попадёт в «Продукты».
	ids2, _ := a.AddItems(ctx, admin, AddReq{List: state.ListShop, Texts: []string{"молоко"}})
	if c := a.store.Snapshot().Item(ids2[0]).Category; c != "Продукты" {
		t.Fatalf("категория не запомнилась: %q", c)
	}
	if err := a.Category(admin, CategoryReq{List: state.ListShop, Op: "rename", Name: "Продукты", NewName: "Еда"}); err != nil {
		t.Fatal(err)
	}
	if c := a.store.Snapshot().Item(ids[0]).Category; c != "Еда" {
		t.Fatalf("переименование не дошло до позиций: %q", c)
	}
	a.Category(admin, CategoryReq{List: state.ListShop, Op: "delete", Name: "Еда"})
	if c := a.store.Snapshot().Item(ids[0]).Category; c != "" {
		t.Fatalf("после удаления категории позиция должна стать без категории: %q", c)
	}
}

func TestCards(t *testing.T) {
	a, _, now := setup(t)
	ctx := context.Background()
	admin, _ := a.Touch(auth.User{ID: adminID, FirstName: "Макс"})
	ids, _ := a.AddItems(ctx, admin, AddReq{List: state.ListShop, Texts: []string{"молоко"}})
	a.Reveal(admin, ids[0], 0)
	a.Reveal(admin, ids[0], 0)
	st := a.store.Snapshot()
	if len(st.Cards) != 1 || st.Cards[0].Reveals != 2 || st.Cards[0].EN != "milk" {
		t.Fatalf("карточки: %+v", st.Cards)
	}
	a.AnswerCard(admin, st.Cards[0].ID, true)
	c := a.store.Snapshot().Cards[0]
	if c.Box != 2 || !c.Due.Equal(now.UTC().Add(48*time.Hour)) {
		t.Fatalf("после «помню»: %+v", c)
	}
}

func TestForbiddenMarksCannotMessage(t *testing.T) {
	a, ft, _ := setup(t)
	ctx := context.Background()
	a.Touch(auth.User{ID: adminID, FirstName: "Макс"})
	a.HandleUpdate(ctx, msgUpdate(adminID, "Макс", "/start"))
	ft.deny[adminID] = true // пользователь заблокировал бота
	a.RequestAccess(ctx, auth.User{ID: wifeID, FirstName: "Анна"}, false)
	if a.store.Snapshot().Member(adminID).CanMessage {
		t.Fatal("после 403 CanMessage должен сброситься")
	}
}

func TestManualFixAndRetranslate(t *testing.T) {
	a, _, _ := setup(t)
	a.tr = fakeTr{"хурма": "diospyro", "макароны": "macaroni"}
	a.retranslatePause = 0
	ctx := context.Background()
	admin, _ := a.Touch(auth.User{ID: adminID, FirstName: "Макс"})
	ids, _ := a.AddItems(ctx, admin, AddReq{List: state.ListShop, Texts: []string{"хурма", "макароны"}})
	if a.store.Snapshot().Item(ids[0]).Text != "diospyro" {
		t.Fatal("ожидали плохой перевод от первого сервиса")
	}
	// Исправили вручную — запоминается для следующего раза.
	en := "persimmon"
	if err := a.UpdateItem(ctx, admin, ids[0], ItemPatch{TextEN: &en}); err != nil {
		t.Fatal(err)
	}
	it := a.store.Snapshot().Item(ids[0])
	if it.Text != "persimmon" || it.TextRU != "хурма" || !it.Fixed {
		t.Fatalf("исправление: %+v", it)
	}
	again, _ := a.AddItems(ctx, admin, AddReq{List: state.ListShop, Texts: []string{"Хурма"}})
	if got := a.store.Snapshot().Item(again[0]).Text; got != "persimmon" {
		t.Fatalf("исправление не запомнилось: %q", got)
	}

	// Сменили сервис и перевели всё заново: исправленное не трогаем, остальное переводим.
	a.tr = otherTr{"хурма": "kaki", "макароны": "pasta", "Хурма": "kaki"}
	n, err := a.RetranslateAll(admin)
	if err != nil || n != 2 { // две нефиксированные: «макароны» и вторая «хурма» (её перевод из исправления — она не Fixed)
		t.Fatalf("RetranslateAll: %d, %v", n, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && a.store.Snapshot().Item(ids[1]).Text != "pasta" {
		time.Sleep(20 * time.Millisecond)
	}
	st := a.store.Snapshot()
	if st.Item(ids[1]).Text != "pasta" {
		t.Fatalf("макароны не переведены заново: %+v", st.Item(ids[1]))
	}
	if st.Item(ids[0]).Text != "persimmon" || st.Item(again[0]).Text != "persimmon" {
		t.Fatalf("ручное исправление должно оставаться важнее сервиса: %q, %q", st.Item(ids[0]).Text, st.Item(again[0]).Text)
	}
}

// ---------- Дети, желания, журнал ----------

func approveKid(t *testing.T, a *App, ctx context.Context) state.Member {
	t.Helper()
	a.Touch(auth.User{ID: adminID, FirstName: "Макс"})
	if _, err := a.RequestAccess(ctx, auth.User{ID: kidID, FirstName: "Миша"}, true); err != nil {
		t.Fatal(err)
	}
	a.HandleUpdate(ctx, tg.Update{CallbackQuery: &tg.CallbackQuery{ID: "qk", From: tg.User{ID: adminID}, Data: "acc:kid:300"}})
	k := a.Member(kidID)
	if k == nil || k.Status != state.StatusApproved || !k.Kid || k.Admin {
		t.Fatalf("ребёнок не одобрен как ребёнок: %+v", k)
	}
	return *k
}

func TestKidApprovalButton(t *testing.T) {
	a, ft, _ := setup(t)
	ctx := context.Background()
	a.Touch(auth.User{ID: adminID, FirstName: "Макс"})
	a.HandleUpdate(ctx, msgUpdate(adminID, "Макс", "/start"))
	ft.reset()
	approveKid(t, a, ctx)
	kb, _ := json.Marshal(ft.sent("sendMessage")[0].Params["reply_markup"])
	for _, want := range []string{"acc:ok:300", "acc:kid:300", "acc:no:300"} {
		if !strings.Contains(string(kb), want) {
			t.Fatalf("нет кнопки %s: %s", want, kb)
		}
	}
	// Ребёнка нельзя сделать администратором.
	yes := true
	a.SetMember(adminID, kidID, nil, &yes, nil)
	if a.Member(kidID).Admin {
		t.Fatal("ребёнок стал администратором")
	}
	// Переключение роли на «взрослый».
	no := false
	a.SetMember(adminID, kidID, nil, nil, &no)
	if a.Member(kidID).Kid {
		t.Fatal("роль не сменилась")
	}
}

func TestWishlist(t *testing.T) {
	a, _, _ := setup(t)
	ctx := context.Background()
	kid := approveKid(t, a, ctx)
	admin := *a.Member(adminID)

	// Желание без ребёнка-владельца не принимается.
	if _, err := a.AddItems(ctx, admin, AddReq{List: state.ListWish, Texts: []string{"Лошади"}, Owner: adminID}); err == nil {
		t.Fatal("желание взрослому приняли")
	}
	ids, err := a.AddItems(ctx, kid, AddReq{List: state.ListWish, Texts: []string{"Лошади"}, Owner: kidID, Priority: 1, Category: "x"})
	if err != nil {
		t.Fatal(err)
	}
	it := a.store.Snapshot().Item(ids[0])
	if it.Owner != kidID || it.Priority != 1 || it.Category != "" || it.CreatedAt.IsZero() {
		t.Fatalf("желание: %+v", it)
	}
	// Ребёнок не может отметить «подарено», взрослый может.
	done := true
	if err := a.UpdateItem(ctx, kid, ids[0], ItemPatch{Done: &done}); err == nil {
		t.Fatal("ребёнок отметил подарок")
	}
	if err := a.UpdateItem(ctx, admin, ids[0], ItemPatch{Done: &done}); err != nil {
		t.Fatal(err)
	}
	// Взрослый видит «подарено», ребёнок — нет.
	va, _ := a.ViewFor(adminID)
	vk, _ := a.ViewFor(kidID)
	find := func(v View) state.Item {
		for _, x := range v.Items {
			if x.ID == ids[0] {
				return x
			}
		}
		t.Fatal("желание не найдено")
		return state.Item{}
	}
	if !find(va).Done || find(vk).Done {
		t.Fatalf("подарено: взрослый %v, ребёнок %v", find(va).Done, find(vk).Done)
	}
	if !a.store.Snapshot().Item(ids[0]).Done {
		t.Fatal("ViewFor испортил хранилище")
	}
	// Приоритет меняется.
	p := 3
	a.UpdateItem(ctx, kid, ids[0], ItemPatch{Priority: &p})
	if a.store.Snapshot().Item(ids[0]).Priority != 3 {
		t.Fatal("приоритет не поменялся")
	}
}

func TestJournal(t *testing.T) {
	a, _, now := setup(t)
	ctx := context.Background()
	kid := approveKid(t, a, ctx)
	admin := *a.Member(adminID)

	if err := a.AddEntry(kid, EntryReq{Text: "секрет"}); err == nil {
		t.Fatal("ребёнок записал в журнал")
	}
	if err := a.AddEntry(admin, EntryReq{Text: ""}); err == nil {
		t.Fatal("пустая запись принята")
	}
	if err := a.AddEntry(admin, EntryReq{Text: "без темы"}); err != nil {
		t.Fatal(err)
	}
	// Тема должна существовать.
	if err := a.AddEntry(admin, EntryReq{Text: "x", Tags: []string{"Обещания"}}); err == nil {
		t.Fatal("запись с несуществующей темой принята")
	}
	if err := a.Category(kid, CategoryReq{List: state.ListJournal, Op: "add", Name: "Обещания"}); err == nil {
		t.Fatal("ребёнок создал тему журнала")
	}
	for _, tag := range []string{"Обещания", "Папа"} {
		if err := a.Category(admin, CategoryReq{List: state.ListJournal, Op: "add", Name: tag}); err != nil {
			t.Fatal(err)
		}
	}
	// Несколько тегов у одной записи; повтор тега не дублируется.
	if err := a.AddEntry(admin, EntryReq{Text: "папа не выполнил обещание", Tags: []string{"Обещания", "Папа", "Папа"}, At: "2026-12-01T09:30"}); err != nil {
		t.Fatal(err)
	}
	st := a.store.Snapshot()
	if len(st.Journal) != 2 {
		t.Fatalf("записи: %+v", st.Journal)
	}
	e := st.Journal[1]
	want := time.Date(2026, 12, 1, 9, 30, 0, 0, now.Location())
	if strings.Join(e.Tags, ",") != "Обещания,Папа" || !e.At.Equal(want) || e.By != adminID {
		t.Fatalf("запись: %+v", e)
	}
	if !st.Journal[0].At.Equal(now.UTC()) {
		t.Fatalf("дата по умолчанию: %v", st.Journal[0].At)
	}
	// Дети не видят журнал и его темы.
	vk, _ := a.ViewFor(kidID)
	if vk.Journal != nil || vk.Categories[state.ListJournal] != nil {
		t.Fatal("ребёнок видит журнал")
	}
	if va, _ := a.ViewFor(adminID); len(va.Journal) != 2 {
		t.Fatal("взрослый не видит журнал")
	}
	// Переименование и удаление тега.
	a.Category(admin, CategoryReq{List: state.ListJournal, Op: "rename", Name: "Обещания", NewName: "Слово"})
	if got := strings.Join(a.store.Snapshot().Journal[1].Tags, ","); got != "Слово,Папа" {
		t.Fatalf("тег не переименовался: %s", got)
	}
	a.Category(admin, CategoryReq{List: state.ListJournal, Op: "delete", Name: "Слово"})
	if got := strings.Join(a.store.Snapshot().Journal[1].Tags, ","); got != "Папа" {
		t.Fatalf("после удаления тега остальные должны остаться: %s", got)
	}
	a.Category(admin, CategoryReq{List: state.ListJournal, Op: "delete", Name: "Папа"})
	if a.store.Snapshot().Journal[1].Tags != nil {
		t.Fatal("после удаления всех тегов запись остаётся без тегов")
	}
	// Старая страница присылает одну тему — она становится тегом.
	a.Category(admin, CategoryReq{List: state.ListJournal, Op: "add", Name: "Старое"})
	if err := a.AddEntry(admin, EntryReq{Topic: "Старое"}); err != nil {
		t.Fatal(err)
	}
	if j := a.store.Snapshot().Journal; strings.Join(j[len(j)-1].Tags, ",") != "Старое" {
		t.Fatalf("тема от старой страницы: %+v", j[len(j)-1])
	}
	_ = e

}

func TestJournalTopicMigration(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "state.json"), []byte(`{"rev":3,"next_id":10,"journal":[{"id":5,"topic":"Обещания","text":"x","at":"2026-12-01T09:30:00Z","by":1,"by_name":"Макс"},{"id":6,"text":"y","at":"2026-12-02T09:30:00Z","by":1,"by_name":"Макс"}]}`), 0o644)
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	j := st.Snapshot().Journal
	if len(j) != 2 || strings.Join(j[0].Tags, ",") != "Обещания" || j[0].Topic != "" || j[1].Tags != nil {
		t.Fatalf("миграция темы в теги: %+v", j)
	}
}

func TestCollapsedCategories(t *testing.T) {
	a, _, _ := setup(t)
	a.Touch(auth.User{ID: adminID, FirstName: "Макс"})
	a.RequestAccess(context.Background(), auth.User{ID: wifeID, FirstName: "Анна"}, true)
	a.Decide(context.Background(), adminID, wifeID, true, false)
	admin := *a.Member(adminID)
	if err := a.SetCollapsed(adminID, state.ListShop, "Хозтовары", true); err != nil {
		t.Fatal(err)
	}
	a.SetCollapsed(adminID, state.ListShop, "Аптека", true)
	a.SetCollapsed(adminID, state.ListShop, "Аптека", false)
	if got := a.Member(adminID).Collapsed; strings.Join(got, "|") != "shop:Хозтовары" {
		t.Fatalf("свёрнутые: %v", got)
	}
	if a.Member(wifeID).Collapsed != nil {
		t.Fatal("свёрнутое должно быть только у того, кто свернул")
	}
	if err := a.SetCollapsed(adminID, state.ListJournal, "x", true); err == nil {
		t.Fatal("сворачивать можно только покупки и дела")
	}
	// Переименование категории переносит «свёрнуто», удаление — убирает.
	a.Category(admin, CategoryReq{List: state.ListShop, Op: "rename", Name: "Хозтовары", NewName: "Строительное"})
	if got := a.Member(adminID).Collapsed; strings.Join(got, "|") != "shop:Строительное" {
		t.Fatalf("после переименования: %v", got)
	}
	a.Category(admin, CategoryReq{List: state.ListShop, Op: "delete", Name: "Строительное"})
	if a.Member(adminID).Collapsed != nil {
		t.Fatal("после удаления категории свёрнутое должно исчезнуть")
	}
}

func TestBackup(t *testing.T) {
	a, ft, now := setup(t)
	ctx := context.Background()
	a.Touch(auth.User{ID: adminID, FirstName: "Макс"})
	a.HandleUpdate(ctx, msgUpdate(adminID, "Макс", "/start"))
	a.RequestAccess(ctx, auth.User{ID: wifeID, FirstName: "Анна"}, true)
	a.Decide(ctx, adminID, wifeID, true, false)
	ft.reset()

	// Не администратор — нельзя.
	if err := a.SendBackup(ctx, *a.Member(wifeID)); err == nil {
		t.Fatal("копию запросил не администратор")
	}
	if err := a.SendBackup(ctx, *a.Member(adminID)); err != nil {
		t.Fatal(err)
	}
	docs := ft.sent("sendDocument")
	if len(docs) != 1 || docs[0].Params["chat_id"] != "100" || !strings.Contains(docs[0].Params["document"].(string), `"members"`) ||
		!strings.HasPrefix(docs[0].Params["filename"].(string), "family-backup-") {
		t.Fatalf("копия по кнопке: %+v", docs)
	}

	// Автоматически: сразу (копий ещё не было), потом не раньше чем через 2 недели.
	ft.reset()
	a.autoBackup(ctx)
	if n := len(ft.sent("sendDocument")); n != 1 {
		t.Fatalf("первая автокопия: %d (жена не администратор — ей не шлём)", n)
	}
	*now = now.Add(13 * 24 * time.Hour)
	a.autoBackup(ctx)
	if n := len(ft.sent("sendDocument")); n != 1 {
		t.Fatalf("раньше двух недель копий быть не должно: %d", n)
	}
	*now = now.Add(2 * 24 * time.Hour)
	a.autoBackup(ctx)
	if n := len(ft.sent("sendDocument")); n != 2 {
		t.Fatalf("через две недели — новая копия: %d", n)
	}
}

func TestJournalAppendAndTags(t *testing.T) {
	a, _, now := setup(t)
	ctx := context.Background()
	kid := approveKid(t, a, ctx)
	admin := *a.Member(adminID)
	a.RequestAccess(ctx, auth.User{ID: wifeID, FirstName: "Анна"}, true)
	a.Decide(ctx, adminID, wifeID, true, false)
	wife := *a.Member(wifeID)
	for _, tag := range []string{"Обещания", "Папа"} {
		a.Category(admin, CategoryReq{List: state.ListJournal, Op: "add", Name: tag})
	}
	a.AddEntry(admin, EntryReq{Text: "не выполнил обещание", Tags: []string{"Обещания"}})
	a.AddEntry(admin, EntryReq{Tags: []string{"Папа"}}) // только факт, без текста
	j := a.store.Snapshot().Journal
	id, factID := j[0].ID, j[1].ID

	// Дописать может любой взрослый; старый текст не меняется.
	*now = now.Add(time.Hour)
	if err := a.AppendEntry(wife, id, "  обещал в субботу  "); err != nil {
		t.Fatal(err)
	}
	if err := a.AppendEntry(admin, id, ""); err == nil {
		t.Fatal("пустая дописка принята")
	}
	if err := a.AppendEntry(kid, id, "x"); err == nil {
		t.Fatal("ребёнок дописал в журнал")
	}
	e := *a.store.Snapshot().Entry(id)
	if e.Text != "не выполнил обещание" || len(e.Notes) != 1 || e.Notes[0].Text != "обещал в субботу" ||
		e.Notes[0].By != wifeID || e.Notes[0].ByName != "Анна" || !e.Notes[0].At.Equal(now.UTC()) {
		t.Fatalf("дописка: %+v", e)
	}

	// Теги: добавить, убрать; несуществующий нельзя; ребёнку нельзя.
	if err := a.SetEntryTags(wife, id, []string{"Обещания", "Папа", "Папа"}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(a.store.Snapshot().Entry(id).Tags, ","); got != "Обещания,Папа" {
		t.Fatalf("теги: %s", got)
	}
	if err := a.SetEntryTags(admin, id, []string{"Нет такого"}); err == nil {
		t.Fatal("несуществующий тег принят")
	}
	if err := a.SetEntryTags(kid, id, nil); err == nil {
		t.Fatal("ребёнок поменял теги")
	}
	if err := a.SetEntryTags(admin, id, nil); err != nil || a.store.Snapshot().Entry(id).Tags != nil {
		t.Fatalf("убрать все теги у записи с текстом: %v", err)
	}
	// У записи без текста нельзя убрать последний тег, пока не дописали.
	if err := a.SetEntryTags(admin, factID, nil); err == nil {
		t.Fatal("запись без текста осталась без тегов")
	}
	a.AppendEntry(admin, factID, "в кино не сходили")
	if err := a.SetEntryTags(admin, factID, nil); err != nil {
		t.Fatalf("после дописки теги можно убрать: %v", err)
	}
	if err := a.AppendEntry(admin, 999999, "x"); err == nil {
		t.Fatal("дописка к несуществующей записи")
	}
	if n := len(a.store.Snapshot().Journal); n != 2 {
		t.Fatalf("записи не должны пропадать: %d", n)
	}
}

func TestTodoStatusesAndNotices(t *testing.T) {
	a, ft, now := setup(t)
	ctx := context.Background()
	kid := approveKid(t, a, ctx)
	a.HandleUpdate(ctx, msgUpdate(adminID, "Макс", "/start"))
	a.RequestAccess(ctx, auth.User{ID: wifeID, FirstName: "Анна"}, true)
	a.Decide(ctx, adminID, wifeID, true, false)
	a.HandleUpdate(ctx, msgUpdate(wifeID, "Анна", "/start"))
	a.HandleUpdate(ctx, msgUpdate(kidID, "Миша", "/start"))
	admin, wife := *a.Member(adminID), *a.Member(wifeID)
	ids, _ := a.AddItems(ctx, admin, AddReq{List: state.ListTodo, Texts: []string{"починить кран"}})
	id := ids[0]
	loc := now.Location()
	day := func(d int) string { return now.AddDate(0, 0, d).In(loc).Format("2006-01-02") }

	// «Не рассчитывай» — про выбранного взрослого, а не про того, кто поставил.
	if err := a.SetTodoStatus(admin, id, StatusReq{Status: state.StatusNoCount, Who: wifeID}); err != nil {
		t.Fatal(err)
	}
	if err := a.SetTodoStatus(admin, id, StatusReq{Status: state.StatusNoCount, Who: kidID}); err == nil {
		t.Fatal("«не рассчитывай» на ребёнка")
	}
	if err := a.SetTodoStatus(kid, id, StatusReq{}); err == nil {
		t.Fatal("ребёнок поменял статус дела")
	}
	if err := a.SetTodoStatus(admin, id, StatusReq{Status: state.StatusDue}); err == nil {
		t.Fatal("«сделаю до» без даты")
	}
	// Повтор того же статуса в историю не пишется.
	a.SetTodoStatus(admin, id, StatusReq{Status: state.StatusNoCount, Who: wifeID})
	a.SetTodoStatus(wife, id, StatusReq{Status: state.StatusDue, Date: day(1)})
	a.SetTodoStatus(wife, id, StatusReq{Status: state.StatusDue, Date: day(2)})
	it := *a.store.Snapshot().Item(id)
	if it.Status != state.StatusDue || it.StatusDate != day(2) || it.StatusWho != 0 || len(it.Log) != 3 ||
		it.Log[0].WhoName != "Анна" || it.Log[0].ByName != "Макс" || it.Log[2].Date != day(2) {
		t.Fatalf("статус и история: %+v", it)
	}

	// Личное напоминание: только своё, в будущем.
	if err := a.AddTodoReminder(admin, id, now.Add(-time.Hour).In(loc).Format("2006-01-02T15:04")); err == nil {
		t.Fatal("напоминание в прошлом")
	}
	remAt := now.Add(3 * time.Hour).In(loc)
	if err := a.AddTodoReminder(admin, id, remAt.Format("2006-01-02T15:04")); err != nil {
		t.Fatal(err)
	}
	va, _ := a.ViewFor(adminID)
	vw, _ := a.ViewFor(wifeID)
	find := func(v View) state.Item {
		for _, x := range v.Items {
			if x.ID == id {
				return x
			}
		}
		return state.Item{}
	}
	if len(find(va).Reminders) != 1 || len(find(vw).Reminders) != 0 {
		t.Fatal("личные напоминания должен видеть только их хозяин")
	}
	rid := find(va).Reminders[0].ID
	if err := a.DeleteTodoReminder(wife, id, rid); err == nil {
		t.Fatal("чужое напоминание удалено")
	}

	// Личное напоминание приходит только хозяину и потом исчезает.
	ft.reset()
	*now = remAt.Add(time.Minute)
	a.checkTodoNotices(ctx)
	msgs := ft.sent("sendMessage")
	if len(msgs) != 1 || msgs[0].Params["chat_id"].(float64) != adminID || !strings.Contains(msgs[0].Params["text"].(string), "напомнить") {
		t.Fatalf("личное напоминание: %+v", msgs)
	}
	if a.store.Snapshot().Item(id).Reminders != nil {
		t.Fatal("сработавшее напоминание должно исчезнуть")
	}

	// В дату статуса — всем взрослым (не ребёнку) в 12:00, один раз.
	ft.reset()
	d2 := now.AddDate(0, 0, 2).In(loc)
	*now = time.Date(d2.Year(), d2.Month(), d2.Day(), 11, 59, 0, 0, loc)
	a.checkTodoNotices(ctx)
	if n := len(ft.sent("sendMessage")); n != 0 {
		t.Fatalf("до 12:00 рано: %d", n)
	}
	*now = time.Date(d2.Year(), d2.Month(), d2.Day(), 12, 0, 30, 0, loc)
	a.checkTodoNotices(ctx)
	a.checkTodoNotices(ctx)
	msgs = ft.sent("sendMessage")
	to := map[float64]bool{}
	for _, m := range msgs {
		to[m.Params["chat_id"].(float64)] = true
		if !strings.Contains(m.Params["text"].(string), "Сегодня срок") || !strings.Contains(m.Params["text"].(string), "менялся 3 раз") {
			t.Fatalf("текст: %s", m.Params["text"])
		}
	}
	if len(msgs) != 2 || !to[adminID] || !to[wifeID] || to[kidID] {
		t.Fatalf("уведомление в дату — всем взрослым один раз: %+v", msgs)
	}

	// Статус «напомнить сегодня», поставленный уже после 12:00, — без уведомления; сделанное — тоже.
	ft.reset()
	a.SetTodoStatus(admin, id, StatusReq{Status: state.StatusRemind, Date: d2.Format("2006-01-02")})
	a.checkTodoNotices(ctx)
	if n := len(ft.sent("sendMessage")); n != 0 {
		t.Fatalf("статус после 12:00 — без уведомления: %d", n)
	}
	done := true
	a.UpdateItem(ctx, wife, id, ItemPatch{Done: &done})
	if l := a.store.Snapshot().Item(id).Log; l[len(l)-1].Kind != "done" || l[len(l)-1].ByName != "Анна" {
		t.Fatalf("в истории нет «сделано»: %+v", l)
	}
	// Снять статус.
	a.SetTodoStatus(admin, id, StatusReq{})
	if it := a.store.Snapshot().Item(id); it.Status != "" || it.StatusAt != nil {
		t.Fatalf("статус не снят: %+v", it)
	}
	// Статусы — только у дел.
	sid, _ := a.AddItems(ctx, admin, AddReq{List: state.ListShop, Texts: []string{"хлеб"}})
	if err := a.SetTodoStatus(admin, sid[0], StatusReq{Status: state.StatusRemind, Date: day(1)}); err == nil {
		t.Fatal("статус у покупки")
	}
}
