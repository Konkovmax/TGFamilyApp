package app

import (
	"context"
	"fmt"
	"time"

	"github.com/Konkovmax/TGFamilyApp/internal/state"
)

// BackupEvery — как часто бот сам присылает администраторам резервную копию.
const BackupEvery = 14 * 24 * time.Hour

// SendBackup присылает в Telegram полную копию данных (state.json) одному администратору.
func (a *App) SendBackup(ctx context.Context, u state.Member) error {
	if !a.isAdmin(u) {
		return state.ErrForbidden
	}
	if a.bot == nil {
		return fmt.Errorf("%w: бот не подключён", state.ErrInvalid)
	}
	err := a.sendBackupTo(ctx, u.ID, "по запросу")
	if err != nil {
		a.handleSendError(u.ID, err)
		if a.Member(u.ID) != nil && !a.Member(u.ID).CanMessage {
			return fmt.Errorf("%w: бот не может тебе писать — открой бота и нажми Start", state.ErrInvalid)
		}
	}
	return err
}

func (a *App) isAdmin(u state.Member) bool {
	return !u.Kid && (u.Admin || a.cfg.Admins[u.ID])
}

func (a *App) sendBackupTo(ctx context.Context, chatID int64, why string) error {
	now := a.now().In(a.cfg.Loc)
	name := "family-backup-" + now.Format("2006-01-02") + ".json"
	caption := "💾 <b>Резервная копия</b> семейного приложения · " + now.Format("02.01.2006 15:04") + " · " + why + "\n" +
		"Всё: списки, события, баллы, желания, журнал, слова. Если с сервером что-то случится, из этого файла всё восстанавливается — как, написано в README."
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	return a.bot.SendDocument(ctx, chatID, name, a.store.Raw(), caption)
}

// autoBackup раз в две недели присылает копию всем администраторам, кому бот может писать.
func (a *App) autoBackup(ctx context.Context) {
	if a.bot == nil {
		return
	}
	st := a.store.Snapshot()
	if !st.BackupAt.IsZero() && a.now().Sub(st.BackupAt) < BackupEvery {
		return
	}
	sent := 0
	for _, m := range st.Members {
		if m.Status != state.StatusApproved || !a.isAdmin(m) || !m.CanMessage {
			continue
		}
		if err := a.sendBackupTo(ctx, m.ID, "раз в 2 недели"); err != nil {
			a.log.Warn("резервная копия не отправлена", "user", m.ID, "err", err)
			a.handleSendError(m.ID, err)
			continue
		}
		sent++
	}
	if sent == 0 {
		return // попробуем через час
	}
	a.log.Info("резервная копия отправлена", "admins", sent)
	a.store.Update(func(st *state.State) error {
		st.BackupAt = a.now().UTC()
		return nil
	})
}
