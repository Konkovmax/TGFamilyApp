package app

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Konkovmax/TGFamilyApp/internal/state"
	"github.com/Konkovmax/TGFamilyApp/internal/translate"
)

// translatePair возвращает английский и русский вариант текста.
// Русский текст переводим на английский, английский — на русский.
// pending=true — перевести не удалось, повторим позже в фоне.
// Найденные переводы складываются в newCache, чтобы потом сохранить их в state.
func (a *App) translatePair(ctx context.Context, st *state.State, newCache map[string]string, text string) (en, ru string, pending bool) {
	from, to := "en", "ru"
	if translate.HasCyrillic(text) {
		from, to = "ru", "en"
	}
	tr, ok := a.cached(st, newCache, text, from, to)
	if !ok {
		if a.tr == nil {
			return text, "", false // перевод выключен
		}
		if a.inBackoff() {
			ok = false
		} else {
			var err error
			tr, err = a.tr.Translate(ctx, text, from, to)
			if err != nil {
				a.noteTranslateError(err)
			} else {
				ok = true
				newCache[cacheKey(text, from, to)] = tr
			}
		}
	}
	if from == "ru" {
		if !ok {
			return text, text, true // пока показываем как есть
		}
		return tr, text, false
	}
	if !ok {
		return text, "", true
	}
	return text, tr, false
}

func (a *App) inBackoff() bool {
	a.trMu.Lock()
	defer a.trMu.Unlock()
	return a.now().Before(a.trBackoff)
}

func cacheKey(text, from, to string) string {
	return from + ">" + to + "|" + strings.ToLower(text)
}

func (a *App) cached(st *state.State, newCache map[string]string, text, from, to string) (string, bool) {
	k := cacheKey(text, from, to)
	if v, ok := newCache[k]; ok {
		return v, true
	}
	v, ok := st.TrCache[k]
	return v, ok
}

func (a *App) noteTranslateError(err error) {
	if errors.Is(err, translate.ErrQuota) {
		a.trMu.Lock()
		a.trBackoff = a.now().Add(time.Hour)
		a.trMu.Unlock()
		a.log.Warn("лимит переводов исчерпан, повторю через час")
		return
	}
	a.log.Warn("перевод не удался", "err", err)
}

// retryTranslations переводит позиции и события, которые не удалось перевести сразу.
func (a *App) retryTranslations(ctx context.Context) {
	if a.tr == nil || a.inBackoff() {
		return
	}
	snap := a.store.Snapshot()
	type job struct {
		item, event int64
		text        string
	}
	var jobs []job
	for _, it := range snap.Items {
		if it.Pending {
			src := it.Text
			if translate.HasCyrillic(it.TextRU) {
				src = it.TextRU
			}
			jobs = append(jobs, job{item: it.ID, text: src})
		}
	}
	for _, e := range snap.Events {
		if e.Pending {
			src := e.Title
			if translate.HasCyrillic(e.TitleRU) {
				src = e.TitleRU
			}
			jobs = append(jobs, job{event: e.ID, text: src})
		}
	}
	if len(jobs) == 0 {
		return
	}
	if len(jobs) > 20 {
		jobs = jobs[:20]
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	newCache := map[string]string{}
	type res struct {
		job
		en, ru string
	}
	var done []res
	for _, j := range jobs {
		en, ru, pending := a.translatePair(ctx, snap, newCache, j.text)
		if pending {
			continue
		}
		done = append(done, res{j, en, ru})
	}
	if len(done) == 0 {
		return
	}
	a.store.Update(func(st *state.State) error {
		for k, v := range newCache {
			st.TrCache[k] = v
		}
		for _, r := range done {
			if r.item != 0 {
				if it := st.Item(r.item); it != nil && it.Pending {
					it.Text, it.TextRU, it.Pending = r.en, r.ru, false
				}
			} else if e := st.Event(r.event); e != nil && e.Pending {
				e.Title, e.TitleRU, e.Pending = r.en, r.ru, false
			}
		}
		return nil
	})
	a.log.Info("досделаны переводы", "count", len(done))
}
