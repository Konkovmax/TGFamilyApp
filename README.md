# TGFamilyApp — семейный список покупок в Telegram

Mini App для бота [@MacacundFamilyapp_bot](https://t.me/MacacundFamilyapp_bot): общий список покупок
для нескольких человек. Один добавил или вычеркнул — у остальных обновится через несколько секунд.

```
Telegram (у тебя / у жены)          Hetzner, family.boost2b.pro
┌──────────────────────┐  HTTPS   ┌─────────┐      ┌──────────────────┐
│ Mini App (index.html)│ ───────▶ │  Caddy  │ ───▶ │ Go-сервер (app)  │
│ initData в заголовке │          │ (443)   │      │ проверка подписи │
└──────────────────────┘          └─────────┘      │ list.json        │
                                                   └──────────────────┘
```

- **Вход.** Telegram при открытии передаёт странице `initData`, подписанные токеном бота.
  Страница шлёт их в заголовке `Authorization: tma …`, сервер пересчитывает подпись и
  пускает только ID из `ALLOWED_USER_IDS`.
- **Хранение.** Один файл `list.json` в docker-томе. Для семейного списка этого достаточно.
- **Синхронизация.** Страница раз в 4 секунды спрашивает список и перерисовывает его, если изменилась версия.

## Структура

| Путь | Что внутри |
|---|---|
| `cmd/server/main.go` | запуск: настройки из окружения, HTTP-сервер, корректная остановка |
| `internal/auth` | проверка `initData` (HMAC-SHA256) + тесты |
| `internal/store` | список в JSON-файле: добавить / отметить / удалить / убрать купленное + тесты |
| `internal/api` | HTTP-обработчики и проверка доступа |
| `web/index.html` | страница Mini App (встраивается в бинарник через `embed`) |
| `sandbox/index.html` | песочница с возможностями Mini App (к приложению не относится) |
| `Dockerfile`, `docker-compose.yml`, `Caddyfile` | запуск на сервере с HTTPS |

## Развёртывание на Hetzner

### 1. Поддомен → IP сервера

Там, где управляются DNS-записи домена `boost2b.pro` (если домен обслуживается в Timeweb —
в панели Timeweb, в настройках DNS домена), добавь запись:

| Тип | Имя | Значение |
|---|---|---|
| A | `family` | IP сервера Hetzner |

Сайт на `boost2b.pro` это не затрагивает. Проверка (может занять от минут до пары часов):

```bash
dig +short family.boost2b.pro   # должен показать IP Hetzner
```

### 2. Сервер

```bash
docker compose version                       # Docker с compose должен быть установлен
sudo ss -tlnp | grep -E ':(80|443)\b'        # порты 80 и 443 должны быть свободны
```

Если порты заняты (например, nginx) — напиши, переделаем схему. Если включён файрвол
(`ufw` или Hetzner Cloud Firewall), открой входящие TCP 80 и 443: порт 80 нужен Caddy, чтобы получить сертификат.

### 3. Запуск

```bash
git clone https://github.com/Konkovmax/TGFamilyApp.git
cd TGFamilyApp
cp .env.example .env
nano .env                    # вписать BOT_TOKEN; DOMAIN уже family.boost2b.pro
docker compose up -d --build
docker compose logs -f       # выход — Ctrl+C, сервер продолжит работать
```

Открой `https://family.boost2b.pro` в обычном браузере: экран «Открой через Telegram» значит,
что сервер и HTTPS работают.

### 4. Бот

В @BotFather: `/mybots` → @MacacundFamilyapp_bot → Bot Settings → Menu Button →
`https://family.boost2b.pro`, название — например «Покупки».

### 5. Доступ

1. Открой приложение из Telegram — увидишь «Нет доступа» и свой ID.
2. Впиши его в `.env`: `ALLOWED_USER_IDS=111111111`
3. Примени: `docker compose up -d` (именно `up -d`: `restart` не перечитывает `.env`).
4. Открой приложение заново. Так же добавляешь второй аккаунт, жену, детей — через запятую.

## Обслуживание

```bash
git pull && docker compose up -d --build                  # обновить
docker compose cp app:/data/list.json ./list-backup.json  # резервная копия списка
docker compose logs --tail=100 app                        # последние логи
```

## Запуск на своём компьютере

```bash
go test ./...
DEV_USER_ID=1 go run ./cmd/server     # http://localhost:8080 — без Telegram, как пользователь 1
```

`DEV_USER_ID` пускает запросы без `initData` — **на сервере его не задавать**.

## Дальше

- уведомления второму в чат («Анна добавила: молоко») — понадобится отправка сообщений ботом;
- вкладка «Дела»;
- SQLite вместо JSON-файла, если списков станет несколько.
