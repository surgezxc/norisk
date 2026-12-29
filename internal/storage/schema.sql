-- NoRisk SQLite Schema (v5, PRAGMA user_version = 5)
-- Драйвер: modernc.org/sqlite (без CGO), режим WAL, foreign_keys = ON, busy_timeout = 5000.
-- Контракт для всех пакетов (db, ingest, cohort, web) и команды ИИ-агентов.
--
-- КЛЮЧЕВЫЕ ПРАВИЛА:
-- 1. Деньги хранятся строго в целых минорных единицах (копейки/центы, INTEGER), без REAL/FLOAT.
-- 2. Нехватка обязательных данных = score_status='no_score' и risk_score IS NULL (никогда не 0).
-- 3. Необязательные поля (balance_minor, created_at, auto_prolong) при пропуске = NULL (никогда не 0).
-- 4. При импорте нового снимка accounts и services обновляются через UPSERT по external_id,
--    а НЕ через DELETE FROM accounts — так сохраняются FK, когорты work/control и история ActionLog.
-- 5. Обезличивание ПДн клиента по 152-ФЗ выполняется через POST /customers/{id}/erase
--    в одной транзакции:
--      - INSERT OR REPLACE INTO erased_external_ids (salted SHA-256(salt || ':' || external_id))
--      - UPDATE accounts SET external_id = 'erased:' || <random_hex>,
--                            display_name = NULL, email = NULL, erased_at = <now> WHERE id = ?
--      - UPDATE services SET external_id = 'erased:' || <random_hex>, plan_name = '' WHERE account_id = ?
--      - UPDATE action_logs SET note = NULL WHERE account_id = ?
--      - UPDATE work_assignments SET is_active = 0 WHERE account_id = ?
--    Так ПДн полностью удаляются, клиент исчезает из активной очереди, повторный импорт не
--    «воскрешает» ПДн и не перепривязывает услуги, а обезличенные агрегаты service_events
--    и A/B-отчёта сохраняются без искажений.
--    Каскад ON DELETE CASCADE на внешних ключах сохранён на случай жёсткого удаления из БД.

PRAGMA journal_mode = WAL;
PRAGMA foreign_keys = ON;
PRAGMA busy_timeout = 5000;

-- 1. Журнал прогонов импорта/расчёта (FR-001)
CREATE TABLE IF NOT EXISTS score_runs (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    source          TEXT    NOT NULL CHECK (source IN ('csv', 'demo', 'billmanager')), -- 'billmanager' зарезервировано для P2
    as_of           TEXT    NOT NULL, -- ISO-8601 UTC, напр. '2026-12-01T12:00:00Z'
    status          TEXT    NOT NULL CHECK (status IN ('completed', 'rejected', 'awaiting_confirm')),
    accounts_total  INTEGER NOT NULL DEFAULT 0 CHECK (accounts_total >= 0),
    scored_count    INTEGER NOT NULL DEFAULT 0 CHECK (scored_count >= 0),
    no_score_count  INTEGER NOT NULL DEFAULT 0 CHECK (no_score_count >= 0),
    note              TEXT    NOT NULL DEFAULT '', -- тех. пометка без ПДн (152-ФЗ)
    limited_data_mode INTEGER NOT NULL DEFAULT 0 CHECK (limited_data_mode IN (0, 1)),
    created_at        TEXT    NOT NULL
);

-- 2. Клиенты (обновляются UPSERT-ом по external_id, НЕ удаляются при замене снимка)
CREATE TABLE IF NOT EXISTS accounts (
    id                    INTEGER PRIMARY KEY AUTOINCREMENT,
    external_id           TEXT    NOT NULL UNIQUE,
    display_name          TEXT, -- NULL при пропуске или после обезличивания по 152-ФЗ
    email                 TEXT, -- NULL при пропуске или после обезличивания по 152-ФЗ
    phone                 TEXT, -- NULL при пропуске или после обезличивания по 152-ФЗ
    balance_minor         INTEGER, -- NULL = неизвестно (не 0!)
    currency              TEXT    NOT NULL DEFAULT 'RUB',
    score_status          TEXT    NOT NULL DEFAULT 'no_score' CHECK (score_status IN ('scored', 'no_score')),
    risk_score            INTEGER CHECK (risk_score IS NULL OR (risk_score >= 0 AND risk_score <= 100)),
    expected_loss_minor   INTEGER CHECK (expected_loss_minor IS NULL OR expected_loss_minor >= 0),
    nearest_payment_minor INTEGER CHECK (nearest_payment_minor IS NULL OR nearest_payment_minor >= 0),
    risk_reason           TEXT    NOT NULL DEFAULT '',
    top_factors_json      TEXT    NOT NULL DEFAULT '',
    last_run_id           INTEGER NOT NULL REFERENCES score_runs(id) ON DELETE RESTRICT,
    updated_at            TEXT    NOT NULL,
    erased_at             TEXT, -- ISO-8601 UTC или NULL; заполняется при обезличивании ПДн по 152-ФЗ
    CHECK (
        (score_status = 'scored'   AND risk_score IS NOT NULL AND expected_loss_minor IS NOT NULL) OR
        (score_status = 'no_score' AND risk_score IS NULL     AND expected_loss_minor IS NULL)
    )
);

-- 3. Услуги клиентов (обновляются UPSERT-ом по external_id)
CREATE TABLE IF NOT EXISTS services (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id          INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    external_id         TEXT    NOT NULL UNIQUE,
    plan_name           TEXT    NOT NULL DEFAULT '',
    price_minor         INTEGER NOT NULL CHECK (price_minor >= 0),
    payment_term        TEXT    NOT NULL DEFAULT 'month'
                                CHECK (payment_term IN ('hour', 'day', 'week', 'month', 'quarter', 'half_year', 'year', 'other')),
    status              TEXT    NOT NULL CHECK (status IN ('active', 'suspended', 'cancelled', 'deleted')),
    created_at          TEXT,   -- ISO-8601 UTC или NULL, если дата создания неизвестна
    expires_at          TEXT    NOT NULL, -- ISO-8601 UTC
    auto_prolong        INTEGER CHECK (auto_prolong IS NULL OR auto_prolong IN (0, 1)), -- NULL = неизвестно
    service_score       INTEGER CHECK (service_score IS NULL OR (service_score >= 0 AND service_score <= 100)),
    expected_loss_minor INTEGER CHECK (expected_loss_minor IS NULL OR expected_loss_minor >= 0),
    factors_json        TEXT    NOT NULL DEFAULT '',
    last_run_id         INTEGER NOT NULL REFERENCES score_runs(id) ON DELETE RESTRICT
);

-- 4. Замороженное назначение в когорту work/control на окно наблюдения (FR-002)
CREATE TABLE IF NOT EXISTS work_assignments (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id          INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    assigned_run_id     INTEGER NOT NULL REFERENCES score_runs(id) ON DELETE RESTRICT,
    cohort              TEXT    NOT NULL CHECK (cohort IN ('work', 'control', 'vip_work')),
    loss_bucket         TEXT    NOT NULL CHECK (loss_bucket IN ('low', 'mid', 'high', 'vip')),
    window_start_at     TEXT    NOT NULL, -- ISO-8601 UTC (= as_of на момент назначения)
    window_end_at       TEXT    NOT NULL, -- ISO-8601 UTC (= window_start_at + 30d по умолчанию)
    initial_score       INTEGER NOT NULL CHECK (initial_score >= 70 AND initial_score <= 100),
    expected_loss_minor INTEGER NOT NULL CHECK (expected_loss_minor >= 0),
    is_active           INTEGER NOT NULL DEFAULT 1 CHECK (is_active IN (0, 1))
);

-- Инвариант FR-002: у одного клиента не более одного активного назначения в окне наблюдения.
CREATE UNIQUE INDEX IF NOT EXISTS ux_work_assignments_active_account
    ON work_assignments(account_id)
    WHERE is_active = 1;

-- 5. Журнал действий оператора по клиентам из очереди work (FR-003)
CREATE TABLE IF NOT EXISTS action_logs (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id      INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    assignment_id   INTEGER NOT NULL REFERENCES work_assignments(id) ON DELETE CASCADE,
    operator_id     TEXT    NOT NULL,
    status          TEXT    NOT NULL CHECK (status IN ('contacted', 'skipped', 'undone')),
    score_at_action INTEGER NOT NULL CHECK (score_at_action >= 0 AND score_at_action <= 100),
    note            TEXT, -- NULL при отсутствии заметки или после обезличивания по 152-ФЗ
    reason_tag      TEXT CHECK (reason_tag IS NULL OR reason_tag IN ('price', 'support_issue', 'payment_failed', 'accounting_delay', 'project_closed', 'competitor', 'will_renew', 'other')),
    created_at      TEXT    NOT NULL
);

-- 6. События продлений и уходов, зафиксированные при diff снимков (FR-004, FR-005)
CREATE TABLE IF NOT EXISTS service_events (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    service_id      INTEGER NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    account_id      INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    score_run_id    INTEGER NOT NULL REFERENCES score_runs(id) ON DELETE RESTRICT,
    assignment_id   INTEGER REFERENCES work_assignments(id) ON DELETE SET NULL,
    event_type      TEXT    NOT NULL CHECK (event_type IN ('renewed', 'churned')),
    cohort          TEXT    NOT NULL CHECK (cohort IN ('work', 'control', 'vip_work', 'unassigned')),
    contact_status  TEXT    NOT NULL CHECK (contact_status IN ('contacted', 'skipped', 'none')),
    amount_minor    INTEGER NOT NULL CHECK (amount_minor >= 0),
    prev_expires_at TEXT    NOT NULL,
    new_expires_at  TEXT,   -- NULL при churned, если услуга исчезла из выгрузки
    detected_at     TEXT    NOT NULL,
    UNIQUE (service_id, score_run_id, event_type)
);

-- Индексы под рабочие запросы (очередь, diff, отчёт за окно)
CREATE INDEX IF NOT EXISTS ix_accounts_queue
    ON accounts(score_status, risk_score DESC, expected_loss_minor DESC, id ASC);

CREATE INDEX IF NOT EXISTS ix_services_account
    ON services(account_id);

CREATE INDEX IF NOT EXISTS ix_services_status_run
    ON services(status, last_run_id);

CREATE INDEX IF NOT EXISTS ix_work_assignments_cohort_window
    ON work_assignments(cohort, is_active, window_end_at);

CREATE INDEX IF NOT EXISTS ix_action_logs_assignment_time
    ON action_logs(assignment_id, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS ix_service_events_window_cohort
    ON service_events(detected_at, cohort, account_id);

CREATE INDEX IF NOT EXISTS ix_service_events_assignment_type
    ON service_events(assignment_id, event_type);

CREATE INDEX IF NOT EXISTS ix_action_logs_account_time
    ON action_logs(account_id, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS ix_work_assignments_window_cohort
    ON work_assignments(window_start_at, cohort, expected_loss_minor);

-- 7. Системные метаданные приложения без ПДн (например, соль для хэширования 152-ФЗ)
CREATE TABLE IF NOT EXISTS app_meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

-- 8. Необратимые salted SHA-256 хэши external_id обезличенных клиентов (152-ФЗ: запрет повторного импорта ПДн)
CREATE TABLE IF NOT EXISTS erased_external_ids (
    external_id_hash TEXT PRIMARY KEY,
    erased_at        TEXT NOT NULL
);

-- 9. Обезличенная продуктовая аналитика воронки (Product Radar, без ПДн/IP/cookie)
CREATE TABLE IF NOT EXISTS product_events (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    event_name    TEXT    NOT NULL CHECK (length(trim(event_name)) > 0 AND length(event_name) <= 64),
    path          TEXT    NOT NULL DEFAULT '',
    referrer_host TEXT    NOT NULL DEFAULT '',
    utm_source    TEXT    NOT NULL DEFAULT '',
    created_at    TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
);
CREATE INDEX IF NOT EXISTS idx_product_events_name_time ON product_events (event_name, created_at);

-- 10. Встроенная форма обратной связи с лендинга/демо
CREATE TABLE IF NOT EXISTS feedback_entries (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    role_or_contact     TEXT    NOT NULL DEFAULT '',
    message             TEXT    NOT NULL CHECK (length(trim(message)) > 0 AND length(message) <= 2000),
    source_page         TEXT    NOT NULL DEFAULT '',
    consent_accepted_at TEXT    NOT NULL DEFAULT '',
    consent_version     TEXT    NOT NULL DEFAULT '',
    created_at          TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
);
CREATE INDEX IF NOT EXISTS idx_feedback_entries_created ON feedback_entries (created_at);

-- 11. Настройки активного окна / режима приложения (например, control_percent)
CREATE TABLE IF NOT EXISTS app_settings (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

-- 12. Закреплённая sticky-когорта клиента (не перетекает между work и control на окне 60/90 дн.)
CREATE TABLE IF NOT EXISTS account_cohorts (
    account_id  INTEGER PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    cohort      TEXT    NOT NULL CHECK (cohort IN ('work', 'control')),
    assigned_at TEXT    NOT NULL
);

-- 13. Пользователи и роли доступа (RBAC)
CREATE TABLE IF NOT EXISTS users (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    username        TEXT    NOT NULL UNIQUE COLLATE NOCASE,
    display_name    TEXT    NOT NULL,
    role            TEXT    NOT NULL CHECK (role IN ('owner', 'senior_operator', 'operator')),
    password_hash   TEXT    NOT NULL,
    session_version INTEGER NOT NULL DEFAULT 1,
    is_active       INTEGER NOT NULL DEFAULT 1 CHECK (is_active IN (0, 1)),
    created_at      TEXT    NOT NULL,
    updated_at      TEXT    NOT NULL
);

-- 14. Неизменяемый (append-only) журнал аудита безопасности и действий (без ПДн по 152-ФЗ)
CREATE TABLE IF NOT EXISTS audit_log (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    actor_user_id INTEGER REFERENCES users(id),
    actor_name    TEXT    NOT NULL,
    actor_role    TEXT    NOT NULL DEFAULT '',
    event_type    TEXT    NOT NULL,
    account_id    INTEGER,
    details_json  TEXT    NOT NULL DEFAULT '{}',
    created_at    TEXT    NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_audit_log_created_at
    ON audit_log (created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_audit_log_event_type
    ON audit_log (event_type, created_at DESC);

CREATE TRIGGER IF NOT EXISTS trg_audit_log_no_update
    BEFORE UPDATE ON audit_log
BEGIN
    SELECT RAISE(ABORT, 'audit_log is append-only');
END;

CREATE TRIGGER IF NOT EXISTS trg_audit_log_no_delete
    BEFORE DELETE ON audit_log
BEGIN
    SELECT RAISE(ABORT, 'audit_log is append-only');
END;
