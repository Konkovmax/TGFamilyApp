package app

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Konkovmax/TGFamilyApp/internal/state"
)

// EntryReq — новая запись журнала. At — "2006-01-02T15:04" в часовом поясе семьи; пусто — сейчас.
type EntryReq struct {
	Tags  []string `json:"tags"`
	Topic string   `json:"topic"` // от старой страницы, открытой до обновления: одна тема = один тег
	Text  string   `json:"text"`
	At    string   `json:"at"`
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
	tags := []string{}
	for _, t := range append(r.Tags, r.Topic) {
		if t = strings.TrimSpace(t); t != "" && !slices.Contains(tags, t) {
			tags = append(tags, t)
		}
	}
	if text == "" && len(tags) == 0 {
		// С тегом можно отметить просто факт, без текста; без тегов нужен текст.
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
		for _, t := range tags {
			if !st.HasCategory(state.ListJournal, t) {
				return fmt.Errorf("%w: нет тега «%s»", state.ErrInvalid, t)
			}
		}
		e := state.Entry{ID: st.NewID(), Text: text, At: at.UTC(), By: u.ID, ByName: u.Name}
		if len(tags) > 0 {
			e.Tags = tags
		}
		st.Journal = append(st.Journal, e)
		return nil
	})
	return err
}

// Записи журнала не удаляются, а старый текст не меняется: можно только дописать и поменять теги.

// AppendEntry дописывает к записи текст — с именем и временем того, кто дописал.
func (a *App) AppendEntry(u state.Member, id int64, text string) error {
	if u.Kid {
		return state.ErrForbidden
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return fmt.Errorf("%w: напиши, что дописать", state.ErrEmpty)
	}
	if utf8.RuneCountInString(text) > 500 {
		text = string([]rune(text)[:500])
	}
	_, err := a.store.Update(func(st *state.State) error {
		e := st.Entry(id)
		if e == nil {
			return state.ErrNotFound
		}
		e.Notes = append(e.Notes, state.EntryNote{Text: text, At: a.now().UTC(), By: u.ID, ByName: u.Name})
		return nil
	})
	return err
}

// SetEntryTags меняет теги записи (добавить, убрать).
func (a *App) SetEntryTags(u state.Member, id int64, tags []string) error {
	if u.Kid {
		return state.ErrForbidden
	}
	clean := []string{}
	for _, t := range tags {
		if t = strings.TrimSpace(t); t != "" && !slices.Contains(clean, t) {
			clean = append(clean, t)
		}
	}
	_, err := a.store.Update(func(st *state.State) error {
		e := st.Entry(id)
		if e == nil {
			return state.ErrNotFound
		}
		for _, t := range clean {
			if !st.HasCategory(state.ListJournal, t) {
				return fmt.Errorf("%w: нет тега «%s»", state.ErrInvalid, t)
			}
		}
		if len(clean) == 0 && e.Text == "" && len(e.Notes) == 0 {
			return fmt.Errorf("%w: в записи нет текста — оставь хотя бы один тег или сначала допиши", state.ErrInvalid)
		}
		e.Tags = clean
		if len(clean) == 0 {
			e.Tags = nil
		}
		return nil
	})
	return err
}
