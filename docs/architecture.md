# Архитектура и выбор стека: NoRisk

> Документ составлен по шагам пары 7 (детектор переусложнения и выбор стека под историю P1 и команду) и дополнен на паре 8 (модель данных из P1, схема компонентов, ссылки на ADR).

## Ограничения проекта (вводные для выбора стека)

- **Команда:** 1 человек (продуктовый/системный аналитик, не разработчик — разработка ведётся через ИИ-агентов в Antigravity).
- **Цель MVP:** проверить историю P1 из [spec.md](spec.md) (импорт снимка, расчёт риска и денег, очередь `work`/`control`, фиксация контактов, сравнение исходов).
- **Нагрузка на пилоте:** 1–5 операторов у заказчика, 1 000–30 000 клиентов.
- **Хостинг и бюджет:** on-prem у заказчика или недорогой VPS в РФ (в т.ч. без платных облачных сервисов и сложных внешних зависимостей).
- **Срок:** фиксирован расписанием курса (запуск к паре 16); при нехватке времени режется объём фич, а не переносится срок.

## Детектор переусложнения (сравнение «на вырост» и под P1)

- **Что появилось бы без ограничений («на вырост»):** отдельный SPA-фронтенд + backend API + PostgreSQL + Redis + брокер задач (Celery/RabbitMQ) + отдельная аналитическая БД + Kubernetes.
- **Что убираем для P1 (и ничего не ломается):** Kubernetes, брокеры очередей, Redis, PostgreSQL, отдельный Node.js/React-фронтенд. При 1–5 операторах и 10–30k клиентов пересчёт в памяти на Go и хранение в локальном файле SQLite (WAL) работают быстрее секунды и не требуют отдельной инфраструктуры.

## Сравнение вариантов стека

| Критерий | Вариант 0 (база): `Доработка старого Python-прототипа (FastAPI + SQLite + React/TS)` | Вариант A: `Go + SQLite (WAL) + html/template + HTMX` | Вариант B: `Go API + SQLite (WAL) + React/TS (Vite)` | Вариант C: `Go + Postgres + Redis + React/TS` |
|---|---|---|---|---|
| **1. Сколько до P1?** | Быстрый старт на готовом CSV/WHMCS, но код разросся до 16 хакатонных/on-prem фич и двух стеков — правки тянут регрессии в React + API + OpenAPI | Чистый старт строго под `FR-001`–`FR-006`: один язык, одна сборка, нет CORS и двойных DTO; цена — переписать CSV-импорт и скоринг с нуля | Дольше на ~30–50 %: два стека (Go и TS), синхронизация контрактов API | В 2–3 раза дольше: миграции, пулы, брокер, несколько контейнеров |
| **2. Скорость на большой базе (10k–30k клиентов)** | В замере старого прототипа на 10k клиентов полный пересчёт + запись занимают ~3,1 с (всё это время блокируется запись в SQLite) | Расчёт правил в памяти на Go занимает десятки–сотни миллисекунд, кратно сокращая время блокировки записи в SQLite (дисковый I/O остаётся ограничен SQLite WAL) | То же преимущество Go на бэкенде | Высокий запас под параллельную запись, избыточно для 1–5 операторов |
| **3. Знает ли команда?** | Стек уже знаком (0 жетонов), но поддерживать 16 старых фич и два языка соло через агента тяжело | Автор не разработчик: один язык и серверный HTML проще контролировать автотестами и запуском `go test ./...` | Сложнее проверять работу агента сразу в двух языках и сборках | Много инфраструктурных деталей, где легко застрять без бэкенд-опыта |
| **4. Хостинг и РФ?** | Один Docker-контейнер (~240 МБ RAM, сборка Node + Python) | Идеально: один статический бинарник (~20 МБ) + файл SQLite, ставится на любой VPS в РФ или on-prem | Один Docker-контейнер со сборкой статики, но тяжелее CI/сборка | Дороже VPS, сложнее поддержка |
| **5. Знает ли модель?** | Отлично | Отлично (`net/http`, `html/template`, `database/sql` + SQLite, HTMX) | Отлично | Хорошо, но склонна усложнять обвязку |
| **6. Жетоны новизны (лимит ~3)** | **0 жетонов**, но высокий долг старого кода | **2 жетона:** Go + серверные шаблоны с HTMX (SQLite уже знаком) | **2–3 жетона:** Go + React/TS + склейка API | **3+ жетона:** перебор бюджета новизны |
| **Что сломается первым?** | Поддержка и скорость итераций: каждое изменение P1 задевает 16 старых фич, 2 языка и ~3 с блокировки пересчёта | Цена переписывания базового импорта с нуля + сложный клиентский интерактив без перезапросов на сервер | Скорость итераций одного человека: любая правка требует изменений и в Go, и в TS | Потеря фокуса и срыв срока из-за инфраструктуры |

## Выбор стека

**Выбран Вариант A: `Go + SQLite (WAL) + html/template + HTMX` (один бинарник / один Docker-контейнер).**

**Почему (в том числе против доработки старого Python-прототипа):**
1. **Производительность пересчёта на 10k–30k клиентов:** в старом Python-прототипе пересчёт 10k клиентов держит блокировку записи SQLite ~3,1 с; перенос расчёта в скомпилированный Go сокращает CPU-часть в разы (до долей секунды), уменьшая окно блокировки транзакции (при этом скорость записи на диск честно ограничена SQLite WAL).
2. **Один слой вместо двух стеков и 16 старых фич:** отказ от перегруженного хакатонного прототипа (`FastAPI + React/TS`) в пользу одного бинарника на Go с серверным рендером позволяет одному не-разработчику с ИИ-агентом удерживать узкий фокус строго на истории P1 (`FR-001`–`FR-006`).
3. **Идеальный on-prem деплой в РФ:** один статический файл (~20 МБ) + локальная SQLite, без Node.js и внешних облачных сервисов, в пределах бюджета новизны (2 жетона).

**Осознанный риск:** переписывание базового CSV-импорта с нуля при фиксированном сроке курса (пара 16). Смягчается жёстким ограничением объёма MVP до `FR-001`–`FR-006` и отказом от всех второстепенных фич до завершения интервью и пилота.

## Вывод сущностей из истории P1

Сущности не придумываются «на вырост», а выводятся напрямую из шагов и требований `FR-001`–`FR-006` в [spec.md](spec.md):

| Шаг истории P1 | Что происходит в системе | Какие сущности нужны |
|---|---|---|
| **Шаг 1 (`FR-001`)** | Загрузка снимка из CSV (или встроенного демо-набора); транзакционный расчёт `risk-score`, потерь и причины (или `no_score`) | `ScoreRun`, `Account`, `Service` |
| **Шаг 2 (`FR-002`)** | Разделение `score >= 70` (выше порога `NORISK_MIN_LOSS_RUB`) на `work` и `control` (70/30 со стратификацией по сумме потерь) и заморозкой на окно наблюдения | `WorkAssignment` |
| **Шаг 3 (`FR-003`)** | Отработка клиента из очереди `work`: фиксация статуса (`contacted` / `skipped` / `undone`), оператора, времени и `score` | `ActionLog` |
| **Шаг 4 (`FR-004`, `FR-005`)** | Сравнение снимков с предохранителем (> 20 % пропавших услуг при `>= 5` активных), фиксация `renewed` / `churned` и отчёт `work` vs `control` (ITT) + разбивка `contacted` | `ServiceEvent`, `ScoreRun` |
| **Pre-Pilot (`FR-006`, Фаза 4)** | Офлайн-прогон серии исторических снимков с явными `as_of` через те же `Scorer` и `Ingest/Diff` | `norisk backtest` (CLI, in-memory SQLite) |
| **Эксплуатация и 152-ФЗ (схема v3)** | Sticky-когорты, tombstones обезличенных `external_id`, соль ПДн, настройки режима и публичная воронка / отзывы | `AccountCohort`, `ErasedExternalID`, `AppMeta`, `AppSettings`, `ProductEvent`, `FeedbackEntry` |

## Модель данных (ER-схема, 12 таблиц, схема v3)

> Точная DDL-схема и ограничения `CHECK`/`NULL` — в [`docs/schema.sql`](schema.sql) и `internal/storage/schema.sql` (`PRAGMA user_version = 3`).

```mermaid
erDiagram
    ScoreRun ||--o{ Account : "updates"
    ScoreRun ||--o{ Service : "updates"
    ScoreRun ||--o{ WorkAssignment : "starts"
    ScoreRun ||--o{ ServiceEvent : "detects"
    Account ||--o{ Service : "owns"
    Account ||--o{ WorkAssignment : "assigned"
    Account ||--o{ ActionLog : "logged"
    Account ||--o| AccountCohort : "sticky"
    WorkAssignment ||--o{ ActionLog : "tracks"
    WorkAssignment ||--o{ ServiceEvent : "attributes"
    Service ||--o{ ServiceEvent : "emits"

    ScoreRun {
        int id PK
        text source "csv | demo | billmanager (P2)"
        text as_of
        text status "completed | rejected | awaiting_confirm"
        int accounts_total
        int scored_count
        int no_score_count
        text note "tech note without PII"
        int limited_data_mode "0 | 1"
        text created_at
    }

    Account {
        int id PK
        text external_id UK
        text display_name "NULL if empty or erased"
        text email "NULL if empty or erased"
        text phone "NULL if empty or erased"
        int balance_minor "NULL if unknown"
        text currency
        text score_status "scored | no_score"
        int risk_score "NULL if no_score"
        int expected_loss_minor "NULL if no_score (MRR)"
        int nearest_payment_minor "NULL if no_score"
        text risk_reason
        text top_factors_json
        int last_run_id FK
        text updated_at
        text erased_at "NULL or ISO-8601 UTC (152-FZ)"
    }

    Service {
        int id PK
        int account_id FK
        text external_id UK
        text plan_name
        int price_minor
        text payment_term "hour | day | week | month | quarter | half_year | year | other"
        text status "active | suspended | cancelled | deleted"
        text created_at "NULL if unknown"
        text expires_at
        int auto_prolong "0 | 1 | NULL if unknown"
        int service_score "0..100 | NULL"
        int expected_loss_minor "MRR | NULL"
        text factors_json
        int last_run_id FK
    }

    WorkAssignment {
        int id PK
        int account_id FK
        int assigned_run_id FK
        text cohort "work | control | vip_work"
        text loss_bucket "low | mid | high | vip"
        text window_start_at
        text window_end_at
        int initial_score
        int expected_loss_minor
        int is_active "0 | 1"
    }

    ActionLog {
        int id PK
        int account_id FK
        int assignment_id FK
        text operator_id
        text status "contacted | skipped | undone"
        int score_at_action
        text note "NULL if empty or erased"
        text reason_tag "anonymized reason | NULL"
        text created_at
    }

    ServiceEvent {
        int id PK
        int service_id FK
        int account_id FK
        int score_run_id FK
        int assignment_id FK "NULL if unassigned"
        text event_type "renewed | churned"
        text cohort "work | control | vip_work | unassigned"
        text contact_status "contacted | skipped | none"
        int amount_minor
        text prev_expires_at
        text new_expires_at
        text detected_at
    }

    AccountCohort {
        int account_id PK
        text cohort "work | control"
        text assigned_at
    }

    ErasedExternalID {
        text external_id_hash PK "salted SHA-256"
        text erased_at
    }

    AppMeta {
        text key PK "e.g. pii_hash_salt"
        text value
    }

    AppSettings {
        text key PK "e.g. control_percent"
        text value
    }

    ProductEvent {
        int id PK
        text event_name
        text path
        text referrer_host
        text utm_source
        text created_at
    }

    FeedbackEntry {
        int id PK
        text role_or_contact
        text message
        text source_page
        text created_at
    }
```

### Ключевые инварианты схемы (v3)

- **12 таблиц и индексы v3:** помимо 6 базовых таблиц (`score_runs`, `accounts`, `services`, `work_assignments`, `action_logs`, `service_events`), схема v3 включает `account_cohorts` (sticky-когорта клиента), `erased_external_ids` (необратимые salted SHA-256 хэши обезличенных `external_id`), `app_meta`, `app_settings`, `product_events` (обезличенная воронка) и `feedback_entries` (отзывы), а также индексы v3 `ix_action_logs_account_time`, `ix_work_assignments_window_cohort`, `idx_product_events_name_time`, `idx_feedback_entries_created` (и базовые индексы очереди/diff/отчёта).
- **Деньги без `float`:** `balance_minor`, `price_minor`, `expected_loss_minor` (MRR), `nearest_payment_minor`, `amount_minor` хранятся в целых минорных единицах (копейки/центы) в одной валюте установки.
- **Явное отсутствие оценки и пропусков:** при отсутствии у клиента услуг в статусе `active`/`suspended` выставляется `Account.score_status = 'no_score'` и `risk_score IS NULL`; при отсутствии `balance_minor` и `auto_prolong` выставляется `score_runs.limited_data_mode = 1`; битые обязательные поля отклоняют снимок целиком (`status = 'rejected'`); необязательные поля (`balance_minor`, `created_at`, `auto_prolong`) при пропуске хранятся как `NULL` и не превращаются в `0`/`false` (`FR-001`, `ADR-003`).
- **Неизменность стратифицированной когорты в окне и sticky-привязка:** на активное окно (`window_start_at..window_end_at`, `is_active = 1`) у клиента существует не более одного `WorkAssignment` (для `score >= 70` и `expected_loss_minor >= NORISK_MIN_LOSS_RUB * 100`: детерминированный SHA-256 сплит по `NORISK_CONTROL_PERCENT` `0..50`, по умолч. 70/30 по корзине `loss_bucket`, либо `vip_work` при `NORISK_VIP_LOSS_RUB > 0` и `expected_loss_minor >= NORISK_VIP_LOSS_RUB * 100`), при этом `account_cohorts` сохраняет закреплённую когорту (`work`/`control`) между окнами 60/90 дней. Истёкшие окна (`window_end_at < as_of`) закрываются (`is_active = 0`) перед diff.
- **Предохранитель diff, обезличивание (152-ФЗ) и агрегация по клиенту:** при пропаже > 20 % активных услуг в одном снимке (если ранее было `>= 5` активных/приостановленных услуг) автозапись `churned` блокируется (`status = 'awaiting_confirm'`) до подтверждения (`FR-004`). `ServiceEvent` фиксирует `cohort`, `contact_status` (с маппингом `undone → none`), `amount_minor` и `detected_at = score_runs.as_of`; отчёт (`FR-005`) агрегирует исходы на уровне уникального клиента (`renewed` / `churned` / `mixed`), исключает `unassigned`, сравнивает всю группу `work` с `control` (Intention-to-Treat), выводит `contacted`, `vip_work`, просроченные `suspended` и таблицу причин `reason_tag` с потерянным MRR отдельно. Обезличивание клиента по 152-ФЗ (`POST /customers/{id}/erase`) записывает salted SHA-256 tombstone в `erased_external_ids`, очищает ПДн (`accounts.display_name/email/phone = NULL`, `external_id = 'erased:' || <hex>`, `erased_at = <now>`, `services.external_id`/`plan_name`, `action_logs.note = NULL`, `work_assignments.is_active = 0`, удаляет `account_cohorts`, чистит RAM-буфер `PendingStore` и сбрасывает WAL) без искажения обезличенных агрегатов `service_events` и `reason_tag`.

## Схема компонентов

```mermaid
flowchart LR
    Operator["Оператор (Браузер + HTMX)"] -->|"HTTP / HTML-фрагменты"| Web["Go HTTP Server (net/http + html/template)"]
    Analyst["Аналитик (CLI, Фаза 4 Pre-Pilot)"] -->|"Исторические CSV + as_of"| Backtest["CLI (norisk backtest / norisk stats)"]
    BillingCSV["CSV-выгрузка биллинга / Демо-набор"] -->|"Файл снимка"| Ingest["Ingest & Diff (транзакция + порог 20%)"]

    subgraph SingleBinary["Один бинарник NoRisk (Go)"]
        Web --> Ingest
        Web --> Cohort["Queue, Actions & 152-FZ Erase"]
        Web --> Report["Cohort Report (work vs control ITT + contacted)"]
        Ingest --> Scorer["Rule Scorer v2 (MRR, payment_term, limited mode, history)"]
        Backtest --> Ingest
        Backtest --> Scorer
        Backtest --> DB
        Ingest --> DB[("SQLite WAL (norisk.db)")]
        Cohort --> DB
        Report --> DB
    end
```

## Архитектурные решения (ADR)

- [ADR-001: SQLite (WAL) в одном бинарнике на Go вместо PostgreSQL и отдельных воркеров](adr/001-sqlite-wal-single-binary.md)
- [ADR-002: Серверный рендер `html/template` + HTMX вместо отдельного SPA](adr/002-htmx-templates-instead-of-spa.md)
- [ADR-003: Правила скоринга, транзакционный diff снимков и заморозка когорт `work`/`control`](adr/003-rules-snapshot-diff-and-cohort-freeze.md)

## Поставка, лицензирование и ориентир P2 (вне объёма P1)

- **Формат поставки:** один скомпилированный Go-бинарник (~20 МБ) + `norisk.db`, разворачивается на Linux-сервере заказчика в РФ рядом с BILLmanager (веб-доступ команды по HTTPS, 152-ФЗ); опционально — выделенный managed-инстанс на РФ-VPS вендора (без мультитенантного SaaS).
- **Модель продаж и лицензирования:** B2B-подписка по счёту/договору за лицензионный ключ (в P2 — асимметричная подпись Ed25519 с проверкой публичным ключом внутри бинарника на компанию и срок действия) + обновления и поддержка.
- **Воронка внедрения:** публичное демо в 1 клик (в т.ч. для Product Radar) → прямой выход на хостеров из реестра РКН → бесплатный офлайн-бэктест (`norisk backtest`) на обезличенном CSV → 30-дневный пилот (`work` vs `control`) → годовая/помесячная подписка.
- **Переносится в P2 (после подтверждения `lift` на реальных выгрузках):** автозабор по BILLmanager API вместо ручного CSV, доставка очереди/алертов в Telegram / amoCRM / Битрикс24, публикация модуля в BILLmarket, лицензионные ключи Ed25519.
