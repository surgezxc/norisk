# Задачи реализации (P1): NoRisk

Основано на [spec.md](spec.md), [architecture.md](architecture.md), [schema.sql](schema.sql), [csv-contract.md](csv-contract.md), [routes-and-ui.md](routes-and-ui.md), [test-plan.md](test-plan.md) и [plan.md](plan.md).
Формат: одна задача — один проверяемый шаг.

## Фаза 0 — Заморозка контрактов, среда и защищённый каркас

> **Гейт G0:** зелёный `go test ./...`, подтверждённые `401`/`403` без сессии/CSRF.

- [x] **T001** **Contract Freeze:** синхронизировать `docs/spec.md`, `docs/csv-contract.md`, `docs/adr/003-rules-snapshot-diff-and-cohort-freeze.md`, `docs/schema.sql`, `docs/architecture.md`, `docs/routes-and-ui.md`, `docs/test-plan.md`, `docs/plan.md`, `docs/tasks.md` и проверить совместимость с эталонами `docs/fixtures/expected.json`.
- [x] **T002** Инициализировать среду и каркас проекта: Go 1.23+, `go.mod`, структуру каталогов (`cmd/norisk`, `internal/{storage,domain,ingest,cohort,report,web}`, `web/{templates,static}`), встроить локальный `htmx.min.js` через `embed.FS`, подготовить базовый `Dockerfile` и загрузку env-конфига (`NORISK_ADMIN_PASSWORD`, `NORISK_DEMO_MODE`, `NORISK_CONTROL_PERCENT`, `NORISK_MIN_LOSS_RUB`, `NORISK_VIP_LOSS_RUB`).
- [x] **T003** Реализовать в `internal/storage` подключение SQLite (`modernc.org/sqlite`, `WAL`, `foreign_keys=ON`, `busy_timeout=5000`) и идемпотентные миграции (`PRAGMA user_version = 3`) строго по `docs/schema.sql` (12 таблиц, `accounts.erased_at`, `accounts.phone`, `account_cohorts`, `erased_external_ids`, nullable `display_name`/`email`/`action_logs.note`).
- [x] **T004** Поднять защищённый HTTP-каркас в `cmd/norisk/main.go` + `internal/web`: `/healthz`, auth-сессии (`GET/POST /login` с `NORISK_ADMIN_PASSWORD` + обязательный `operator_name`, `POST /logout`), CSRF-middleware (`SameSite=Lax` + `Origin` + сессионный CSRF-токен), базовый layout с `<meta name="htmx-config">` (`swap: true` для `409`/`422`) и автотесты гейта G0 (`401`/`403` без сессии/CSRF).

## Фаза 1 — Целостное ядро (без переделок транзакции)

> **Гейт G1:** зелёный `go test -race ./...` по `G1`–`G6` (`docs/fixtures/expected.json`) + новые кейсы.

- [x] **T005** Реализовать в `internal/domain` модели и CSV-парсер: `UTF-8` (с/без BOM) + автодетект/fallback `Windows-1251`, разделители `,`/`;`, очистка пробелов и неразрывных пробелов `\u00A0` в числах, точная арифметика в целых минорных единицах без `float`, разделение `NULL` и `0`, валидация структуры и уникальности `service_id` с ошибками `{row, field, code, message}` без ПДн.
- [x] **T006** Реализовать в `internal/domain` детерминированный скоринг v2 (`days_to_expiry` с учётом `payment_term`, `suspended`/`stale` floor `70`, `balance_coverage`, `auto_prolong`, `service_tenure`, `auto_off_share`, режим 5 колонок «Только сроки и статусы», межснимковые сигналы `AccountHistory`, MRR-потери по сигмоиде, агрегация `min(100, max + 4 * max(0, at_risk_count - 1))`, `no_score` без `active`/`suspended` услуг) и генератор вариантов черновика обращения (`BuildDraftVariants`, с fallback на идентификаторы).
- [x] **T007** Реализовать в `internal/ingest` единую транзакцию импорта SQLite: валидация → предохранитель > 20 % (при `>= 5` активных услугах в предыдущем снимке) с in-memory `pending_token` (TTL 10 мин, привязка к сессии, без записи на диск) → закрытие истёкших окон (`window_end_at < as_of` → `is_active = 0`) → diff (1-к-1 детектор замены MRR, `renewed` для `active`) и запись `ServiceEvent` (`detected_at = as_of`, маппинг `action_logs.status = 'undone' → 'none'`) → `UPSERT Account/Service` → детерминированное стратифицированное назначение `WorkAssignment` (`SHA256(split_salt + ":" + external_id) ASC`, корзины `loss_bucket`, sticky-когорты `account_cohorts`, единый порог `NORISK_MIN_LOSS_RUB`, VIP-граница `>= NORISK_VIP_LOSS_RUB`).
- [x] **T008** Реализовать в `internal/cohort` запросы очереди (`work`/`vip_work`, `control`, `low_risk`, `no_score`, фильтр `min_loss`, статусы `all|pending|contacted|skipped`, фильтр `signal`, поиск `q`, пагинация, «Следующий в очереди»), запись `ActionLog` (`contacted`/`skipped`/`undone`, `reason_tag`, `409 Conflict` для `control` или без активного назначения) и транзакционное обезличивание ПДн `/erase` (`external_id = 'erased:' || <random_hex>`, `display_name = NULL`, `email = NULL`, `phone = NULL`, `erased_at = <now>`, `action_logs.note = NULL`, `work_assignments.is_active = 0`, удаление `account_cohorts`, `erased_external_ids` tombstone).
- [x] **T009** Реализовать в `internal/report` расчёт отчёта ITT за окно (`30`/`60`/`90` дней) с единым фильтром `min_loss` и исключением `unassigned`: уникальные клиенты (`renewed`/`churned`/`mixed`), обе доли `renewed / resolved` и `renewed / assigned_total`, сумма продлений `renewed_revenue_minor`, отдельный счётчик просроченных `suspended`, разбивка внутри `work` (`contacted`/`skipped`/`none`), секция `vip_work` («VIP-клиенты»), таблица причин `reason_tag` и потерянного MRR (`LostMRRMinor`), и `small_sample_warning` при `< 20` resolved или `100/0`.
- [x] **T010** Написать полный набор юнит- и интеграционных тестов ядра (`go test -race ./...`): эталоны `G1`–`G6` из `docs/fixtures/expected.json`, отрицательный баланс, `CP1251` + `\u00A0`, `min_loss`, `unassigned`, просроченные `suspended`, цепочка `contacted → undone → renewed`, закрытие окон, заморозка когорт, `/erase` и отсутствие ПДн в ошибках.

## Фаза 2 — Веб-интерфейс (4 экрана), 152-ФЗ и интерактивное демо

> **Гейт G2:** независимый код-ревью (`reviewer`) + аудит безопасности (`security-auditor`) + зелёные security-тесты.

- [x] **T011** Реализовать экран `/import` (`GET`/`POST /import`) и демо-контур (`POST /demo/load`, `POST /demo/reset`, `GET /demo/template.csv`): ошибки `422` без ПДн, `409` confirm-баннер с `pending_token`, история последних 10 `score_runs`, демо-кнопки «Демо-снимок 1», «Демо-снимок 2», «Сбросить демо», скачивание шаблона CSV и запрет загрузки произвольных CSV в `NORISK_DEMO_MODE=true` (`403`, защита от чужих ПДн).
- [x] **T012** Реализовать экран `/queue` (`GET /queue` + HTMX `#queue-table` + `GET /queue/export.csv`): выборка `work` (с `vip_work` и бейджем «VIP-клиенты»), `control` (read-only), `low_risk`, `no_score`; фильтры `min_loss`, `status`, `signal`, поиск `q`; пагинация; шапка с режимом (`70/30`/`100/0`, пороги); быстрый `skipped` прямо из строки очереди (OOB-свап).
- [x] **T013** Реализовать экран `/customers/{id}`, `POST /customers/{id}/actions` и `POST /customers/{id}/erase`: карточка риска и услуг, черновик обращения с копированием в 1 клик (Clipboard API + HTTP fallback) и фиксацией `contacted`, кнопка «Отметить и к следующему →», кнопки `skipped` и `undone`, кнопка «Следующий в очереди», форма обезличивания ПДн (`confirm=УДАЛИТЬ`), read-only пояснение для `control`.
- [x] **T014** Реализовать экран `/report` (`GET /report` + HTMX `#report-body`): переключение окна `30/60/90` дней и фильтр `min_loss`, основная таблица ITT `work` vs `control` (`renewed/resolved`, `renewed/assigned_total`, просроченные `suspended`, сумма продлений), диагностическая разбивка внутри `work`, секция «VIP-клиенты», таблица «Причины обращений и потерь», жёлтый баннер предупреждения при `< 20` resolved или `100/0`.
- [x] **T015** Написать security-тесты (`401` без сессии, `403` CSRF, `403` произвольный CSV в демо-режиме, `409` для `control`, отсутствие `secret-pii@example.test` в ошибках/логах, проверка `/erase`) и пройти Гейт G2: независимый код-ревью (`reviewer`) и аудит безопасности (`security-auditor`).

## Фаза 3 — Playwright E2E и деплой

> **Гейт G3:** зелёные Playwright E2E + сухой прогон демо в контейнере.

- [x] **T016** Выполнить обязательный полный Playwright E2E-конвейер (`playwright-test-planner` → `playwright-test-generator` → `playwright-test-healer`) против живого Go-сервера/контейнера по всем сценариям из `docs/test-plan.md`.
- [x] **T017** Собрать и проверить финальный `Dockerfile` (один статический бинарник + том для `norisk.db`, `/healthz`), подготовить инструкцию развёртывания за HTTPS (Caddy с автоматическим TLS) и выполнить сухой прогон интерактивного демо.

## Фаза 4 — Pre-Pilot (после веб-MVP)

- [x] **T018** Реализовать CLI-команду `norisk backtest` (`FR-006`) поверх пакетов `internal/domain` и `internal/ingest` для серии исторических CSV с явными датами `as_of`: вывод `events_total`, `base_churn_rate`, `high_churn_rate`, `lift` (и `--json`), `small_sample_warning` при `< 50` исходах + тест на синтетической истории.

---

## Вне MVP (P2)

- **T019** Read-only адаптер BILLmanager API (через тот же `ingest`-пайплайн) — полностью вынесено из MVP в P2 (после интервью и подтверждения `lift` на пилоте, вместе с доставкой задач в Telegram/CRM, модулем BILLmarket и лицензиями Ed25519).
