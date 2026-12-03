package app

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Konkovmax/TGFamilyApp/internal/state"
	"github.com/Konkovmax/TGFamilyApp/internal/tg"
)

// notifier копит добавленные позиции по автору и отдаёт их пачкой,
// когда автор `delay` ничего не добавлял (но не позже `maxWait` от первого добавления).
type notifier struct {
	mu      sync.Mutex
	delay   time.Duration
	maxWait time.Duration
	pending map[int64]*batch
}

type batch struct {
	ids         []int64
	first, last time.Time
}

func newNotifier(delay, maxWait time.Duration) *notifier {
	return &notifier{delay: delay, maxWait: maxWait, pending: map[int64]*batch{}}
}

func (n *notifier) add(author int64, ids []int64, now time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	b := n.pending[author]
	if b == nil {
		b = &batch{first: now}
		n.pending[author] = b
	}
	b.ids = append(b.ids, ids...)
	b.last = now
}

// due забирает пачки, которые пора отправить.
func (n *notifier) due(now time.Time) map[int64][]int64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := map[int64][]int64{}
	for author, b := range n.pending {
		if now.Sub(b.last) >= n.delay || now.Sub(b.first) >= n.maxWait {
			out[author] = b.ids
			delete(n.pending, author)
		}
	}
	return out
}

// flushNotifications рассылает готовые пачки всем, кроме автора.
func (a *App) flushNotifications(ctx context.Context) {
	if a.bot == nil {
		return
	}
	for author, ids := range a.notifier.due(a.now()) {
		st := a.store.Snapshot()
		text := notificationText(st, author, ids)
		if text == "" {
			continue // всё уже купили или удалили
		}
		for _, m := range st.Approved() {
			if m.ID == author || !m.Notify || !m.CanMessage {
				continue
			}
			_, err := a.bot.SendHTML(ctx, m.ID, text, a.openKeyboard())
			a.handleSendError(m.ID, err)
		}
	}
}

// notificationText: «Анна добавила в покупки: • milk ‹молоко› …». Перевод спрятан под спойлер.
func notificationText(st *state.State, author int64, ids []int64) string {
	name := "Кто-то"
	if m := st.Member(author); m != nil {
		name = m.Name
	}
	byList := map[string][]state.Item{}
	for _, id := range ids {
		if it := st.Item(id); it != nil && !it.Done {
			byList[it.List] = append(byList[it.List], *it)
		}
	}
	if len(byList) == 0 {
		return ""
	}
	titles := map[string]string{state.ListShop: "🛒 в покупки", state.ListTodo: "✅ в дела"}
	lists := make([]string, 0, len(byList))
	for l := range byList {
		lists = append(lists, l)
	}
	sort.Strings(lists)
	var b strings.Builder
	for i, l := range lists {
		if i > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "<b>%s</b> добавил(а) %s:", tg.Esc(name), titles[l])
		for _, it := range byList[l] {
			b.WriteString("\n• " + itemLine(it.Text, it.TextRU))
		}
	}
	return b.String()
}

// itemLine — английский текст и русский под спойлером (если он отличается).
func itemLine(en, ru string) string {
	s := tg.Esc(en)
	if ru != "" && !strings.EqualFold(ru, en) {
		s += " <tg-spoiler>" + tg.Esc(ru) + "</tg-spoiler>"
	}
	return s
}

// openKeyboard — кнопка «Открыть» под сообщением бота.
func (a *App) openKeyboard() *tg.Keyboard {
	if a.cfg.AppURL == "" {
		return nil
	}
	return &tg.Keyboard{InlineKeyboard: [][]tg.Button{{{Text: "Открыть", WebApp: &tg.WebAppInfo{URL: a.cfg.AppURL}}}}}
}
