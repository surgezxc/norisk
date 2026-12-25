# План реализации MVP (история P1): NoRisk

- **Основание:** [spec.md](spec.md) (`FR-001`–`FR-006`, 152-ФЗ и сценарий приёмки), [architecture.md](architecture.md), [schema.sql](schema.sql), [csv-contract.md](csv-contract.md), [routes-and-ui.md](routes-and-ui.md), [test-plan.md](test-plan.md), [adr/](adr/).
- **Цель:** довести минимальный работающий продукт истории P1 до показа MVP (КМ3) и публичного деплоя (КМ4) без выхода за границы стека, без переделки транзакции ядра и с обязательной проверкой безопасности и Playwright E2E.

## Технический контекст

- **Язык и сервер:** Go 1.23+, стандартная библиотека (`net/http`, `html/template`, `embed`).
- **Интерфейс:** HTML с серверным рендером + локальный `htmx.min.js` (без Node.js/React и внешних CDN).
- **Хранилище:** SQLite в режиме WAL (`modernc.org/sqlite`, без CGO), версионирование схемы через `PRAGMA user_version`.
- **Тесты и сборка:** `go test -race ./...`, обязательный Playwright E2E-конвейер, единый статический бинарник / один Docker-контейнер за HTTPS (Caddy).
- **Масштаб P1:** 1–5 операторов, 1 000–30 000 клиентов, пересчёт снимка в одной транзакции < 5 мин (цель < 5 с).

## Целевая структура репозитория

```text
cmd/norisk/main.go          # точка входа, env-конфиг, миграции, роуты, embed шаблонов/статики/фикстур
internal/
├── storage/                # открытие SQLite WAL, busy_timeout, foreign_keys=ON, user_version=3 миграции
├── domain/                 # модели, CSV-парсер (UTF-8 + Windows-1251 + \u00A0), скоринг v2, шаблон черновика
├── ingest/                 # единая транзакция импорта, in-memory pending_token, закрытие окон, diff -> ServiceEvent, сплит когорт
├── cohort/                 # запросы очереди work/control/no_score, ActionLog (+ 409 для control), обезличивание /erase
├── report/                 # отчёт ITT work vs control, renewed/resolved, renewed/assigned_total, просроченные suspended, min_loss
└── web/                    # auth-сессии, CSRF-middleware, HTTP/HTMX-хендлеры, демо-маршруты
web/
├── templates/              # layout (с <meta name="htmx-config">), login, import, queue, customer, report
└── static/                 # локальный htmx.min.js и минимальный CSS
```

## Фазы реализации и гейты качества

### Фаза 0 — Заморозка контрактов, среда и защищённый каркас
- **Contract Freeze:** полная синхронизация `spec.md`, `csv-contract.md`, `adr/003`, `schema.sql`, `architecture.md`, `routes-and-ui.md`, `test-plan.md`, `plan.md`, `tasks.md` и проверка совместимости с эталонами `docs/fixtures/expected.json`.
- **Среда и каркас:** установка Go 1.23+, инициализация `go.mod`, структура пакетов, подключение локального `htmx.min.js` через `embed.FS`, `Dockerfile`, загрузка env-конфигурации (`NORISK_ADMIN_PASSWORD`, `NORISK_DEMO_MODE`, `NORISK_CONTROL_PERCENT`, `NORISK_MIN_LOSS_RUB`, `NORISK_VIP_LOSS_RUB`).
- **БД и миграции:** `internal/storage` (SQLite WAL, `foreign_keys = ON`, `busy_timeout = 5000`, `PRAGMA user_version = 3` по `docs/schema.sql`, 12 таблиц, включая `accounts.erased_at`, `accounts.phone`, `account_cohorts`, `erased_external_ids`).
- **Защищённый HTTP-каркас:** `/healthz`, auth-сессии (`GET/POST /login` с `NORISK_ADMIN_PASSWORD` + вводом `operator_name`, `POST /logout`), CSRF-middleware (`SameSite=Lax` + `Origin` + сессионный CSRF-токен), базовый layout с `<meta name="htmx-config">` (`swap: true` для `409`/`422`).
- **Гейт G0:** зелёный `go test ./...`, подтверждённые `401` без сессии и `403` без/с битым CSRF.

### Фаза 1 — Целостное ядро (без переделок транзакции)
- **`internal/domain`:**
  - CSV-парсер: `UTF-8` (с/без BOM) + автодетект/fallback `Windows-1251`, разделители `,`/`;`, очистка пробелов и неразрывных пробелов `\u00A0` в числах, точная минорная арифметика без `float`, строгие ошибки `{row, field, code, message}` без ПДн;
  - детерминированный скоринг v2 (`days_to_expiry` с учётом `payment_term`, `suspended`/`stale` floor `70`, `balance_coverage`, `auto_prolong`, `service_tenure`, `auto_off_share`, режим 5 колонок «Только сроки и статусы», межснимковые сигналы `AccountHistory`, MRR-потери по сигмоиде, агрегация `min(100, max + 4 * max(0, at_risk_count - 1))`, явный `no_score` без `active`/`suspended` услуг, `NULL` вместо `0`);
  - генератор шаблонного черновика обращения (с fallback на идентификаторы).
- **`internal/ingest` (единая транзакция SQLite за один заход):**
  1. валидация снимка (при ошибке — `rejected` без изменения БД);
  2. предохранитель > 20 % пропавших активных услуг (при `>= 5` активных в предыдущем снимке) с in-memory `pending_token` (TTL 10 мин, привязка к сессии, **без записи CSV на диск**);
  3. закрытие истёкших окон наблюдения (`window_end_at < as_of` → `work_assignments.is_active = 0`);
  4. diff услуг и запись `ServiceEvent` (`detected_at = score_runs.as_of`, маппинг последнего `action_logs.status = 'undone'` → `contact_status = 'none'`);
  5. `UPSERT` таблиц `accounts` и `services` с пересчётом оценок;
  6. детерминированное стратифицированное назначение `WorkAssignment` (`SHA256(split_salt + ":" + external_id) ASC`, корзины `loss_bucket`, sticky-когорты `account_cohorts`, единый порог `NORISK_MIN_LOSS_RUB`, VIP-граница `>= NORISK_VIP_LOSS_RUB`, формула `work_count * (100 - split_pct) <= control_count * split_pct`).
- **`internal/cohort` и `internal/report`:**
  - очередь (`work`/`vip_work`, `control`, `low_risk`, `no_score`, фильтр `min_loss`, `status`, `signal`, поиск `q`, пагинация, «Следующий в очереди»);
  - `ActionLog` (`contacted`/`skipped`/`undone`, `reason_tag`) + `409 Conflict` для `control` или без активного назначения;
  - транзакционное обезличивание ПДн `/erase` (152-ФЗ: `external_id = 'erased:' || <hex>`, `display_name = NULL`, `email = NULL`, `phone = NULL`, `erased_at = <now>`, `action_logs.note = NULL`, `work_assignments.is_active = 0`, удаление `account_cohorts`, `erased_external_ids` tombstone);
  - отчёт ITT `work` vs `control` (`renewed / resolved`, `renewed / assigned_total`, просроченные `suspended`, `mixed`, разбивка внутри `work`, секция `vip_work` «VIP-клиенты», таблица причин `reason_tag` и потерянного MRR, единый фильтр `min_loss`, исключение `unassigned`, предупреждение при `< 20` resolved или `100/0`).
- **Гейт G1:** зелёный `go test -race ./...` по всем эталонам `G1`–`G6` из `docs/fixtures/expected.json` + новые кейсы (отрицательный баланс, `CP1251` + `\u00A0`, `min_loss`, `unassigned`, просроченные `suspended`, `contacted → undone → renewed`, закрытие окон, `/erase`).

### Фаза 2 — Веб-интерфейс (4 экрана), 152-ФЗ и интерактивное демо
- **`/import` и демо-контур:** загрузка CSV с `422` (без ПДн) и `409` confirm-баннером (`pending_token`), скачивание шаблона (`GET /demo/template.csv`), демо-кнопки «Демо-снимок 1», «Демо-снимок 2», «Сбросить демо» (`POST /demo/load`, `POST /demo/reset`) и явный запрет загрузки произвольных CSV в `NORISK_DEMO_MODE=true` (`403`) для защиты от чужих ПДн.
- **`/queue`:** вкладки `work` (с бейджем `VIP-клиенты`), `control` (read-only), `low_risk`, `no_score`; фильтры `min_loss`, `status`, `signal` и поиск `q`; экспорт CSV; пагинация; быстрый `skipped` (OOB HTMX).
- **`/customers/{id}`:** карточка риска и услуг, черновик обращения с копированием в 1 клик (Clipboard API + HTTP fallback) и фиксацией `contacted`, кнопка «Отметить и к следующему →», кнопки `skipped` и `undone`, переход «Следующий в очереди», форма обезличивания `/erase` (`confirm=УДАЛИТЬ`), read-only пояснение для `control`.
- **`/report`:** переключение окна `30/60/90` дней и фильтра `min_loss` (HTMX), таблицы ITT `work` vs `control`, разбивка внутри `work`, секция «VIP-клиенты», таблица «Причины обращений и потерь», просроченные `suspended` и жёлтый баннер малой выборки.
- **Гейт G2:** независимый код-ревью (`reviewer`) + аудит безопасности (`security-auditor`) + прохождение всех security-тестов (`401`, `403` CSRF, `403` CSV в демо-режиме, `409` для `control`, отсутствие `secret-pii@example.test`, проверка `/erase`).

### Фаза 3 — Playwright E2E и деплой
- **Обязательный Playwright E2E-конвейер:** `playwright-test-planner` → оценка тест-плана → `playwright-test-generator` → `playwright-test-healer` против живого Go-сервера/Docker-контейнера.
- **Деплой и сухой прогон:** финальная сборка `Dockerfile` (один бинарник + volume для `norisk.db`, `/healthz`), инструкция развёртывания за HTTPS (Caddy с автоматическим TLS) и сухой прогон интерактивного демо.
- **Гейт G3:** зелёные Playwright E2E + успешный сухой прогон демо в контейнере.

### Фаза 4 — Pre-Pilot (после веб-MVP)
- **CLI `norisk backtest` (`FR-006`):** офлайн-прогон серии исторических CSV-снимков с явными датами `as_of` поверх `internal/domain` и `internal/ingest` для расчёта `base_churn_rate`, `high_churn_rate`, `lift` (и `--json`, предупреждение при `< 50` исходах) перед стартом пилота у провайдера.

## Вне MVP (P2)
- Read-only адаптер BILLmanager API (`T019`), доставка задач/алертов в Telegram / amoCRM / Битрикс24, модуль в BILLmarket, лицензионные ключи Ed25519 и калибровка/ML-скоринг — только после интервью и подтверждения `lift` на пилоте.

## Временные инженерные допущения до ответов на `[NEEDS CLARIFICATION]`

- Порог высокого риска `score >= 70`, пропорция `work`/`control` = 70/30 (`NORISK_CONTROL_PERCENT = 30`) со стратификацией по корзинам `loss_bucket`, окно наблюдения = 30 дней.
- Порог снятия предупреждения о малой выборке в отчёте = `20` клиентов с исходами (`resolved`) в каждой группе (`FR-005`), порог предохранителя пропавших услуг = `20 %` при `>= 5` активных услугах (`FR-004`).
- Единый порог ценности `NORISK_MIN_LOSS_RUB` по умолчанию `0 ₽` (без отсечения) и одинаково применяется к `work`, `control` и `vip_work` в назначении, очереди и отчёте; порог VIP `NORISK_VIP_LOSS_RUB` по умолчанию `0` (отключён).
- Фиксация контактов ведётся только внутри NoRisk (без вебхуков в CRM).
