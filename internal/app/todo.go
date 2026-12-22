package app

import (
	"context"
	"fmt"
	"time"

	"github.com/Konkovmax/TGFamilyApp/internal/state"
	"github.com/Konkovmax/TGFamilyApp/internal/tg"
)

// Дела: статусы («не рассчитывай на…», «сделаю до…», «напомнить…»), уведомления и история.

// TodoNoticeHour — во сколько (по времени семьи) всем взрослым приходит уведомление в дату статуса.
const TodoNoticeHour = 12

// Личное напоминание догоняем не дольше этого (если сервер был выключен).
const todoReminderGrace = 12 * time.Hour

// StatusReq — новый статус дела. Пустой Status — снять статус.
type StatusReq struct {
	Status string `json:"status"`
	Date   string `json:"date"` // "2006-01-02"
	Who    int64  `json:"who"`  // для nocount
}

// SetTodoStatus ставит или снимает статус дела и пишет это в историю.
// Кто поставил — ничего не значит: «не рассчитывай» всегда про выбранного человека.
func (a *App) SetTodoStatus(u state.Member, id int64, r StatusReq) error {
	if u.Kid {
		return state.ErrForbidden
	}
	switch r.Status {
	case "":
		r.Date, r.Who = "", 0
	case state.StatusNoCount:
		r.Date = ""
	case state.StatusDue, state.StatusRemind:
		r.Who = 0
		if _, err := time.ParseInLocation("2006-01-02", r.Date, a.cfg.Loc); err != nil {
			return fmt.Errorf("%w: выбери дату", state.ErrInvalid)
		}
	default:
		return state.ErrInvalid
	}
	_, err := a.store.Update(func(st *state.State) error {
		it := st.Item(id)
		if it == nil {
			return state.ErrNotFound
		}
		if it.List != state.ListTodo {
			return fmt.Errorf("%w: статусы — только у дел", state.ErrInvalid)
		}
		whoName := ""
		if r.Status == state.StatusNoCount {
			w := st.Member(r.Who)
			if w == nil || w.Status != state.StatusApproved || w.Kid {
				return fmt.Errorf("%w: выбери, на кого не рассчитывать", state.ErrInvalid)
			}
			whoName = w.Name
		}
		if it.Status == r.Status && it.StatusDate == r.Date && it.StatusWho == r.Who {
			return nil // ничего не поменялось — в историю не пишем
		}
		now := a.now().UTC()
		it.Status, it.StatusDate, it.StatusWho = r.Status, r.Date, r.Who
		it.StatusAt = &now
		if r.Status == "" {
			it.StatusAt = nil
		}
		it.Log = append(it.Log, state.ItemLog{
			At: now, By: u.ID, ByName: u.Name, Kind: "status",
			Status: r.Status, Date: r.Date, Who: r.Who, WhoName: whoName,
		})
		return nil
	})
	return err
}

// AddTodoReminder добавляет личное напоминание о деле: придёт только этому человеку.
// at — "2006-01-02T15:04" по времени семьи.
func (a *App) AddTodoReminder(u state.Member, id int64, at string) error {
	t, err := time.ParseInLocation("2006-01-02T15:04", at, a.cfg.Loc)
	if err != nil {
		return fmt.Errorf("%w: дата и время", state.ErrInvalid)
	}
	if !t.After(a.now()) {
		return fmt.Errorf("%w: это время уже прошло", state.ErrInvalid)
	}
	_, err = a.store.Update(func(st *state.State) error {
		it := st.Item(id)
		if it == nil {
			return state.ErrNotFound
		}
		if it.List != state.ListTodo {
			return state.ErrInvalid
		}
		mine := 0
		for _, r := range it.Reminders {
			if r.User == u.ID {
				mine++
			}
		}
		if mine >= 10 {
			return fmt.Errorf("%w: не больше 10 напоминаний", state.ErrInvalid)
		}
		it.Reminders = append(it.Reminders, state.ItemReminder{ID: st.NewID(), User: u.ID, At: t.UTC()})
		return nil
	})
	return err
}

// DeleteTodoReminder убирает своё напоминание.
func (a *App) DeleteTodoReminder(u state.Member, id, rid int64) error {
	_, err := a.store.Update(func(st *state.State) error {
		it := st.Item(id)
		if it == nil {
			return state.ErrNotFound
		}
		for i, r := range it.Reminders {
			if r.ID == rid {
				if r.User != u.ID {
					return state.ErrForbidden
				}
				it.Reminders = append(it.Reminders[:i], it.Reminders[i+1:]...)
				if len(it.Reminders) == 0 {
					it.Reminders = nil
				}
				return nil
			}
		}
		return state.ErrNotFound
	})
	return err
}

type todoNotice struct {
	key    string
	item   state.Item
	kind   string  // due | remind | mine
	to     []int64 // кому
	remind int64   // ID личного напоминания (kind == mine)
}

// dueTodoNotices — что из дел пора прислать сейчас.
func dueTodoNotices(st *state.State, now time.Time, loc *time.Location) []todoNotice {
	local := now.In(loc)
	today := local.Format("2006-01-02")
	noon := time.Date(local.Year(), local.Month(), local.Day(), TodoNoticeHour, 0, 0, 0, loc)
	var adults []int64
	for _, m := range st.Approved() {
		if !m.Kid && m.CanMessage {
			adults = append(adults, m.ID)
		}
	}
	var out []todoNotice
	for _, it := range st.Items {
		if it.List != state.ListTodo || it.Done {
			continue
		}
		// В дату статуса — всем взрослым в 12:00. Если статус поставили уже после 12:00 этого дня — не шлём.
		if (it.Status == state.StatusDue || it.Status == state.StatusRemind) && it.StatusDate == today && !local.Before(noon) &&
			(it.StatusAt == nil || it.StatusAt.Before(noon)) {
			key := fmt.Sprintf("todo|%d|%s|%s", it.ID, it.Status, it.StatusDate)
			if _, sent := st.Sent[key]; !sent && len(adults) > 0 {
				out = append(out, todoNotice{key: key, item: it, kind: it.Status, to: adults})
			}
		}
		for _, r := range it.Reminders {
			if r.At.After(now) || now.Sub(r.At) > todoReminderGrace {
				continue
			}
			key := fmt.Sprintf("todorem|%d", r.ID)
			if _, sent := st.Sent[key]; !sent {
				out = append(out, todoNotice{key: key, item: it, kind: "mine", to: []int64{r.User}, remind: r.ID})
			}
		}
	}
	return out
}

// checkTodoNotices присылает уведомления по делам.
func (a *App) checkTodoNotices(ctx context.Context) {
	now := a.now()
	due := dueTodoNotices(a.store.Snapshot(), now, a.cfg.Loc)
	if len(due) == 0 {
		return
	}
	// Сначала отмечаем как отправленные (и убираем сработавшие личные напоминания) — чтобы не заспамить.
	_, err := a.store.Update(func(st *state.State) error {
		for _, d := range due {
			st.Sent[d.key] = now.UTC()
			if d.kind != "mine" {
				continue
			}
			if it := st.Item(d.item.ID); it != nil {
				for i, r := range it.Reminders {
					if r.ID == d.remind {
						it.Reminders = append(it.Reminders[:i], it.Reminders[i+1:]...)
						break
					}
				}
				if len(it.Reminders) == 0 {
					it.Reminders = nil
				}
			}
		}
		return nil
	})
	if err != nil || a.bot == nil {
		return
	}
	st := a.store.Snapshot()
	for _, d := range due {
		text := todoNoticeText(d)
		for _, uid := range d.to {
			if m := st.Member(uid); m == nil || !m.CanMessage {
				continue
			}
			_, err := a.bot.SendHTML(ctx, uid, text, a.openKeyboard())
			a.handleSendError(uid, err)
		}
	}
}

func todoNoticeText(d todoNotice) string {
	line := "<b>" + itemLine(d.item.Text, d.item.TextRU) + "</b>"
	switch d.kind {
	case state.StatusDue:
		return "📅 Сегодня срок по делу: " + line + "\n" + statusNote(d.item.Log)
	case state.StatusRemind:
		return "🔔 Напоминание по делу: " + line + "\n" + statusNote(d.item.Log)
	default:
		return "⏰ Ты просил(а) напомнить: " + line
	}
}

// statusNote — кто и когда поставил текущий статус, и сколько раз дату уже меняли.
func statusNote(log []state.ItemLog) string {
	changes := 0
	var last state.ItemLog
	for _, l := range log {
		if l.Kind == "status" {
			changes++
			last = l
		}
	}
	s := "Поставил(а) " + tg.Esc(last.ByName)
	if changes > 1 {
		s += fmt.Sprintf(" · статус менялся %d раз", changes)
	}
	return s
}
