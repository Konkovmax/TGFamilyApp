package app

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Konkovmax/TGFamilyApp/internal/state"
)

// EntryReq — новая запись журнала. At — "2006-01-02T15:04" в часовом поясе семьи; пусто — сейчас.
type EntryReq struct {
	Topic string `json:"topic"`
	Text  string `json:"text"`
	At    string `json:"at"`
}

// AddEntry добавляет запись в журнал. Журнал — только для взрослых.
func (a *App) AddEntry(u state.Member, r EntryReq) error {
	if u.Kid {
		return state.ErrForbidden
	}
	text := strings.TrimSpace(r.Text)
	if utf8.RuneCountInString(text) > 500 {
		text = string([]rune(text)[:500])
	}
	if text == "" && r.Topic == "" {
		// С темой можно отметить просто факт, без текста; без темы нужен текст.
		return fmt.Errorf("%w: напиши, что случилось", state.ErrEmpty)
	}
	at := a.now()
	if r.At != "" {
		t, err := time.ParseInLocation("2006-01-02T15:04", r.At, a.cfg.Loc)
		if err != nil {
			return fmt.Errorf("%w: дата и время", state.ErrInvalid)
		}
		at = t
	}
	_, err := a.store.Update(func(st *state.State) error {
		if r.Topic != "" && !st.HasCategory(state.ListJournal, r.Topic) {
			return fmt.Errorf("%w: нет такой темы", state.ErrInvalid)
		}
		st.Journal = append(st.Journal, state.Entry{
			ID: st.NewID(), Topic: r.Topic, Text: text, At: at.UTC(), By: u.ID, ByName: u.Name,
		})
		return nil
	})
	return err
}

// DeleteEntry удаляет запись: свою — любой взрослый, чужую — администратор.
func (a *App) DeleteEntry(u state.Member, id int64) error {
	if u.Kid {
		return state.ErrForbidden
	}
	_, err := a.store.Update(func(st *state.State) error {
		for i, e := range st.Journal {
			if e.ID != id {
				continue
			}
			if e.By != u.ID && !u.Admin {
				return state.ErrForbidden
			}
			st.Journal = append(st.Journal[:i], st.Journal[i+1:]...)
			return nil
		}
		return state.ErrNotFound
	})
	return err
}
