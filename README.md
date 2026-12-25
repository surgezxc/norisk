# NoRisk

**Анализатор рисков оттока клиентов для СМБ хостинг-провайдеров РФ/СНГ (установка в контур компании или выделенный сервер в РФ, BILLmanager / CSV, 152-ФЗ).**

NoRisk помогает команде удержания каждый день видеть **очередь приоритетных клиентов под риском ухода** с оценкой потенциальных потерь в рублях, объяснением причины, готовым черновиком обращения и честным замером эффекта через контрольную группу (`work` vs `control`, Intention-to-Treat).

> **Онлайн-демо и бесплатные инструменты:** [noriskapp.ru](https://noriskapp.ru) — персональная изолированная песочница без регистрации на синтетических данных (загрузка реальных CSV отключена, 152-ФЗ), [калькулятор потерь от тихого оттока](https://noriskapp.ru/#calculator) и [локальный валидатор CSV BILLmanager 6](https://noriskapp.ru/tools/csv-check) целиком в браузере.
>
> **Статус проекта:** веб-MVP (история P1 + улучшения безопасности/эксплуатации: RBAC + append-only `audit_log`, per-session песочницы, локальные инструменты `#calculator` и `/tools/csv-check`) и набор CLI-команд (`backtest`, `stats`, `anonymize`, `backup`, `restore`, `sync-billmanager`, `digest`, `users`) реализованы, покрыты Go unit/integration (`-race`), `govulncheck` и Playwright E2E-тестами, а также упакованы в Docker-образ.

---

## Быстрый старт

### 1. Локально в демо-режиме (без пароля, на встроенных синтетических данных)

```bash
NORISK_DEMO_MODE=true go run ./cmd/norisk
```

Откройте `http://127.0.0.1:8080` и войдите в демо.

> В демо-режиме произвольная загрузка CSV отключена (`403 Forbidden`, защита от случайной загрузки реальных ПДн по 152-ФЗ) — работают встроенные кнопки синтетических снимков.

### 2. Локально в боевом режиме (с паролем и загрузкой CSV)

```bash
NORISK_ADMIN_PASSWORD='change-me-strong-password' \
NORISK_DB_PATH='./data/norisk.db' \
go run ./cmd/norisk
```

Откройте `http://127.0.0.1:8080/login`, введите имя оператора (пишется в журнал контактов) и заданный пароль.

### 3. Запуск в Docker (`docker compose`)

Сборка и запуск в **демо-режиме**:

```bash
mkdir -p ./data
# На Linux-сервере контейнер работает под UID 10001 (пользователь norisk):
# sudo chown -R 10001:10001 ./data

NORISK_DEMO_MODE=true docker compose up -d --build
```

Запуск в **боевом режиме** (удобно хранить параметры в локальном `.env`, файл добавлен в `.gitignore`):

```bash
cat > .env <<'EOF'
NORISK_DEMO_MODE=false
NORISK_ADMIN_PASSWORD=change-me-strong-password
NORISK_COOKIE_SECURE=true
NORISK_TRUSTED_ORIGINS=https://norisk.example.com
NORISK_CONTROL_PERCENT=30
NORISK_MIN_LOSS_RUB=0
NORISK_VIP_LOSS_RUB=0
EOF

docker compose up -d --build
```

Контейнер слушает только `127.0.0.1:8080`, хранит SQLite-базу в `./data/norisk.db` и проверяется через `GET /healthz` (`200 ok`).

### 4. HTTPS и деплой на VPS за reverse proxy (Caddy)

Готовый пример конфигурации (включая размещение NoRisk на отдельном поддомене рядом с другими сервисами на том же VPS, например `voxly.example.com`) — в [`deploy/Caddyfile.example`](deploy/Caddyfile.example).

**Важно при работе за reverse proxy (Caddy / nginx):**

- **Всегда включайте `NORISK_COOKIE_SECURE=true`** и указывайте внешний домен в `NORISK_TRUSTED_ORIGINS=https://norisk.example.com`, чтобы сессионная cookie всегда имела флаг `Secure` независимо от цепочки заголовков прокси и не было ложных отказов CSRF по `Origin`/`Referer`.
- **`X-Forwarded-For`, `X-Real-IP` и `X-Forwarded-Proto` доверяются строго от `NORISK_TRUSTED_PROXIES`:** если `NORISK_TRUSTED_PROXIES` не задан или `r.RemoteAddr` не входит в перечисленные CIDR, клиентские заголовки прокси полностью игнорируются — для rate-limit используется `r.RemoteAddr`, а `X-Forwarded-Proto: https` не влияет на флаг `Secure` cookie (`isSecureRequest` опирается только на `NORISK_COOKIE_SECURE=true` или `r.TLS != nil`). За локальным reverse proxy (например, Caddy на хосте) задайте `NORISK_TRUSTED_PROXIES=127.0.0.1/32` (или `127.0.0.1/32,172.16.0.0/12` для Docker bridge); для боевого стенда в интернете также рекомендуется закрыть панель по VPN / IP-allowlist.

### 5. Команды CLI: бэктест, анонимизация, бэкапы, автосинк BILLmanager, дайджест и пользователи

1. **Офлайн-бэктест `P1a` (`norisk backtest`) и статистика (`norisk stats`):**
   Перед запуском живого веб-пилота (`P1b`) можно проверить правила скоринга и выгрузку полей на 2+ исторических CSV-снимках (`P1a`, ретроспектива в изолированной in-memory SQLite без записи на диск). Запуск на эталонных фикстурах:

   ```bash
   go run ./cmd/norisk backtest --snapshots docs/fixtures/snapshot_1.csv:2026-12-01,docs/fixtures/snapshot_2.csv:2026-12-08
   ```

   Поддерживается также раздельный формат BILLmanager 6 из двух CSV: `<services.csv>+<clients.csv>:<YYYY-MM-DD|RFC3339>`. Основные флаги: `--preset balanced|money|urgency|status|all`, `--min-loss <руб>`, `--unit rub|minor`, `--confirm-drop`, `--json`. Выводит показатели по уникальным клиентам (`[Все клиенты]` и `[Только active]`): `base_churn_rate`, `high_churn_rate`, `queue_share`, `churn_recall`, `lift`, MRR-потери, `revenue_lift` и калибровку по корзинам `score_bins`.

   Для операционной сводки по БД и воронки публичного стенда доступна команда `norisk stats` (`--db`, `--days`, `--json`):

   ```bash
   go run ./cmd/norisk stats --db ./data/norisk.db --days 7
   ```

2. **Обезличивание CSV перед выносом (`norisk anonymize`):** хеширует `account_id`/`service_id` через `HMAC-SHA256`, удаляет ПДн-колонки, поддерживает `--clients`, `--salt-file` / `NORISK_ANONYMIZE_SALT`, `--init-salt`, `--db-salt-check`, `--date-mode exact|shift|week|month`, `--quantize-step`, `--k-min` и `--strict-k`.
3. **Горячие зашифрованные бэкапы (`norisk backup` / `norisk restore`):** снимок работающей SQLite WAL через `VACUUM INTO`, шифрование AES-256-GCM (`--key-file` / `NORISK_BACKUP_KEY`), `PRAGMA integrity_check`, вынесенный файл tombstones (`--tombstones-out` / `--tombstones`) и replay 152-ФЗ при восстановлении.
4. **Автосинхронизация BILLmanager 6 (`norisk sync-billmanager`):** read-only забор `account` + `item` через HTTPS JSON API с защитой от SSRF и редиректов (`--dry-run`, `--confirm-drop`, `--as-of`, `--control-percent`, `--min-loss-rub`; отключена в демо-режиме).
5. **Дайджест без ПДн (`norisk digest`):** отправка сводки и алертов (`--top`, `--dry-run`, `--force`, `--public-origin`) в Telegram или Webhook (`X-NoRisk-Signature: sha256=<hex>`) без ФИО, email, телефона и заметок.
6. **Пользователи RBAC (`norisk users`):** `add`, `list`, `set-role`, `reset-password`, `disable`, `enable` для ролей `owner` / `senior_operator` / `operator` (также доступны в веб-интерфейсе `/admin/users` и `/admin/audit` для `owner`).

Полный список флагов всех CLI-команд и контрактов маршрутов приведён в [`docs/routes-and-ui.md`](docs/routes-and-ui.md).

### 6. Публичные локальные инструменты (`/#calculator` и `/tools/csv-check`)

При `NORISK_PUBLIC_LANDING=true` на лендинге и отдельном маршруте доступны два локальных инструмента (работают полностью в браузере без отправки клиентских данных на сервер, 152-ФЗ и строгий CSP):
- **Калькулятор потерь от тихого оттока (`/#calculator`):** интерактивный расчёт месячных и годовых потерь, адресуемого риска и ориентира удержания (`10–25%`) на клиенте (`web/static/churn-calc.js`).
- **Локальный валидатор CSV BILLmanager 6 (`/tools/csv-check`):** разбор CSV в RAM браузера (`UTF-8` и `Windows-1251`, `,` и `;`, 1 или 2 файла, 5-колоночный режим, скачивание синтетических шаблонов) без сетевых запросов (`0` fetch/XHR) и без вывода сырых ПДн в DOM.

---

## 60-секундный сценарий демо-показа

1. **Вход в 1 клик (5 сек):** при `NORISK_PUBLIC_LANDING=true` откройте `/` (`/landing`), выберите режим («С контрольной группой (70/30)» или «Все в работу (без контроля)») и нажмите **«Открыть живое демо в 1 клик»** (либо откройте `/login` и нажмите **«Войти в демо»**, а если авто-сид выключен — на `/import` нажмите **«Загрузить День 1»**). В одной транзакции считаются скоринг v2 (`risk_score`), MRR-потери и A/B-сплит `work`/`control` со стратификацией по сумме потерь.
2. **Очередь и карточка клиента (20 сек):** на `/queue` покажите селект **«Выборка»** («Рабочая очередь», «Контрольная группа» read-only, «Низкий риск < 70», «Без оценки»), быстрые фильтры сигналов, поиск, экспорт CSV и быстрый пропуск. Откройте верхнего клиента, скопируйте черновик обращения, выберите причину и отметьте контакт (или **«Отметить и к следующему →»**).
3. **День 8 — захват исходов (10 сек):** перейдите на `/report` и нажмите **«Прокрутить 7 дней (День 8) и рассчитать отчёт»** (`POST /demo/advance`). Система учтёт ваши действия, добавит контакты команды за неделю и выполнит diff снимков с записью `renewed` и `churned`.
4. **A/B-отчёт ITT (15 сек):** на `/report` покажите честное сравнение всей группы `work` против `control` по уникальным клиентам, сумму продлений, разбивку по `contacted`/`skipped`/`none`, таблицу «Причины обращений и потерь» и предупреждение о малой выборке при `< 20` клиентах с исходами. Для повторного показа нажмите **«Сбросить к Дню 1»** на `/report` (или **«Сбросить песочницу»** / **«Сбросить к Дню 1»** на `/import`).

---

## Проверка тестами

### Все тесты одной командой (Go `-race`, `go vet` и Playwright E2E)

Перед первым запуском (один раз) установите зависимости Playwright и Chromium:

```bash
npm ci
npx playwright install chromium
```

Запуск **всего набора проверок одной командой**:

```bash
npm test
```

*(Внутри выполняются `go test -count=1 -race ./... && go vet ./... && playwright test`.)*

Отдельно по слоям (при необходимости):

```bash
# Только Go: юнит-, интеграционные и security-тесты (с детектором гонок)
go test -count=1 -race ./... && go vet ./...

# Только Playwright E2E-тесты (живой сервер, Chromium)
npm run test:e2e
```

---

## Переменные окружения

| Переменная | По умолчанию | Описание |
|---|---|---|
| `NORISK_ADDR` | `:8080` | Адрес прослушивания HTTP-сервера |
| `NORISK_DB_PATH` | `./data/norisk.db` | Путь к SQLite-базе (в Docker: `/data/norisk.db`) |
| `NORISK_DEMO_MODE` | `false` | Включает демо-режим: вход без пароля, синтетические снимки, запрет загрузки CSV (`403`) |
| `NORISK_ADMIN_PASSWORD` | — | Пароль входа (обязателен при `NORISK_DEMO_MODE=false`) |
| `NORISK_COOKIE_SECURE` | `false` | Принудительный флаг `Secure` у cookie сессии (включать за HTTPS-прокси; в `docker-compose.yml` по умолчанию `true`) |
| `NORISK_TRUSTED_ORIGINS` | — | Список доверенных `Origin` через запятую (например, `https://norisk.example.com`) |
| `NORISK_TRUSTED_PROXIES` | — | Список CIDR доверенных reverse proxy (например, `127.0.0.1/32,172.16.0.0/12`); при непустом совпадении с `r.RemoteAddr` учитываются `X-Forwarded-For`/`X-Real-IP` и `X-Forwarded-Proto` |
| `NORISK_CONTROL_PERCENT` | `30` | Доля контрольной группы `control` в процентах (`0`–`50`) |
| `NORISK_MIN_LOSS_RUB` | `0` | Минимальный порог ожидаемых потерь (руб.) для попадания в A/B-когорты |
| `NORISK_VIP_LOSS_RUB` | `0` | Порог VIP-клиентов (руб., `0` — отключён; VIP попадают в `vip_work` вне A/B) |
| `NORISK_WINDOW_DAYS` | `30` | Длительность заморозки когортного окна в днях (`1`–`365`) |
| `NORISK_SCORING_PRESET` | `balanced` | Пресет весов скоринга v2: `balanced`, `money`, `urgency` или `status` |
| `NORISK_TIMEZONE` | `Europe/Moscow` | Часовой пояс IANA для форматирования дат в интерфейсе |
| `NORISK_BILLING_ACCOUNT_URL` | — | Опциональный `http(s)`-шаблон ссылки на клиента во внешнем биллинге (обязателен `{account_id}`, без userinfo) |
| `NORISK_PUBLIC_LANDING` | `false` | Включает публичный лендинг (`/`, `/landing`, `#calculator`), `/tools/csv-check`, правовые страницы, `POST /demo/start`, `POST /feedback`, `sitemap.xml`, `llms.txt` |
| `NORISK_DEMO_AUTOSEED` | `false` | Автоматически готовит эталонные демо-шаблоны Дня 1 при старте (в `NORISK_DEMO_MODE=true`) |
| `NORISK_DEMO_DESTRUCTIVE_COOLDOWN` | `60s` | Глобальный интервал (duration, `0s` — выключено) на смену режима, перезагрузку/сброс песочницы и обезличивание в публичном демо |
| `NORISK_DEMO_MAX_SANDBOXES` | `40` | Максимальное число одновременных изолированных per-session песочниц (при превышении — read-only fallback) |
| `NORISK_DEMO_SANDBOX_TTL` | `20m` | Время жизни неактивной изолированной демо-песочницы до автоматического удаления |
| `NORISK_DEMO_SANDBOX_OPEN_POOL` | `10` | Размер LRU-пула одновременно открытых `*sql.DB` песочниц (`>= 2`) |
| `NORISK_FEEDBACK_URL` | — | Опциональный внешний `https://` URL для формы обратной связи |
| `NORISK_OPERATOR_NAME` | — | Наименование / ФИО оператора для `/privacy`, `/terms`, `/contacts-requisites` |
| `NORISK_OPERATOR_STATUS` | — | Правовой статус оператора (напр. `Самозанятый (плательщик НПД)`) |
| `NORISK_OPERATOR_INN` | — | ИНН оператора для правовых страниц |
| `NORISK_OPERATOR_EMAIL` | — | Контактный email оператора для правовых страниц и `llms.txt` |
| `NORISK_ANONYMIZE_SALT` | — | Соль `HMAC-SHA256` (≥ 32 байт или ≥ 64 hex-симв.) для `norisk anonymize`, если не передан `--salt-file` (для существующих файлов допускается ≥ 16 байт с предупреждением) |
| `NORISK_BACKUP_KEY` | — | 32-байтный ключ AES-256 (raw или 64 hex-симв.) для `norisk backup`/`restore`, если не передан `--key-file` |
| `NORISK_BILLMANAGER_URL` | — | Базовый `https://` URL API BILLmanager 6 для `norisk sync-billmanager` |
| `NORISK_BILLMANAGER_TOKEN` | — | Read-only API-токен BILLmanager 6 для `norisk sync-billmanager` |
| `NORISK_BILLMANAGER_ALLOW_PRIVATE_NET` | `false` | Разрешает `sync-billmanager` обращаться к RFC1918 / IPv6-ULA адресам в закрытой локальной сети провайдера (loopback и link-local заблокированы всегда) |
| `NORISK_SYNC_TIMEOUT_SEC` | `60` | Таймаут HTTP-запросов `norisk sync-billmanager` в секундах |
| `NORISK_TELEGRAM_BOT_TOKEN` | — | Токен Telegram-бота для `norisk digest` (строго без ПДн) |
| `NORISK_TELEGRAM_CHAT_ID` | — | ID чата/канала Telegram для `norisk digest` |
| `NORISK_NOTIFY_WEBHOOK_URL` | — | Опциональный `https://` URL webhook-приёмника для `norisk digest` |
| `NORISK_NOTIFY_WEBHOOK_SECRET` | — | Секрет для HMAC-подписи тела webhook в заголовке `X-NoRisk-Signature: sha256=<hex>` |
| `NORISK_NOTIFY_ALLOW_PRIVATE_NET` | `false` | Разрешает `norisk digest` отправлять уведомления на приватные адреса (RFC1918 / IPv6-ULA); loopback и link-local заблокированы всегда |
| `NORISK_AUTH_USERS_ONLY` | `false` | Разрешает запуск сервера без `NORISK_ADMIN_PASSWORD` при наличии активного пользователя `owner` в таблице `users` |

---

## Что решает MVP (история P1)

1. **Импорт снимка (`FR-001`):** загрузка выгрузки клиентов и услуг из CSV (UTF-8 или Windows-1251, `,` или `;`, в т.ч. экспорт из BILLmanager) → в одной транзакции считаются `risk_score` (0–100), ожидаемые потери в рублях и текстовая причина (при нехватке данных — явный статус `no_score`, а не `0`).
2. **Очередь приоритетов и контрольная группа (`FR-002`):** клиенты высокого риска (`score ≥ 70`) делятся **70/30** на рабочую очередь `work` и контрольную группу `control` со стратификацией по сумме потерь; назначение замораживается на 30-дневное окно.
3. **Фиксация контактов (`FR-003`):** в карточке клиента видны причины риска и черновик обращения; оператор в один клик фиксирует `contacted` (с возможностью отмены `undone`) или `skipped`.
4. **Захват исходов и отчёт (`FR-004`, `FR-005`):** при загрузке следующего снимка система фиксирует `renewed` и `churned` (с предохранителем от неполного CSV при пропаже > 20 % активных услуг) и показывает отчёт **вся группа `work` vs `control`** (Intention-to-Treat) по уникальным клиентам + отдельную разбивку по `contacted`.
5. **Офлайн-бэктест (`FR-006`, задача `T018` реализована):** CLI-команда `norisk backtest` прогоняет исторические снимки через те же правила скоринга и считает `lift`.

---

## Стек

- **Бэкенд:** Go 1.26 (`net/http`, `html/template`, `embed`)
- **Интерфейс:** серверный HTML + локальный `htmx.min.js` (без React/SPA и внешних CDN; Node.js используется только для Playwright E2E-тестов в dev/CI)
- **База данных:** SQLite в режиме WAL (`modernc.org/sqlite`, без CGO), миграции через `PRAGMA user_version`
- **Поставка:** один статический бинарник / один минимальный Alpine Docker-контейнер (`norisk:mvp`, непривилегированный пользователь `norisk`) + один файл `norisk.db` — ставится на Linux-сервер компании в РФ рядом с BILLmanager без передачи ПДн наружу (152-ФЗ) либо как выделенный managed-инстанс на РФ-VPS

---

## Ключевые инварианты

- **Деньги без `float`:** все суммы хранятся в целых копейках (`*_minor`, валюта по умолчанию `RUB`).
- **Пропуск ≠ ноль:** неполные обязательные поля дают `no_score` (`risk_score IS NULL`), пропущенные необязательные поля (`balance`, `created_at`, `auto_prolong`) хранятся как `NULL`.
- **152-ФЗ:** ПДн (`email`, ФИО) не попадают в логи и ответы об ошибках; предусмотрено транзакционное обезличивание клиента (`POST /customers/{id}/erase`).
- **Нет ошибки отбора:** основная метрика отчёта сравнивает `work` целиком против `control` целиком, а не только отработанных `contacted`.

---

## Навигация по документации

| Файл | О чём |
|---|---|
| [`AGENTS.md`](AGENTS.md) | Инструкция для ИИ-агентов, границы P1 и порядок чтения |
| [`SECURITY.md`](SECURITY.md) | Самопроверка безопасности MVP (секреты, XSS/`<script>`, авторизация и подмена ID, план на P2) |
| [`docs/spec.md`](docs/spec.md) | Гипотеза, история P1, требования `FR-001`–`FR-006`, критерии успеха, план интервью |
| [`docs/architecture.md`](docs/architecture.md) | Выбор стека, ER-схема, компоненты |
| [`docs/schema.sql`](docs/schema.sql) | Точная SQL-схема 12 таблиц SQLite (схема v3), ограничения `CHECK`/`NULL` и индексы |
| [`docs/csv-contract.md`](docs/csv-contract.md) | Словарь колонок CSV / BILLmanager, формулы скоринга v2 и эталонные кейсы `G1`–`G6` |
| [`docs/fixtures/`](docs/fixtures/expected.json) | Готовые синтетические CSV-снимки и `expected.json` для автотестов |
| [`docs/routes-and-ui.md`](docs/routes-and-ui.md) | Список HTTP-маршрутов, матрица RBAC, 4 экрана + админка, HTMX-фрагменты и CLI-команды |
| [`docs/test-plan.md`](docs/test-plan.md) | Сценарии тестирования (ядро, безопасность, Playwright E2E) |
| [`docs/adr/`](docs/adr/001-sqlite-wal-single-binary.md) | Архитектурные решения (`001` SQLite, `002` HTMX, `003` правила, diff, когорты и бэктест) |
| [`docs/plan.md`](docs/plan.md) | Пошаговый план реализации MVP (Этапы 0–4) и структура пакетов Go |
| [`docs/tasks.md`](docs/tasks.md) | Разбивка на проверяемые задачи (`T001`–`T019`) |
| [`deploy/Caddyfile.example`](deploy/Caddyfile.example) | Пример HTTPS reverse proxy на Caddy для VPS (включая соседство с другими проектами) |

---

## Границы MVP (чего намеренно нет в P1)

- Без ML-обучения и «чёрных ящиков» — только прозрачные правила с проверкой на бэктесте.
- Без отправки писем/звонков из приложения — оператор пишет через привычный канал.
- Без западных коннекторов (WHMCS, Plesk/cPanel), мультивалютности, мультитенантного SaaS, PostgreSQL, Redis и Kubernetes.

---

## Лицензия

Проприетарное ПО — **All rights reserved** (см. [`LICENSE`](LICENSE)). Копирование, изменение, распространение и коммерческое использование без отдельного договора / лицензионного соглашения запрещены.
