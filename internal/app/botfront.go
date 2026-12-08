package app

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Konkovmax/TGFamilyApp/internal/auth"
	"github.com/Konkovmax/TGFamilyApp/internal/state"
	"github.com/Konkovmax/TGFamilyApp/internal/tg"
)

// pollBot получает сообщения боту (long polling) и обрабатывает их по одному.
func (a *App) pollBot(ctx context.Context) {
	if err := a.bot.DeleteWebhook(ctx); err != nil {
		a.log.Warn("deleteWebhook", "err", err)
	}
	if me, err := a.bot.GetMe(ctx); err != nil {
		a.log.Error("бот не отвечает — проверь BOT_TOKEN", "err", err)
	} else {
		a.log.Info("бот подключён", "username", me.Username)
		a.botMu.Lock()
		a.botName = me.Username
		a.botMu.Unlock()
	}
	var offset int64
	for ctx.Err() == nil {
		ups, err := a.bot.GetUpdates(ctx, offset, 50)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			a.log.Warn("getUpdates", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			continue
		}
		for _, u := range ups {
			offset = u.UpdateID + 1
			a.safeHandle(ctx, u)
		}
	}
}

func (a *App) safeHandle(ctx context.Context, u tg.Update) {
	defer func() {
		if r := recover(); r != nil {
			a.log.Error("паника при обработке сообщения", "panic", r)
		}
	}()
	a.HandleUpdate(ctx, u)
}

// HandleUpdate обрабатывает одно обновление от Telegram.
func (a *App) HandleUpdate(ctx context.Context, u tg.Update) {
	switch {
	case u.CallbackQuery != nil:
		a.handleCallback(ctx, u.CallbackQuery)
	case u.Message != nil && u.Message.From != nil && u.Message.Chat.Type == "private":
		a.handleMessage(ctx, u.Message)
	}
}

func (a *App) handleCallback(ctx context.Context, q *tg.CallbackQuery) {
	parts := strings.Split(q.Data, ":")
	if len(parts) != 3 || parts[0] != "acc" {
		a.bot.AnswerCallback(ctx, q.ID, "")
		return
	}
	target, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		a.bot.AnswerCallback(ctx, q.ID, "")
		return
	}
	m, err := a.Decide(ctx, q.From.ID, target, parts[1] == "ok" || parts[1] == "kid", parts[1] == "kid")
	switch {
	case errors.Is(err, state.ErrForbidden):
		a.bot.AnswerCallback(ctx, q.ID, "Решать может только администратор")
	case err != nil:
		a.bot.AnswerCallback(ctx, q.ID, "Не получилось: "+err.Error())
	default:
		a.bot.AnswerCallback(ctx, q.ID, "Готово: "+m.Name)
	}
}

func (a *App) handleMessage(ctx context.Context, msg *tg.Message) {
	uid := msg.From.ID
	a.markBotChat(uid)
	text := strings.TrimSpace(msg.Text)
	if text == "" {
		text = strings.TrimSpace(msg.Caption)
	}
	cmd := strings.ToLower(strings.SplitN(text, " ", 2)[0])
	if i := strings.Index(cmd, "@"); i > 0 {
		cmd = cmd[:i] // /list@MyBot → /list
	}

	if cmd == "/start" {
		a.reply(ctx, uid, "Привет! Это семейное приложение: покупки, дела, события и английский.\n\n"+
			"• Нажми «Открыть», чтобы зайти в приложение.\n"+
			"• Или просто пришли мне текст — «молоко, хлеб» — и я добавлю это в покупки. Можно пересылать сообщения из чатов.\n"+
			"• <code>дела: ...</code> — добавить в дела, <code>дети: ...</code> — в дела детей.\n"+
			"• /list — что купить."+a.directLinkLine(), a.openKeyboard())
		return
	}

	st := a.store.Snapshot()
	m := st.Member(uid)
	if a.cfg.Admins[uid] && (m == nil || m.Status != state.StatusApproved) {
		mm, err := a.Touch(auth.User{ID: uid, FirstName: msg.From.FirstName, LastName: msg.From.LastName, Username: msg.From.Username})
		if err == nil {
			m = &mm
		}
	}
	if m == nil || m.Status != state.StatusApproved {
		a.reply(ctx, uid, "У тебя пока нет доступа. Открой приложение и нажми «Запросить доступ».", a.openKeyboard())
		return
	}

	switch cmd {
	case "/list":
		a.reply(ctx, uid, shoppingListText(st), a.openKeyboard())
		return
	case "/help":
		a.reply(ctx, uid, "Пришли текст — добавлю в покупки. <code>дела: ...</code> — в дела, <code>дети: ...</code> — в дела детей. /list — что купить.", nil)
		return
	}
	if strings.HasPrefix(text, "/") {
		a.reply(ctx, uid, "Не знаю такой команды. /help — подсказка.", nil)
		return
	}
	if text == "" {
		a.reply(ctx, uid, "Пока понимаю только текст: пришли, например, «молоко, хлеб».", nil)
		return
	}

	list, rest := parsePrefix(text)
	texts := SplitTexts(rest)
	if len(texts) == 0 {
		a.reply(ctx, uid, "Не нашёл, что добавить.", nil)
		return
	}
	if _, err := a.AddItems(ctx, *m, AddReq{List: list, Texts: texts}); err != nil {
		a.reply(ctx, uid, "Не получилось добавить: "+tg.Esc(err.Error()), nil)
		return
	}
	// Тихое подтверждение реакцией; если реакции недоступны — коротким ответом.
	if err := a.bot.React(ctx, msg.Chat.ID, msg.MessageID, "👍"); err != nil {
		a.reply(ctx, uid, "✓ Добавлено: "+tg.Esc(strings.Join(texts, ", ")), nil)
	}
}

// parsePrefix: «дела: позвонить» → (todo, «позвонить»).
func parsePrefix(text string) (list, rest string) {
	lower := strings.ToLower(text)
	for _, p := range []struct{ prefix, list string }{
		{"дела:", state.ListTodo}, {"дело:", state.ListTodo}, {"todo:", state.ListTodo},
		{"дети:", state.ListKids}, {"kids:", state.ListKids},
		{"покупки:", state.ListShop}, {"купить:", state.ListShop},
	} {
		if strings.HasPrefix(lower, p.prefix) {
			return p.list, text[len(p.prefix):]
		}
	}
	return state.ListShop, text
}

// markBotChat запоминает, что пользователь написал боту — значит, бот может ему писать.
func (a *App) markBotChat(uid int64) {
	st := a.store.Snapshot()
	m := st.Member(uid)
	if st.BotChats[fmt.Sprint(uid)] && (m == nil || m.CanMessage) {
		return
	}
	a.store.Update(func(st *state.State) error {
		st.BotChats[fmt.Sprint(uid)] = true
		if m := st.Member(uid); m != nil {
			m.CanMessage = true
		}
		return nil
	})
}

func (a *App) reply(ctx context.Context, uid int64, html string, kb *tg.Keyboard) {
	_, err := a.bot.SendHTML(ctx, uid, html, kb)
	a.handleSendError(uid, err)
}

// shoppingListText — список покупок для команды /list.
func shoppingListText(st *state.State) string {
	byCat := map[string][]state.Item{}
	n := 0
	for _, it := range st.Items {
		if it.List == state.ListShop && !it.Done {
			byCat[it.Category] = append(byCat[it.Category], it)
			n++
		}
	}
	if n == 0 {
		return "🛒 Список покупок пуст."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "🛒 <b>Купить (%d):</b>", n)
	cats := append([]string{""}, st.Categories[state.ListShop]...)
	for _, c := range cats {
		items := byCat[c]
		if len(items) == 0 {
			continue
		}
		sort.Slice(items, func(i, j int) bool { return items[i].Order < items[j].Order })
		title := c
		if title == "" {
			title = "Без категории"
		}
		b.WriteString("\n\n<b>" + tg.Esc(title) + "</b>")
		for _, it := range items {
			b.WriteString("\n• " + itemLine(it.Text, it.TextRU))
		}
	}
	return b.String()
}

// directLinkLine — строка с прямой ссылкой на приложение (если знаем username бота).
func (a *App) directLinkLine() string {
	a.botMu.Lock()
	name := a.botName
	a.botMu.Unlock()
	if name == "" {
		return ""
	}
	return "\n\nПрямая ссылка на приложение (можно сохранить или переслать): https://t.me/" + name + "?startapp"
}
