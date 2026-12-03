package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Konkovmax/TGFamilyApp/internal/state"
)

// Если сервер был выключен в момент напоминания, догоняем не дольше этого.
const reminderGrace = 30 * time.Minute

type dueReminder struct {
	key   string
	event state.Event
	at    time.Time // когда само событие
}

// dueReminders — какие напоминания пора отправить сейчас.
func dueReminders(st *state.State, now time.Time, loc *time.Location) []dueReminder {
	var out []dueReminder
	for _, e := range st.Events {
		for _, occ := range e.Occurrences(now.Add(-reminderGrace), now.Add(8*24*time.Hour), loc) {
			for _, r := range e.Reminders {
				if !r.On {
					continue
				}
				fire := occ.Add(-time.Duration(r.Min) * time.Minute)
				if fire.After(now) || now.Sub(fire) > reminderGrace {
					continue
				}
				key := fmt.Sprintf("%d|%s|%d", e.ID, occ.UTC().Format(time.RFC3339), r.Min)
				if _, sent := st.Sent[key]; sent {
					continue
				}
				out = append(out, dueReminder{key, e, occ})
			}
		}
	}
	return out
}

// checkReminders отправляет напоминания о событиях.
func (a *App) checkReminders(ctx context.Context) {
	now := a.now()
	due := dueReminders(a.store.Snapshot(), now, a.cfg.Loc)
	if len(due) == 0 {
		return
	}
	// Сначала отмечаем как отправленные — чтобы при сбое не заспамить повторами.
	_, err := a.store.Update(func(st *state.State) error {
		for _, d := range due {
			st.Sent[d.key] = now.UTC()
		}
		for k, t := range st.Sent {
			if now.Sub(t) > 14*24*time.Hour {
				delete(st.Sent, k)
			}
		}
		return nil
	})
	if err != nil || a.bot == nil {
		return
	}
	st := a.store.Snapshot()
	for _, d := range due {
		text := reminderText(d.event, d.at, now, a.cfg.Loc)
		for _, m := range st.Approved() {
			if !m.CanMessage || (len(d.event.Who) > 0 && !contains(d.event.Who, m.ID)) {
				continue
			}
			_, err := a.bot.SendHTML(ctx, m.ID, text, nil)
			a.handleSendError(m.ID, err)
		}
	}
}

var weekdaysShort = []string{"вс", "пн", "вт", "ср", "чт", "пт", "сб"}
var monthsShort = []string{"", "янв", "фев", "мар", "апр", "мая", "июн", "июл", "авг", "сен", "окт", "ноя", "дек"}

// reminderText: «⏰ Завтра в 19:00 — Horses ‹Лошади› 🚗 нужна машина».
func reminderText(e state.Event, at, now time.Time, loc *time.Location) string {
	at, now = at.In(loc), now.In(loc)
	day := func(t time.Time) time.Time { return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc) }
	days := int(day(at).Sub(day(now)).Hours()/24 + 0.5)
	clock := at.Format("15:04")
	var when string
	switch days {
	case 0:
		left := at.Sub(now).Round(time.Minute)
		when = fmt.Sprintf("Сегодня в %s (через %s)", clock, humanDuration(left))
	case 1:
		when = "Завтра в " + clock
	default:
		when = fmt.Sprintf("%s %d %s в %s", capitalize(weekdaysShort[at.Weekday()]), at.Day(), monthsShort[at.Month()], clock)
	}
	s := fmt.Sprintf("⏰ %s — <b>%s</b>", when, itemLine(e.Title, e.TitleRU))
	if e.Car {
		s += "\n🚗 нужна машина"
	}
	return s
}

func humanDuration(d time.Duration) string {
	if d < time.Hour {
		return fmt.Sprintf("%d мин", int(d.Minutes()))
	}
	h, m := int(d.Hours()), int(d.Minutes())%60
	if m == 0 {
		return fmt.Sprintf("%d ч", h)
	}
	return fmt.Sprintf("%d ч %d мин", h, m)
}

func capitalize(s string) string {
	r := []rune(s)
	if len(r) == 0 {
		return s
	}
	return strings.ToUpper(string(r[0])) + string(r[1:])
}

func contains(ids []int64, id int64) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}
