#!/bin/sh
# Обновление с GitHub: git pull + пересборка контейнера.
#
#   ./deploy/update.sh --now   — обновить сразу (руками)
#   ./deploy/update.sh         — обновить, только если в приложении нажали «Обновить с GitHub».
#                                Так его запускает cron раз в минуту.
#
# Приложение в контейнере не управляет Docker само: оно только кладёт файл
# control/update-requested, а этот скрипт на сервере его видит и обновляет.
set -eu
cd "$(dirname "$0")/.."

mkdir -p control
chmod 777 control 2>/dev/null || true # контейнер пишет сюда флаг от другого пользователя
if [ ! -w control ]; then
	echo "нет прав на папку control — выполни: sudo chown $(id -u) control" >&2
	exit 1
fi

FLAG=control/update-requested
if [ "${1:-}" != "--now" ] && [ ! -f "$FLAG" ]; then
	exit 0
fi

# Не запускаться дважды одновременно.
exec 9>control/.lock
if ! flock -n 9; then
	exit 0
fi
rm -f "$FLAG"

echo "идёт $(date '+%Y-%m-%d %H:%M')" >control/status
echo "=== $(date) обновление"
if git pull --ff-only && COMMIT=$(git rev-parse --short HEAD) docker compose up -d --build; then
	echo "готово $(date '+%Y-%m-%d %H:%M'), версия $(git rev-parse --short HEAD)" >control/status
	docker image prune -f >/dev/null 2>&1 || true
	echo "=== готово"
else
	echo "ошибка $(date '+%Y-%m-%d %H:%M') — смотри control/update.log" >control/status
	echo "=== ошибка"
	exit 1
fi
