// Package state — всё состояние приложения в одном JSON-файле.
//
// Как это работает: текущее состояние никогда не меняется «на месте».
// Update делает копию (через JSON), применяет изменение к копии, пишет её на диск
// (через временный файл и rename) и только потом подменяет текущее.
// Поэтому снимок, который отдал Snapshot(), можно спокойно читать без блокировок.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Списки.
const (
	ListShop    = "shop"    // покупки
	ListTodo    = "todo"    // дела
	ListKids    = "kids"    // дела детей (с баллами)
	ListWish    = "wish"    // желания детей (у каждой позиции владелец-ребёнок)
	ListJournal = "journal" // только для тем журнала, позиций с таким списком нет
)

// ValidList сообщает, существует ли такой список позиций.
func ValidList(l string) bool {
	return l == ListShop || l == ListTodo || l == ListKids || l == ListWish
}

// ValidCategoryList — у каких списков бывают категории (у журнала — темы).
func ValidCategoryList(l string) bool { return l == ListShop || l == ListTodo || l == ListJournal }

// Статусы участника.
type Status string

const (
	StatusNone     Status = "none" // ни разу не запрашивал доступ
	StatusPending  Status = "pending"
	StatusApproved Status = "approved"
	StatusDenied   Status = "denied"
)

var (
	ErrNotFound  = errors.New("не найдено")
	ErrEmpty     = errors.New("пустой текст")
	ErrForbidden = errors.New("нет прав")
	ErrInvalid   = errors.New("неверные данные")
)

// Member — участник семьи (или тот, кто просит доступ).
type Member struct {
	ID          int64      `json:"id"`
	Name        string     `json:"name"`
	Username    string     `json:"username,omitempty"`
	Status      Status     `json:"status"`
	Admin       bool       `json:"admin"`
	Kid         bool       `json:"kid,omitempty"` // ребёнок: не видит журнал и отметку «подарено»
	Notify      bool       `json:"notify"`        // хочет уведомления о новых покупках и делах
	CanMessage  bool       `json:"can_message"`   // бот может ему писать (нажал Start или разрешил в приложении)
	RequestedAt *time.Time `json:"requested_at,omitempty"`
	JoinedAt    *time.Time `json:"joined_at,omitempty"`
	Collapsed   []string   `json:"collapsed,omitempty"` // свёрнутые категории: "список:категория", у каждого свои
}

// CollapseKey — ключ свёрнутой категории в Member.Collapsed.
func CollapseKey(list, category string) string { return list + ":" + category }

// Item — позиция в списке покупок, дел или детских дел.
type Item struct {
	ID        int64      `json:"id"`
	List      string     `json:"list"`
	Category  string     `json:"category"` // "" — без категории
	Order     float64    `json:"order"`
	Text      string     `json:"text"`              // по-английски (пока перевод не готов — как ввели)
	TextRU    string     `json:"text_ru,omitempty"` // по-русски
	Pending   bool       `json:"pending,omitempty"` // перевод ещё не получен
	Fixed     bool       `json:"fixed,omitempty"`   // перевод исправлен вручную — не переводить заново
	Done      bool       `json:"done"`
	DoneAt    *time.Time `json:"done_at,omitempty"`
	AddedBy   int64      `json:"added_by"`
	AddedName string     `json:"added_name"`
	CreatedAt time.Time  `json:"created_at"`
	Points    int        `json:"points,omitempty"`   // только для детских дел
	Always    bool       `json:"always,omitempty"`   // детское дело, которое после выполнения остаётся в списке
	Owner     int64      `json:"owner,omitempty"`    // желание: чьё (ID ребёнка)
	Priority  int        `json:"priority,omitempty"` // желание: 1 — очень хочет, 2 — хочет, 3 — когда-нибудь

	// Только для дел (ListTodo): статус, история и личные напоминания.
	Status     string         `json:"status,omitempty"`      // "" | nocount | due | remind
	StatusDate string         `json:"status_date,omitempty"` // "2006-01-02" — для due и remind
	StatusWho  int64          `json:"status_who,omitempty"`  // nocount: на кого не рассчитывать
	StatusAt   *time.Time     `json:"status_at,omitempty"`   // когда поставили статус
	Log        []ItemLog      `json:"log,omitempty"`         // история изменений — показывается как комментарии
	Reminders  []ItemReminder `json:"reminders,omitempty"`   // личные доп. напоминания (каждый видит только свои)
}

// Статусы дел.
const (
	StatusNoCount = "nocount" // не рассчитывай на такого-то: сделает другой
	StatusDue     = "due"     // сделаю до даты
	StatusRemind  = "remind"  // напомнить в дату
)

// ItemLog — строка истории дела. Kind: status (поставили или сняли статус), done, undone.
type ItemLog struct {
	At      time.Time `json:"at"`
	By      int64     `json:"by"`
	ByName  string    `json:"by_name"`
	Kind    string    `json:"kind"`
	Status  string    `json:"status,omitempty"`
	Date    string    `json:"date,omitempty"`
	Who     int64     `json:"who,omitempty"`
	WhoName string    `json:"who_name,omitempty"`
}

// ItemReminder — личное напоминание о деле: придёт только User.
type ItemReminder struct {
	ID   int64     `json:"id"`
	User int64     `json:"user"`
	At   time.Time `json:"at"`
}

// Entry — запись в журнале: что случилось и когда. Тема необязательна.
type Entry struct {
	ID     int64       `json:"id"`
	Topic  string      `json:"topic,omitempty"` // устарело: была одна тема, теперь — Tags
	Tags   []string    `json:"tags,omitempty"`  // теги записи (их список — Categories[ListJournal])
	Notes  []EntryNote `json:"notes,omitempty"` // дописки: старый текст не меняется, только дописывается
	Text   string      `json:"text,omitempty"`
	At     time.Time   `json:"at"`
	By     int64       `json:"by"`
	ByName string      `json:"by_name"`
}

// Completion — кто и когда выполнил детское дело (для статистики баллов).
type Completion struct {
	ID       int64     `json:"id"`
	ItemID   int64     `json:"item_id"`
	Text     string    `json:"text"`
	UserID   int64     `json:"user_id"`
	UserName string    `json:"user_name"`
	Points   int       `json:"points"`
	At       time.Time `json:"at"`
}

// Reminder — одно напоминание: за сколько минут до события.
type Reminder struct {
	On  bool `json:"on"`
	Min int  `json:"min"`
}

// DefaultReminders — по умолчанию включено только «за день».
func DefaultReminders() []Reminder {
	return []Reminder{{On: true, Min: 24 * 60}, {On: false, Min: 3 * 60}, {On: false, Min: 60}}
}

// Event — событие: разовое (Date) или еженедельное (Weekday).
type Event struct {
	ID        int64      `json:"id"`
	Title     string     `json:"title"`
	TitleRU   string     `json:"title_ru,omitempty"`
	Pending   bool       `json:"pending,omitempty"`
	Fixed     bool       `json:"fixed,omitempty"`
	Weekly    bool       `json:"weekly"`
	Weekday   int        `json:"weekday,omitempty"` // 1 = понедельник … 7 = воскресенье
	Date      string     `json:"date,omitempty"`    // для разового: 2026-12-05
	Time      string     `json:"time"`              // 19:00
	Car       bool       `json:"car"`
	Who       []int64    `json:"who,omitempty"` // кому напоминать; пусто — всем
	Reminders []Reminder `json:"reminders"`
	CreatedBy int64      `json:"created_by"`
	CreatedAt time.Time  `json:"created_at"`
}

// Card — карточка слова для повторения (у каждого свои).
type Card struct {
	ID      int64     `json:"id"`
	UserID  int64     `json:"user_id"`
	EN      string    `json:"en"`
	RU      string    `json:"ru"`
	Box     int       `json:"box"` // 1…5: чем больше, тем реже показываем
	Due     time.Time `json:"due"`
	Reveals int       `json:"reveals"` // сколько раз нажимали «перевести»
	Added   time.Time `json:"added"`
}

// State — всё, что хранится в state.json.
type State struct {
	Rev         int64                `json:"rev"`
	NextID      int64                `json:"next_id"`
	Members     []Member             `json:"members"`
	Items       []Item               `json:"items"`
	Categories  map[string][]string  `json:"categories"`
	CatMemory   map[string]string    `json:"cat_memory"` // "shop|milk" → "Продукты": куда класть в следующий раз
	Completions []Completion         `json:"completions"`
	Events      []Event              `json:"events"`
	Cards       []Card               `json:"cards"`
	Journal     []Entry              `json:"journal"`
	Sent        map[string]time.Time `json:"sent"`               // уже отправленные напоминания
	TrCache     map[string]string    `json:"tr_cache"`           // кеш переводов
	BotChats    map[string]bool      `json:"bot_chats"`          // кто нажал Start у бота (ключ — ID строкой)
	BackupAt    time.Time            `json:"backup_at,omitzero"` // когда бот последний раз сам присылал резервную копию
}

// EntryNote — дописка к записи журнала: кто и когда.
type EntryNote struct {
	Text   string    `json:"text"`
	At     time.Time `json:"at"`
	By     int64     `json:"by"`
	ByName string    `json:"by_name"`
}

// Entry — запись журнала по ID (для изменения внутри Update).
func (s *State) Entry(id int64) *Entry {
	for i := range s.Journal {
		if s.Journal[i].ID == id {
			return &s.Journal[i]
		}
	}
	return nil
}

// HasTag — есть ли у записи тег.
func (e Entry) HasTag(t string) bool {
	for _, x := range e.Tags {
		if x == t {
			return true
		}
	}
	return false
}

// DefaultCategories — категории, с которых начинаем.
func DefaultCategories() map[string][]string {
	return map[string][]string{
		ListShop:    {"Продукты", "Хозтовары", "Аптека", "Другое"},
		ListTodo:    {"Дом", "Машина", "Документы", "Другое"},
		ListKids:    {},
		ListJournal: {}, // тем по умолчанию нет
	}
}

func newState() *State {
	s := &State{NextID: 1}
	s.normalize()
	return s
}

// normalize заполняет пустые карты и списки после загрузки.
func (s *State) normalize() {
	if s.NextID < 1 {
		s.NextID = 1
	}
	if s.Categories == nil {
		s.Categories = DefaultCategories()
	}
	for _, l := range []string{ListShop, ListTodo, ListKids, ListJournal} {
		if s.Categories[l] == nil {
			s.Categories[l] = []string{}
		}
	}
	if s.CatMemory == nil {
		s.CatMemory = map[string]string{}
	}
	if s.Sent == nil {
		s.Sent = map[string]time.Time{}
	}
	if s.TrCache == nil {
		s.TrCache = map[string]string{}
	}
	if s.BotChats == nil {
		s.BotChats = map[string]bool{}
	}
	if s.Members == nil {
		s.Members = []Member{}
	}
	// Журнал: одна тема → список тегов.
	for i := range s.Journal {
		if e := &s.Journal[i]; e.Topic != "" {
			if !e.HasTag(e.Topic) {
				e.Tags = append(e.Tags, e.Topic)
			}
			e.Topic = ""
		}
	}
	if s.Items == nil {
		s.Items = []Item{}
	}
	if s.Completions == nil {
		s.Completions = []Completion{}
	}
	if s.Events == nil {
		s.Events = []Event{}
	}
	if s.Cards == nil {
		s.Cards = []Card{}
	}
	if s.Journal == nil {
		s.Journal = []Entry{}
	}
}

// NewID выдаёт следующий идентификатор (общий для всех сущностей).
func (s *State) NewID() int64 {
	id := s.NextID
	s.NextID++
	return id
}

// Member возвращает указатель на участника (внутри копии из Update) или nil.
func (s *State) Member(id int64) *Member {
	for i := range s.Members {
		if s.Members[i].ID == id {
			return &s.Members[i]
		}
	}
	return nil
}

// Item возвращает указатель на позицию или nil.
func (s *State) Item(id int64) *Item {
	for i := range s.Items {
		if s.Items[i].ID == id {
			return &s.Items[i]
		}
	}
	return nil
}

// Event возвращает указатель на событие или nil.
func (s *State) Event(id int64) *Event {
	for i := range s.Events {
		if s.Events[i].ID == id {
			return &s.Events[i]
		}
	}
	return nil
}

// Approved — участники с доступом.
func (s *State) Approved() []Member {
	var out []Member
	for _, m := range s.Members {
		if m.Status == StatusApproved {
			out = append(out, m)
		}
	}
	return out
}

// HasCategory проверяет, есть ли категория в списке.
func (s *State) HasCategory(list, name string) bool {
	if name == "" {
		return true
	}
	for _, c := range s.Categories[list] {
		if c == name {
			return true
		}
	}
	return false
}

// NextOrder — порядковый номер для новой позиции в конце категории.
func (s *State) NextOrder(list, cat string) float64 {
	max := 0.0
	for _, it := range s.Items {
		if it.List == list && it.Category == cat && it.Order > max {
			max = it.Order
		}
	}
	return max + 1
}

// MemoryKey — ключ для запоминания категории по тексту.
func MemoryKey(list, text string) string {
	return list + "|" + strings.ToLower(strings.TrimSpace(text))
}

// ---------- Хранилище ----------

// Store хранит текущее состояние и пишет его в файл.
type Store struct {
	mu   sync.Mutex
	path string
	cur  *State
	raw  []byte
}

// Open загружает state.json из папки dir. Если его нет, но есть list.json
// от первой версии — переносит оттуда список покупок.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("создать %s: %w", dir, err)
	}
	s := &Store{path: filepath.Join(dir, "state.json")}

	b, err := os.ReadFile(s.path)
	switch {
	case err == nil:
		st := &State{}
		if err := json.Unmarshal(b, st); err != nil {
			return nil, fmt.Errorf("разобрать %s: %w", s.path, err)
		}
		st.normalize()
		return s, s.set(st)
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("прочитать %s: %w", s.path, err)
	}

	st := newState()
	if err := migrateV1(filepath.Join(dir, "list.json"), st); err != nil {
		return nil, err
	}
	if err := s.set(st); err != nil {
		return nil, err
	}
	return s, s.save(s.raw)
}

func (s *Store) set(st *State) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	s.cur, s.raw = st, b
	return nil
}

// Raw — копия state.json как он лежит на диске: для резервной копии.
func (s *Store) Raw() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.raw...)
}

// Snapshot — текущее состояние только для чтения. Менять его нельзя.
func (s *Store) Snapshot() *State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur
}

// Update применяет fn к копии состояния, сохраняет и делает её текущей.
// Если fn вернула ошибку, ничего не меняется.
func (s *Store) Update(fn func(*State) error) (*State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	next := &State{}
	if err := json.Unmarshal(s.raw, next); err != nil {
		return nil, err
	}
	next.normalize()
	if err := fn(next); err != nil {
		return nil, err
	}
	next.Rev++
	b, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := s.save(b); err != nil {
		return nil, err
	}
	s.cur, s.raw = next, b
	return next, nil
}

func (s *Store) save(b []byte) error {
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return fmt.Errorf("записать %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("заменить %s: %w", s.path, err)
	}
	return nil
}

// migrateV1 переносит список из первой версии (list.json). Текст там русский —
// помечаем позиции Pending, их переведёт фоновая задача.
func migrateV1(path string, st *State) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("прочитать %s: %w", path, err)
	}
	var v1 struct {
		Items []struct {
			Text      string     `json:"text"`
			Done      bool       `json:"done"`
			AddedBy   int64      `json:"added_by"`
			AddedName string     `json:"added_name"`
			CreatedAt time.Time  `json:"created_at"`
			DoneAt    *time.Time `json:"done_at"`
		} `json:"items"`
	}
	if err := json.Unmarshal(b, &v1); err != nil {
		return fmt.Errorf("разобрать %s: %w", path, err)
	}
	for i, it := range v1.Items {
		st.Items = append(st.Items, Item{
			ID: st.NewID(), List: ListShop, Order: float64(i + 1),
			Text: it.Text, Pending: true, Done: it.Done, DoneAt: it.DoneAt,
			AddedBy: it.AddedBy, AddedName: it.AddedName, CreatedAt: it.CreatedAt,
		})
	}
	return nil
}
