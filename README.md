# NoRisk

**On-prem анализатор рисков оттока клиентов для СМБ хостинг-провайдеров РФ/СНГ (BILLmanager / CSV, 152-ФЗ).**

NoRisk помогает команде удержания каждый день видеть **очередь приоритетных клиентов под риском ухода** с оценкой потенциальных потерь в рублях, объяснением причины, готовым черновиком обращения и честным замером эффекта через контрольную группу (`work` vs `control`, Intention-to-Treat).

> **Онлайн-демо:** [noriskapp.ru](https://noriskapp.ru) — публичная песочница без регистрации на синтетических данных (загрузка реальных CSV отключена, 152-ФЗ).
>
> **Статус проекта:** веб-MVP (история P1 + улучшения v2/v3, фазы 0–3 по [`docs/tasks.md`](docs/tasks.md)) и CLI-команды `norisk backtest` (`FR-006`, `T018`) и `norisk stats` реализованы, прошли независимое ревью, аудит безопасности, unit/integration и Playwright E2E-тесты, а также упакованы в Docker-образ.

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

### 5. Офлайн-бэктест `P1a` (`norisk backtest`) и статистика (`norisk stats`)

Перед запуском живого веб-пилота (`P1b`) можно проверить правила скоринга и выгрузку полей на 2+ исторических CSV-снимках (`P1a`, ретроспектива в изолированной in-memory SQLite без записи на диск). Запуск на эталонных фикстурах:

```bash
go run ./cmd/norisk backtest --snapshots docs/fixtures/snapshot_1.csv:2026-12-01,docs/fixtures/snapshot_2.csv:2026-12-08
```

Поддерживается также раздельный формат BILLmanager 6 из двух CSV: `<services.csv>+<clients.csv>:<YYYY-MM-DD|RFC3339>`. Основные флаги `norisk backtest`:
- `--preset balanced|money|urgency|status|all` — выбор пресета весов скоринга v2 (по умолчанию `balanced`; `all` выводит сравнительную таблицу по всем пресетам);
- `--min-loss <руб>` — минимальный порог ожидаемых потерь в рублях для включения клиентов в расчёт;
- `--unit rub|minor` — единицы цен в CSV (рубли или копейки, по умолчанию `rub`);
- `--confirm-drop` — разрешить пропажу `> 20 %` активных услуг между снимками;
- `--json` — вывод результата в JSON.

CLI выводит показатели по уникальным клиентам (с разделением `[Все клиенты]` и `[Только active]`): `base_churn_rate`, `high_churn_rate`, `queue_share` (доля клиентов в очереди `score >= 70`), `churn_recall` (доля ушедших, пойманных очередью), `lift`, MRR-потери и `revenue_lift`, а также калибровку по корзинам `score_bins`.

Для просмотра операционной сводки по БД и воронки публичного стенда доступна команда `norisk stats`:

```bash
go run ./cmd/norisk stats --db ./data/norisk.db --days 7
```

Флаг `--days` (по умолчанию `7`) задаёт окно выборки, `--json` включает JSON-вывод: показываются события воронки Product Radar (`product_events`), операционная сводка (`score_runs`, активные `work_assignments`, отработка очереди и контакты в `action_logs`), источники (`referrer_host`, `utm_source`) и отзывы (`feedback_entries`).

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
| `NORISK_PUBLIC_LANDING` | `false` | Включает публичный лендинг (`/`, `/landing`), правовые страницы, `POST /demo/start`, `POST /feedback`, `sitemap.xml`, `llms.txt` |
| `NORISK_DEMO_AUTOSEED` | `false` | Автоматически загружает стартовый демо-снимок Дня 1 при старте (в `NORISK_DEMO_MODE=true`) |
| `NORISK_DEMO_DESTRUCTIVE_COOLDOWN` | `0s` | Глобальный интервал (duration, напр. `60s`) на смену режима, перезагрузку/сброс песочницы и обезличивание в публичном демо |
| `NORISK_FEEDBACK_URL` | — | Опциональный внешний `https://` URL для формы обратной связи |
| `NORISK_OPERATOR_NAME` | — | Наименование / ФИО оператора для `/privacy`, `/terms`, `/contacts-requisites` |
| `NORISK_OPERATOR_STATUS` | — | Правовой статус оператора (напр. `Самозанятый (плательщик НПД)`) |
| `NORISK_OPERATOR_INN` | — | ИНН оператора для правовых страниц |
| `NORISK_OPERATOR_EMAIL` | — | Контактный email оператора для правовых страниц и `llms.txt` |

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
| [`docs/routes-and-ui.md`](docs/routes-and-ui.md) | Список HTTP-маршрутов, 4 экрана, HTMX-фрагменты и CLI `norisk backtest` / `norisk stats` |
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
