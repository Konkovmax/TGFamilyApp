package state

import (
	"fmt"
	"time"
)

// ParseClock разбирает "19:00".
func ParseClock(s string) (h, m int, err error) {
	if _, err = fmt.Sscanf(s, "%d:%d", &h, &m); err != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, fmt.Errorf("время %q: ожидаю ЧЧ:ММ", s)
	}
	return h, m, nil
}

// Validate проверяет поля события.
func (e *Event) Validate() error {
	if _, _, err := ParseClock(e.Time); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if e.Weekly {
		if e.Weekday < 1 || e.Weekday > 7 {
			return fmt.Errorf("%w: день недели 1…7", ErrInvalid)
		}
		e.Date = ""
	} else {
		if _, err := time.Parse("2006-01-02", e.Date); err != nil {
			return fmt.Errorf("%w: дата ГГГГ-ММ-ДД", ErrInvalid)
		}
		e.Weekday = 0
	}
	if len(e.Reminders) != 3 {
		e.Reminders = DefaultReminders()
	}
	for i := range e.Reminders {
		if e.Reminders[i].Min < 5 || e.Reminders[i].Min > 7*24*60 {
			return fmt.Errorf("%w: напоминание от 5 минут до 7 дней", ErrInvalid)
		}
	}
	return nil
}

// Occurrences возвращает моменты события в промежутке [from, to] в часовом поясе loc.
func (e Event) Occurrences(from, to time.Time, loc *time.Location) []time.Time {
	h, m, err := ParseClock(e.Time)
	if err != nil {
		return nil
	}
	var out []time.Time
	if !e.Weekly {
		d, err := time.ParseInLocation("2006-01-02", e.Date, loc)
		if err != nil {
			return nil
		}
		t := time.Date(d.Year(), d.Month(), d.Day(), h, m, 0, 0, loc)
		if !t.Before(from) && !t.After(to) {
			out = append(out, t)
		}
		return out
	}
	start := from.In(loc)
	day := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, loc)
	for ; !day.After(to); day = day.AddDate(0, 0, 1) {
		if isoWeekday(day) != e.Weekday {
			continue
		}
		t := time.Date(day.Year(), day.Month(), day.Day(), h, m, 0, 0, loc)
		if !t.Before(from) && !t.After(to) {
			out = append(out, t)
		}
	}
	return out
}

// isoWeekday: понедельник = 1 … воскресенье = 7.
func isoWeekday(t time.Time) int {
	wd := int(t.Weekday())
	if wd == 0 {
		return 7
	}
	return wd
}
