package app

import (
	"context"
	"errors"
	"fmt"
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
				newCache[a.cacheKey(text, from, to)] = tr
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

// fixKey — ключ ручного исправления: оно важнее любого переводчика.
func fixKey(text, from, to string) string {
	return "fix|" + from + ">" + to + "|" + strings.ToLower(text)
}

// rememberFix запоминает пару «русский ↔ английский», исправленную вручную.
func rememberFix(st *state.State, en, ru string) {
	if en == "" || ru == "" {
		return
	}
	st.TrCache[fixKey(ru, "ru", "en")] = en
	st.TrCache[fixKey(en, "en", "ru")] = ru
}

func (a *App) inBackoff() bool {
	a.trMu.Lock()
	defer a.trMu.Unlock()
	return a.now().Before(a.trBackoff)
}

// cacheKey — у каждого переводчика свой кеш: сменили сервис — старые (плохие) переводы не мешают.
func (a *App) cacheKey(text, from, to string) string {
	name := "none"
	if a.tr != nil {
		name = a.tr.Name()
	}
	return name + "|" + from + ">" + to + "|" + strings.ToLower(text)
}

func (a *App) cached(st *state.State, newCache map[string]string, text, from, to string) (string, bool) {
	if v, ok := st.TrCache[fixKey(text, from, to)]; ok {
		return v, true
	}
	k := a.cacheKey(text, from, to)
	if v, ok := newCache[k]; ok {
		return v, true
	}
	v, ok := st.TrCache[k]
	return v, ok
}

func (a *App) noteTranslateError(err error) {
	a.trMu.Lock()
	a.trLastErr, a.trLastErrAt = err.Error(), a.now()
	a.trMu.Unlock()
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

// TranslatorError — последняя ошибка перевода за 6 часов (для настроек).
func (a *App) TranslatorError() string {
	a.trMu.Lock()
	defer a.trMu.Unlock()
	if a.trLastErr == "" || a.now().Sub(a.trLastErrAt) > 6*time.Hour {
		return ""
	}
	return a.trLastErr
}

// RetranslateAll переводит заново всё, что не исправляли вручную (например, после смены сервиса).
// Работает в фоне, с паузами, чтобы не упереться в лимит запросов в минуту.
func (a *App) RetranslateAll(u state.Member) (int, error) {
	if !u.Admin {
		return 0, state.ErrForbidden
	}
	if a.tr == nil {
		return 0, fmt.Errorf("%w: перевод выключен", state.ErrInvalid)
	}
	a.trMu.Lock()
	if a.retranslating {
		a.trMu.Unlock()
		return 0, fmt.Errorf("%w: уже идёт", state.ErrInvalid)
	}
	a.retranslating = true
	a.trMu.Unlock()

	type job struct {
		item, event int64
		src         string
	}
	var jobs []job
	snap := a.store.Snapshot()
	source := func(en, ru string) string {
		if translate.HasCyrillic(ru) {
			return ru
		}
		return en
	}
	for _, it := range snap.Items {
		if !it.Fixed {
			jobs = append(jobs, job{item: it.ID, src: source(it.Text, it.TextRU)})
		}
	}
	for _, e := range snap.Events {
		if !e.Fixed {
			jobs = append(jobs, job{event: e.ID, src: source(e.Title, e.TitleRU)})
		}
	}

	go func() {
		defer func() { a.trMu.Lock(); a.retranslating = false; a.trMu.Unlock() }()
		done := 0
		for _, j := range jobs {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			newCache := map[string]string{}
			en, ru, pending := a.translatePair(ctx, a.store.Snapshot(), newCache, j.src)
			cancel()
			if pending {
				if a.inBackoff() {
					break // упёрлись в лимит — остальное досделает фоновая задача
				}
				continue
			}
			a.store.Update(func(st *state.State) error {
				for k, v := range newCache {
					st.TrCache[k] = v
				}
				if j.item != 0 {
					if it := st.Item(j.item); it != nil && !it.Fixed {
						it.Text, it.TextRU, it.Pending = en, ru, false
					}
				} else if e := st.Event(j.event); e != nil && !e.Fixed {
					e.Title, e.TitleRU, e.Pending = en, ru, false
				}
				return nil
			})
			done++
			if len(newCache) > 0 { // был запрос к сервису — пауза, чтобы не превысить лимит в минуту
				time.Sleep(a.retranslatePause)
			}
		}
		a.log.Info("переведено заново", "count", done, "of", len(jobs))
	}()
	return len(jobs), nil
}
