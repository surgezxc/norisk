# Деплой и эксплуатация — NoRisk

Документ описывает развёртывание публичного демонстрационного стенда NoRisk по конфигурации [`amvera.yaml`](../amvera.yaml) и [`Dockerfile`](../Dockerfile).

---

## 1. Где живёт

- **Основной хостинг приложения:** **Amvera Cloud** (площадка в РФ, контейнеризация по `amvera.yaml` + `Dockerfile`, порт `8080`, непривилегированный пользователь `norisk` с `UID 10001`).
- **Домен и DNS:** **`noriskapp.ru`** (регистратор и DNS-панель — **Timeweb**).
- **Резервный путь (VPS):** российский VPS на Ubuntu 24.04 + [`docker-compose.yml`](../docker-compose.yml) + Caddy (`deploy/Caddyfile.example`); пошаговый runbook — в [`docs/product-radar-launch.md`](./product-radar-launch.md).

---

## 2. Как выкатить новую версию

1. Локально перед отправкой изменений проверить сборку и тесты:
   ```bash
   go vet ./... && go test -count=1 -race ./... && npx playwright test
   ```
2. Отправить изменения в основную ветку (`git push origin main` с подтверждением человека) — в Amvera запускается автосборка из `Dockerfile`.
3. **Нюанс тарифа при сборке Go 1.26:** компиляция Go-проекта с `modernc.org/sqlite` требует больше памяти, чем доступно на минимальном тарифе. Сборку выполнять на тарифе **«Начальный Плюс» (1 ГБ ОЗУ)**, а после успешного деплоя переключить рантайм на тариф **«Начальный» (500 МБ ОЗУ)**.
4. После выката проверить:
   - `curl -fsS https://noriskapp.ru/healthz` возвращает `ok`;
   - в логах старта в Amvera нет `WARN` о пропущенных реквизитах или небезопасных cookie.

---

## 3. Переменные окружения

Настройка публичного демо-стенда в панели Amvera (без секретов и реальных ПДн в репозитории):

| Переменная | Значение для публичного демо | Назначение |
|---|---|---|
| `NORISK_ADDR` | `:8080` | Порт HTTP-сервера внутри контейнера (`containerPort: 8080`) |
| `NORISK_DB_PATH` | `/data/norisk.db` | Путь к SQLite-базе на постоянном томе |
| `NORISK_DEMO_MODE` | `true` | Песочница на синтетических данных; `POST /import` жёстко заблокирован (`403`) |
| `NORISK_PUBLIC_LANDING` | `true` | Включает `/`, `/landing`, `/privacy`, `/terms`, `/contacts-requisites`, `/demo/start`, `/feedback` |
| `NORISK_DEMO_AUTOSEED` | `true` | Автоматически загружает синтетический снимок Дня 1 при старте |
| `NORISK_COOKIE_SECURE` | `true` | Выставляет флаг `Secure` на сессионной cookie `norisk_session` за HTTPS |
| `NORISK_TRUSTED_ORIGINS` | `https://noriskapp.ru` | Разрешённый `Origin` для CSRF и базовый URL для `og:url` / `og:image` |
| `NORISK_TRUSTED_PROXIES` | `127.0.0.1/32,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16` | Доверенные подсети прокси Amvera для корректного per-IP rate-limit через `X-Forwarded-For` / `X-Real-IP` |
| `NORISK_DEMO_DESTRUCTIVE_COOLDOWN` | `60s` | Глобальный интервал на смену режима / перезагрузку / сброс демо и обезличивание |
| `NORISK_SCORING_PRESET` | `balanced` | Пресет весов скоринга v2 (`balanced`, `money`, `urgency`, `status`) |
| `NORISK_TIMEZONE` | `Europe/Moscow` | Часовой пояс IANA для отображения дат и срезов в интерфейсе |
| `NORISK_BILLING_ACCOUNT_URL` | *(опционально)* | `http(s)`-шаблон ссылки на клиента в биллинге с `{account_id}` (без userinfo) |
| `NORISK_OPERATOR_NAME` | *задаётся в панели Amvera* | ФИО или наименование оператора для `/privacy`, `/terms`, `/contacts-requisites` |
| `NORISK_OPERATOR_STATUS` | *задаётся в панели Amvera* | Правовой статус оператора (например, `Самозанятый (плательщик НПД)`) |
| `NORISK_OPERATOR_INN` | *задаётся в панели Amvera* | ИНН оператора |
| `NORISK_OPERATOR_EMAIL` | *задаётся в панели Amvera* | Контактный email оператора |

**Важные правила:**
- В UI Amvera значения переменных задавайте **без кавычек** и без лишних пробелов/спецсимволов по краям (панель передаёт строку напрямую, не как shell-скрипт).
- Реальные реквизиты оператора (`NORISK_OPERATOR_*`), а также пароль `NORISK_ADMIN_PASSWORD` для боевого режима (`NORISK_DEMO_MODE=false`) хранятся **только в переменных/секретах панели Amvera** (или в локальном `.env` на VPS), никогда не коммитятся в git.

---

## 4. База данных

- **Хранилище:** SQLite (`/data/norisk.db`) на постоянном томе Amvera (`persistenceMount: /data` в `amvera.yaml`). Используется режим WAL, `PRAGMA synchronous = NORMAL` (убирает блокирующие `fsync()` на каждую мелкую запись на сетевом томе Amvera), `PRAGMA temp_store = MEMORY`, `foreign_keys = ON`, `busy_timeout = 5000` и `PRAGMA secure_delete = ON`. Запись аналитики `recordProductEvent` (`product_events`) ограничена best-effort таймаутом `2s`, чтобы ожидание блокировок БД или очереди пула не подвешивало HTTP-ответы.
- **Масштабирование:** **строго 1 реплика** приложения — SQLite использует локальные файловые блокировки и не допускает одновременной записи из нескольких контейнеров.
- **Внешний бэкап:** поскольку в минимальном runtime-образе `alpine:3.21` нет CLI-утилиты `sqlite3`, перед резервным копированием остановите приложение (чтобы сбросить WAL и избежать несогласованного снимка) либо скачайте все три файла тома целиком: `/data/norisk.db`, `/data/norisk.db-wal`, `/data/norisk.db-shm` во внешнее хранилище.
- **Проверка восстановления вне тома:** локально на рабочей машине разверните копию во временный каталог (вне продового `/data`) и проверьте читаемость и целостность:
  ```bash
  sqlite3 /tmp/norisk-restore-check/norisk.db "PRAGMA integrity_check;"
  go run ./cmd/norisk stats --db /tmp/norisk-restore-check/norisk.db
  ```
  Восстановление считается проверенным, если `PRAGMA integrity_check` возвращает `ok`, а `norisk stats` корректно выводит события и отзывы.

---

## 5. Домен и сертификат

1. В панели Amvera открыть проект → раздел **«Домены»** → подключить **HTTPS «Свой домен»** и указать `noriskapp.ru`.
2. В DNS-панели **Timeweb** добавить две записи, показанные Amvera:
   - **`A`-запись** для `@` (`noriskapp.ru`) → IPv4-адрес балансировщика Amvera;
   - **`TXT`-запись** для `_amvera` → проверочное значение из панели Amvera.
3. После обновления DNS Amvera автоматически выпускает и продлевает TLS-сертификат Let's Encrypt. Проверить через `curl -fsSI https://noriskapp.ru/healthz`.
4. **Редирект `www.noriskapp.ru` → `noriskapp.ru` и HSTS:** на уровне балансировщика/reverse proxy (или отдельного редирект-блока Caddy/Timeweb) настраивается `301` с `https://www.noriskapp.ru/*` на `https://noriskapp.ru$request_uri` и заголовок `Strict-Transport-Security: max-age=31536000; includeSubDomains` (пример — в `deploy/Caddyfile.example`).
   - В самом приложении `Strict-Transport-Security` и `301` с `www.<apex>` → `<origin>` теперь также выставляются Go-сервером в `securityHeadersMiddleware`.

---

## 6. Если сломалось

1. **Проверить доступность и логи:**
   - выполнить `curl -i https://noriskapp.ru/healthz` (в норме `200 ok`);
   - открыть логи сборки и контейнера в панели Amvera;
   - при неудачном релизе откатить изменения в `main` или пересобрать предыдущий рабочий коммит.
2. **OOM / падение сборки на тарифе < 1 ГБ ОЗУ:**
   - переключить тариф проекта в Amvera на **«Начальный Плюс» (1 ГБ ОЗУ)**, повторить сборку, затем вернуть рантайм на **«Начальный» (500 МБ)**.
3. **Ошибка `permission denied` при записи в `/data/norisk.db`:**
   - контейнер работает от непривилегированного пользователя `norisk` (`UID 10001` в `Dockerfile`), а новый том может монтироваться с правами `root`;
   - **не ослабляйте `Dockerfile` до `USER root`** — выдайте права владельца `10001:10001` на каталог `/data` на томе (через сервисную консоль тома / поддержку площадки).
4. **Массовые `429 Too Many Requests` у обычных посетителей:**
   - проверьте значение `NORISK_TRUSTED_PROXIES`: если внутренний IP прокси Amvera не попадает в перечисленные CIDR (`127.0.0.1/32,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16`), все посетители учитываются как один клиентский IP и быстро упираются в лимит.
5. **Фиксация инцидентов:**
   - каждый разбор сбоя сохранять отдельным файлом `docs/incidents/YYYY-MM-DD.md` (время, симптомы, корневая причина, предпринятые шаги, меры предотвращения).
