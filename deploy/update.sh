#!/bin/sh
# Обновление с GitHub: git pull + пересборка контейнера.
#
#   ./deploy/update.sh --now   — обновить сразу (руками)
#   ./deploy/update.sh         — так его запускает cron раз в минуту. Обновляет, если:
#                                  • в приложении нажали «Обновить с GitHub», или
#                                  • на GitHub появилась новая версия (проверка раз в AUTO_EVERY_MIN минут).
#
# Приложение в контейнере не управляет Docker само: оно только кладёт файл
# control/update-requested, а этот скрипт на сервере его видит и обновляет.
set -eu
cd "$(dirname "$0")/.."

AUTO_EVERY_MIN=${AUTO_EVERY_MIN:-10} # 0 — не проверять GitHub автоматически

mkdir -p control
chmod 777 control 2>/dev/null || true # контейнер пишет сюда флаг от другого пользователя
if [ ! -w control ]; then
	echo "нет прав на папку control — выполни: sudo chown $(id -u) control" >&2
	exit 1
fi

# Не запускаться дважды одновременно.
exec 9>control/.lock
if ! flock -n 9; then
	exit 0
fi

FLAG=control/update-requested
STAMP=control/.last-check
reason=""
if [ "${1:-}" = "--now" ]; then
	reason="вручную"
elif [ -f "$FLAG" ]; then
	reason="кнопка в приложении"
elif [ "$AUTO_EVERY_MIN" -gt 0 ] && { [ ! -f "$STAMP" ] || [ -n "$(find "$STAMP" -mmin +$((AUTO_EVERY_MIN - 1)) 2>/dev/null)" ]; }; then
	touch "$STAMP"
	if git fetch -q origin main 2>/dev/null && [ "$(git rev-parse HEAD)" != "$(git rev-parse origin/main)" ]; then
		reason="новая версия на GitHub"
	fi
fi
[ -n "$reason" ] || exit 0
rm -f "$FLAG"

echo "идёт $(date '+%Y-%m-%d %H:%M')" >control/status
echo "=== $(date) обновление: $reason"
if git pull --ff-only && COMMIT=$(git rev-parse --short HEAD) docker compose up -d --build; then
	echo "готово $(date '+%Y-%m-%d %H:%M'), версия $(git rev-parse --short HEAD) ($reason)" >control/status
	docker image prune -f >/dev/null 2>&1 || true
	echo "=== готово"
else
	echo "ошибка $(date '+%Y-%m-%d %H:%M') — смотри control/update.log" >control/status
	echo "=== ошибка"
	exit 1
fi
