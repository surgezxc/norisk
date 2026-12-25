# Roadmap NoRisk (P2 → P3): продукт, стресс-тест, UX и безопасность

Сводный документ развития NoRisk после первых интервью `D1`–`D5`, офлайн-бэктестов (`P1a`) и первых пилотов (`P1b`).
Обязательное архитектурное ограничение для всех этапов: **один статический Go-бинарник, SQLite WAL, серверный `html/template` + локальный HTMX, 152-ФЗ, без ML-стека, SPA, PostgreSQL, Redis, брокеров очередей и Kubernetes**.

---

## Содержание
1. [Стратегический вывод и стресс-тест подписки (Топ-5 vs Топ-5 ловушек)](#1-стратегический-вывод-и-стресс-тест-подписки)
2. [Мини-RFC ядра P2: `norisk sync-billmanager` (read-only автозабор снимков)](#2-мини-rfc-ядра-p2-norisk-sync-billmanager)
3. [Бэклог 10 продуктовых и инженерных фич (P2 → P3)](#3-бэклог-10-продуктовых-и-инженерных-фич-p2--p3)
4. [5 UX-фич P2 для операторов хостинга](#4-5-ux-фич-p2-для-операторов-хостинга)
5. [Модель угроз P2 (152-ФЗ + OWASP) и порядок безопасного внедрения](#5-модель-угроз-p2-152-фз--owasp-и-порядок-безопасного-внедрения)

---

## 1. Стратегический вывод и стресс-тест подписки

### Главный вердикт
В текущем MVP NoRisk остаётся **разовым инструментом с ручным CSV-приводом**: пока оператор вручную выгружает CSV, а допущения `D3` (готовность работать в отдельном UI) и `D5` (выгрузка за ≤ 5 мин без SQL) не подтверждены, регулярная ценность подписки уязвима. При этом в режиме 5 колонок (`limited_data_mode`) скоринг вырождается в сортировку по сроку окончания и статусу, а без регулярных снимков межснимковые сигналы (`histAutoProlongOffDelta`, `histPriceDropDelta`, `histRecentChurnDelta` в `internal/domain/scoring.go`) не работают.

**Приоритет №1 для перехода к P2:** сначала валидировать `D5` и `D3` на живых хостерах, затем убрать ручной экспорт CSV из BILLmanager и донести приоритеты в рабочий канал команды — без построения «комбайна интеграций», ML и встроенной рассылки.

### Топ-5 фич, создающих регулярную ценность подписки

| # | Фича | Почему это подписка, а не разовый скрипт | Опора на код и доки |
|---|---|---|---|
| **1** | **Агент автозабора снимков из BILLmanager (read-only API / SQL внутри контура)** | Превращает NoRisk из «выгрузи CSV и посмотри» в живой ежедневный радар. Включает межснимковые сигналы `histAutoProlongOffDelta` (+12), `histPriceDropDelta` (+8), `histRecentChurnDelta` (+10) и убирает ложный `stale` (`floor = 70`). | **Частично реализовано:** API-коннектор (`internal/billmanager`, `norisk sync-billmanager`). SQL-адаптер и валидация `D5` открыты до проверки на живой установке BILLmanager 6. |
| **2** | **Односторонняя доставка приоритетов и алертов в рабочий канал (Telegram / webhook — строго без ПДн)** | Закрывает риск `D3` (`docs/spec.md`): команды не хотят держать ещё одну вкладку открытой. Клиент теряет MRR из-за `auto_prolong 1→0` — алерт приходит в день события со ссылкой и суммой риска, без ФИО, email и телефона. | **Реализовано (`internal/notify`, `norisk digest`):** `SafeDigestPayload`, Telegram + Webhook (`X-NoRisk-Signature: sha256=<hex>`). Проверка `D3` в живом пилоте `P1b` открыта. |
| **3** | **Эмпирическая калибровка весов и сигмоиды на исходах провайдера** | Сейчас `ChurnProbability` в `internal/domain/scoring.go` зашита константами (`probMidpoint = 85.0`, `probSteepness = 16.0`, `probFloor = 0.01`, `probCeiling = 0.70`). Через 60–90 дней накопления `service_events` модель калибруется под конкретного хостера. | **Открыто:** требует накопления реальных исходов `service_events` в пилотах `P1a`/`P1b` (`ScoreBins` в `internal/backtest/backtest.go`). |
| **4** | **Ежемесячный Executive-отчёт о сохранённом MRR и причинах оттока (`reason_tag` + `LostMRRMinor`) для владельца** | Подписку продлевает владелец/директор, а на малой базе (`< 1 800–3 700` resolved) статзначимый `+5 п.п.` в 30-дневном пилоте недостижим (`SmallSampleThreshold = 20` в `internal/report/report.go` предупреждает о малой выборке). Владельцу нужна сводка спасённого MRR и причин ухода. | Агрегация причин уже реализована (`loadReasonBreakdownTx` в `internal/report/report.go`). |
| **5** | **Подписанные офлайн-лицензии Ed25519 + watchdog здоровья снимков** | Если автозабор молча сломается после обновления BILLmanager, инсталляция умрёт «тихо». Watchdog следит за свежестью снимка, порогом `> 20 %` и `limited_data_mode`, а Ed25519-лицензии закрывают B2B-монетизацию без облачного сервера активации. | Архитектурно заложено в `docs/architecture.md`, сохраняет on-prem и 152-ФЗ. |

### Топ-5 «фич-ловушек», которые убьют продукт

| # | Фича-ловушка | Что именно сломает |
|---|---|---|
| **1** | **Встроенная отправка писем, обзвон, мессенджеры и мини-CRM внутри NoRisk** | Нарушает `docs/spec.md` §6; втянет в бесконечную поддержку SMTP, согласий на рассылки и дублирование amoCRM/Битрикс24 без прироста точности. |
| **2** | **Коннекторы к WHMCS, Plesk, cPanel и кастомным биллингам до ≥ 5 платящих на BILLmanager** | Превратит продукт в агентство заказных интеграций: обновления чужих API будут ломать импорт у 1 клиента и съедать всю неделю поддержки. |
| **3** | **«Чёрный ящик» ML (XGBoost / нейросети / автообучение)** | У СМБ-хостера (100–2 000 клиентов) нет выборки для градиентного бустинга; сломает объяснимость `RiskFactor` и потребует Python-сайдкара (убьёт один Go-бинарник по `ADR-001`). |
| **4** | **Облачный мультитенантный SaaS с хранением клиентских баз у вендора** | Уничтожит главное преимущество (152-ФЗ, on-prem), принесёт статус обработчика ПДн, аудит ИБ, риски утечки и сломает SQLite WAL (один писатель). |
| **5** | **Конструктор правил / визуальный редактор скоринга / переезд на React-SPA** | Удвоит стек вопреки `ADR-002`, при этом на пилоте не хватает не ползунка `0.42 → 0.44`, а автопритока полных снимков; ручная подкрутка весов без калибровки ломает `lift`. |

### Критические находки стресс-теста кода (обязательный ремонт в P2)
1. **В `limited_data_mode` (`internal/domain/scoring.go`) подписка не окупается:** при отсутствии `balance_minor` и `auto_prolong` режим годится для бесплатного `norisk backtest` и демо, но для платной подписки обязательны полные поля (`limited_data_mode = 0` через автосинк BILLmanager).
2. **Ручной CSV-цикл ломает межснимковую динамику:** при паузах 3–5 дней в выгрузке услуги массово попадают в `stale_status` (`floor = 70`). Нужен автосинк + явный контроль свежести снимка.
3. **Некалиброванная сигмоида `ChurnProbability`:** в UI и отчётах необходимо явно маркировать `expected_loss_minor` как ориентировочную эвристику до накопления ≥ 200 реальных `service_events` и калибровки по корзинам.
4. **Обещание статзначимости в 30-дневном пилоте:** в КП и `/report` разводить KPI — за 30 дней проверять экономию времени, `revenue_lift` на `backtest`, спасённый MRR и причины `reason_tag`, а A/B-эффект считать накопительно за 3–6 месяцев.

---

## 2. Мини-RFC ядра P2: `norisk sync-billmanager`

### Цель
Убрать ручную выгрузку CSV (`D5`) и обеспечить ежедневный приток полных данных (`balance_minor`, `auto_prolong`, `created_at`, `payment_term`, `status`, `price_minor`, `expires_at`) в существующий транзакционный `ingest`-конвейер **внутри контура заказчика (152-ФЗ)**, включив межснимковые сигналы и выключив `limited_data_mode`.

### Границы (что НЕ делаем)
- Строго **read-only** доступ к BILLmanager (ничего не пишем обратно).
- ПДн не выходят за пределы сети/хоста заказчика; временные CSV с ПДн на диск не пишутся (`ParsedSnapshot` собирается в RAM).
- Без поддержки других биллингов, без внешнего планировщика (Redis/Celery/K8s) и без веб-конструктора маппинга полей.

### Контракт команды и подключения
- **CLI:**
  ```text
  norisk sync-billmanager [--config=/etc/norisk/norisk.env] [--dry-run] [--as-of=RFC3339]
  ```
  Плюс встроенный опциональный тикер (`NORISK_BILLMGR_SYNC_INTERVAL`) или системный `cron` / `systemd timer` и кнопка «Синхронизировать сейчас» в `/import`.
- **Режим подключения (`SourceFetcher`):**
  - **Вариант A (предпочтительный):** read-only пользователь MySQL/MariaDB BILLmanager (1 фиксированный SELECT с JOIN таблиц клиентов и услуг — полные поля без нагрузки на HTTP API). *(Требует 1 часа проверки схемы и прав на живой установке BILLmanager 6 до старта реализации.)*
  - **Вариант B (fallback):** read-only токен BILLmanager XML/JSON API (`func=item` / `func=account` с постраничной выборкой, строгим allowlist функций и проверкой полноты пагинации до входа в транзакцию).
- **Конфигурация (только `.env` / секрет-файл `0600`, не в БД и не в логах):**
  - `NORISK_BILLMANAGER_MODE=sql|api`
  - `NORISK_BILLMANAGER_DSN` (read-only DSN) **или** `NORISK_BILLMANAGER_URL` + `NORISK_BILLMANAGER_TOKEN`
  - `NORISK_SYNC_TIMEOUT_SEC=60`
- **Запись в БД и предохранители:**
  - Запись в `score_runs` с `source = 'billmanager'` (значение уже предусмотрено в `docs/schema.sql`).
  - Сохраняется предохранитель пропажи `> 20 %` активных услуг (`status = 'awaiting_confirm'`, **без** автоподтверждения из cron!).
  - В демо-режиме (`NORISK_DEMO=1`) команда и кнопка синка жёстко заблокированы.
  - Клиенты из `erased_external_ids` (`POST /customers/{id}/erase`) не восстанавливаются при повторном автосинке.
  - При `awaiting_confirm` или ошибке соединения — ненулевой exit code и запись технической причины без ПДн/DSN/токена в `score_runs.note`.

### Критерии приёмки
1. `norisk sync-billmanager --dry-run` на установке BILLmanager 6 выдаёт счётчики без изменения `norisk.db` и с `limited_data_mode = 0` (≥ 95 % активных услуг с `balance_minor` и `auto_prolong`).
2. Повторный запуск на тех же данных идемпотентен (без дублей `service_events` и поломки `account_cohorts`).
3. При искусственном обрезании `> 20 %` услуг: `score_runs.status = 'awaiting_confirm'`, `churned` не пишутся, exit code ≠ 0.
4. После `POST /customers/{id}/erase` очередной `sync-billmanager` не воскрешает ПДн клиента.
5. На 10 000 клиентов полный цикл `fetch + score + diff + SQLite WAL write` выполняется `< 10` секунд.

---

## 3. Бэклог 10 продуктовых и инженерных фич (P2 → P3)

### Статус реализации инженерного бэклога и открытые гипотезы

- **Реализовано в коде (Волны 1–3):**
  - `norisk anonymize` v2 (`internal/anonymize`, `cmd/norisk`): HMAC-SHA256, `--clients`, `--date-mode`, `--quantize-step`, `--k-min`, `--strict-k`, `--db-salt-check`;
  - `norisk sync-billmanager` API-коннектор (`internal/billmanager`, `cmd/norisk`): read-only `account` + `item`, HTTPS, запрет редиректов и SSRF-проверка `net.Dialer.Control`;
  - изолированные per-session демо-песочницы (`internal/web/sandbox.go`, `SandboxManager`): LRU-пул, TTL, read-only fallback, `NORISK_DEMO_DESTRUCTIVE_COOLDOWN=60s`;
  - `norisk digest` без ПДн (`internal/notify`, `cmd/norisk`): Telegram + Webhook с `X-NoRisk-Signature: sha256=<hex>`;
  - RBAC (`owner` / `senior_operator` / `operator`) и append-only `audit_log` (`internal/storage/auth_audit.go`, `internal/web/handlers_admin.go`, `norisk users`, `/admin/users`, `/admin/audit`);
  - горячие зашифрованные бэкапы `VACUUM INTO` + AES-256-GCM + replay tombstones 152-ФЗ (`internal/backup`, `norisk backup`, `norisk restore`).
- **Остаётся открытым (требует живых провайдеров или следующих итераций):**
  - интервью `D1`–`D5` и первые реальные бэктесты/пилоты `P1a` / `P1b`;
  - SQL-адаптер BILLmanager 6 (после проверки схемы таблиц и прав на живой установке);
  - эмпирическая калибровка вероятности (`ChurnProbability` после накопления реальных `service_events`);
  - мультиоператорская блокировка карточек (`customer_locks`);
  - фичи `P3` (`#7`–`#10`: кривые удержания 30/60/90d, Snooze, сегментация B2B/юрлица vs B2C, детектор всплесков по тарифам) и UX-фичи §4.

| # | Фича | Этап | Сложность | Статус | Главный фокус |
|---|---|---|---|---|---|
| 1 | CLI `norisk anonymize` | P2 | `S` (1–2 дн.) | **Готово** (`internal/anonymize`, `norisk anonymize`) | Снятие блокера 152-ФЗ на входе в `norisk backtest` (`P1a`) |
| 2 | Read-only экспортер BILLmanager 6 (`norisk sync-billmanager`) | P2 | `M` (3–5 дн.) | **Частично** (API-режим в `internal/billmanager`; SQL — после проверки живого BILLmanager 6) | Ежедневный автоимпорт без ручного CSV (`source='billmanager'`) |
| 3 | Эмпирическая калибровка риска по `norisk backtest` | P2 | `M` (2–3 дн.) | **Открыто** (нужны реальные `service_events` от провайдеров) | Устранение перекоса вероятности/MRR в корзине `70–84` |
| 4 | Изолированная per-session демо-песочница | P2 | `M`–`L` (3–4 дн.) | **Готово** (`internal/web/sandbox.go`) | Трафик-спайки Product Radar/Хабр без коллизий общей БД |
| 5 | Дайджест в Telegram/Webhook строго без ПДн | P2 | `S` (1–2 дн.) | **Готово** (`internal/notify`, `norisk digest`) | Ежедневная доставка алертов и приоритетов в рабочий канал |
| 6 | Мультиоператорская блокировка карточек | P2–P3 | `S`–`M` (2 дн.) | **Открыто** | Исключение дублей контакта при работе 2–5 операторов |
| 7 | Кривые удержания 30/60/90d в `/report` | P3 | `M` (3 дн.) | **Открыто** | Доказательство долгосрочного LTV-эффекта для продления подписки |
| 8 | Контроль повторного касания (Snooze + авто-возврат) | P2–P3 | `S`–`M` (2 дн.) | **Открыто** | Дожим «обещавших оплатить» (`will_renew` / `accounting_delay`) |
| 9 | Сегментация B2B (юрлица/ЭДО) vs B2C | P3 | `S`–`M` (2–3 дн.) | **Открыто** | Снижение ложных срабатываний на счетах ООО/ИП |
| 10 | Детектор всплесков оттока по тарифам и причинам | P3 | `M` (2–3 дн.) | **Открыто** | Управленческая аналитика `plan_name × reason_tag` для владельца |

### Ключевые технические детали фич 1–10

1. **CLI `norisk anonymize` (`internal/anonymize`, `internal/domain`, 0 таблиц SQLite):** потоково переиспользует `ParseCSV`/`ParseSplitCSV`, детерминированно хеширует `account_id` и `service_id` через `HMAC-SHA256` с отдельной солью `--salt-file` / `NORISK_ANONYMIZE_SALT`, вырезает `display_name`/`email`/`phone`, поддерживает маскирование `plan_name`, обобщение дат/сумм и k-анонимизацию (`k ≥ 5`), а также пост-проверку на случайные email/телефоны.
2. **Read-only экспортер BILLmanager 6 (`internal/billmanager`, `internal/ingest`, `score_runs`):** описан в [мини-RFC выше](#2-мини-rfc-ядра-p2-norisk-sync-billmanager).
3. **Эмпирическая калибровка риска (`internal/domain/scoring.go`, `internal/backtest/backtest.go`, `app_settings`):** раздельная базовая вероятность для `active` vs `suspended/stale` + детерминированный одномерный калибратор (Pool Adjacent Violators / кусочно-линейная калибровка по `ScoreBins` со сглаживанием Лапласа к априорной сигмоиде, сохранение профиля в `app_settings`, отчёт ECE / Brier score в `norisk backtest --calibrate`, блокировка калибровки при `< 50` исходов).
4. **Изолированная per-session демо-песочница (`internal/web`, `internal/storage`):** вынос `product_events` и `feedback_entries` в `meta.db`, генерация двух read-only шаблонов (`ab_70_30.db`, `all_work.db`), клонирование БД только после `POST /demo/start` в рамках жёсткого LRU-пула и лимитов RAM/диска (см. модель угроз §5.3).
5. **Дайджест в Telegram/Mattermost без ПДн (`internal/notify`, `app_meta`):** утренний/пост-импортный дайджест со структурой `SafeDigestPayload` (счётчики `work`/`vip_work`, суммарный `expected_loss_minor`, топ-N по внутреннему суррогатному ID `#412` со ссылкой, алерты `awaiting_confirm` и сбоев синка). Физически не содержит `display_name`, `email`, `phone`, `plan_name`, `note`, `external_id`.
6. **Мультиоператорская блокировка карточек (`customer_locks`, миграция SQLite):** soft-lock на 5–10 минут на пару `(operator_id, session_id)`, HTMX heartbeat раз в 60 с (`POST /customers/{id}/lock/renew`), пропуск занятых карточек в `findNextPendingAccountIDTx`, ручной перехват, снятие при `RecordAction` / `POST /logout`.
7. **Кривые удержания 30/60/90d (`internal/report`, `web/templates/report.html`):** выживаемость `work` vs `control` по `account_cohorts` на горизонтах `D+30`, `D+60`, `D+90` строго по созревшим когортам (`window_start_at + H <= latest_as_of`), серверный inline-SVG график в `html/template` под строгий CSP, с показом `n` и `LowSampleWarning` при `n < 20`.
8. **Контроль повторного касания / Snooze (`account_followups`):** опциональная дата `followup_at` при `contacted` (пресеты «+2 дня / +5 дней / к дате»). Автозакрытие при `renewed`; если к дате не продлён и риск `≥ 70` — возврат в `pending` с меткой «Просрочено обещание оплаты» без создания нового `WorkAssignment` и без искажения ITT в `/report`.
9. **Сегментация B2B vs B2C (`accounts.payer_type`):** опциональные колонки `payer_type` и `has_open_invoice` + развитие `isLegalEntityName` из `internal/domain/draft.go` (в памяти, без записи ИНН в БД), смягчение первых 3–5 раб. дней `stale_status` для B2B, отдельные ЭДО-черновики и срез в `/queue` и `/report`.
10. **Детектор всплесков оттока по тарифам/причинам (`services.service_group`, `internal/report`):** сравнение 30d `churn_rate` тарифа против его 60–90d базы (при `resolved ≥ 10`), матрица `plan_name × reason_tag`, блок «Горячие тарифы» в `/report` и предупреждающий бейдж в карточке `/customers/{id}`.

---

## 4. 5 UX-фич P2 для операторов хостинга

1. **Горячие клавиши в `/queue` (`j/k/c/s/o`) + компактная подсказка `?`** — навигация по строкам без мыши (`j`/`k`), открытие карточки (`o` / `Enter`), быстрая отметка контакта/пропуска (`c`/`s`) с мягким `toast` и отменой (Undo) на 5 секунд. Ускоряет разбор смены при 50+ клиентах в очереди. *(Для `control` действия `c`/`s` жёстко заблокированы на UI и на сервере.)*
2. **Таймлайн изменений клиента в `/customers/{id}`** — единая хронологическая лента между снимками: изменение `balance`, `auto_renew`, статуса услуги (`active → suspended`), динамика `risk_score` и отметки операторов с тегом причины и временем. Даёт контекст до звонка за 3 секунды.
3. **Чистые inline-SVG графики калибровки в `/report`** — без внешних JS-библиотек и под строгий CSP: (а) доля реального оттока по диапазонам `risk_score` и (б) сравнение продлений `work` vs `control` с доверительным интервалом и явным маркером при `n < 20`.
4. **Предпросмотр маппинга колонок CSV до импорта в `/import`** — при выборе файла показ первых строк и таблицы сопоставления «Колонка из BILLmanager/CSV → поле NoRisk» с подсветкой пропусков обязательных полей и единиц (`₽` vs копейки). Снижает страх сломать базу кривой выгрузкой.
5. **Интерактивный симулятор порога `min_loss` в `/queue` и `/report`** — ползунок и быстрые пресеты (`0 ₽`, `500 ₽`, `1 000 ₽`, `5 000 ₽`) с живым пересчётом через HTMX: сколько клиентов останется в работе, какая доля ожидаемых потерь покрывается и ориентировочное время смены.

---

## 5. Модель угроз P2 (152-ФЗ + OWASP) и порядок безопасного внедрения

Проанализировано относительно текущего контура (`internal/web/middleware.go`, `internal/ingest/pending.go`, `internal/cohort/service.go`, `internal/storage/db.go`, `Dockerfile`, `amvera.yaml`, `SECURITY.md`, `docs/deploy.md`).

### 5.1. BILLmanager 6 read-only коннектор
- **Секреты (A02/A05):** хранить DSN/API-токен строго в ENV или секрет-файле с правами `0600` (не в SQLite, не в бэкапах, не в git); не передавать токен в URL query — только `POST` body / header.
- **Минимальные права (A01):** отдельная read-only учётная запись BILLmanager без прав записи, `su` и экспорта тикетов/паспортов.
- **SSRF (A10):** `NORISK_BILLING_API_URL` / `NORISK_BILLMANAGER_URL` задавать только через server-side ENV; при проверке URL — allowlist `https`, проверка резолва DNS (`net.Dialer.Control`) против loopback/link-local/RFC1918/IPv6-ULA, запрет авто-редиректов.
- **DoS/OOM и логи (A09, 152-ФЗ):** `http.Client{Timeout: 30s}`, `io.LimitReader` (≤ 20 MiB), `importSem`, запрет автоподтверждения дропа `> 20 %` в cron; в `slog` писать только `sync_id`, статус, счётчик и код ошибки без тела ответа и токенов.

### 5.2. CLI `norisk anonymize`
- **Повторная идентификация:** обобщение дат (персональный offset или округление до недели/месяца), квантование `price_minor` и `balance_minor`, объединение редких тарифов (`k < 5` / `k < 10`) в `other_plan`, принудительный k-анонимитет (`k ≥ 5`).
- **Защита ID:** `HMAC-SHA256` с отдельной экспортной солью `≥ 32` байт (не совпадает с `pii_hash_salt` в `app_meta`), локальное хранение соли `0600` / `NORISK_ANONYMIZE_SALT` с ротацией.
- **Свободный текст и формулы:** жёсткий allowlist выходных колонок, удаление `display_name`/`email`/`phone`/`note`, прогон через `sanitizeCSVFormulaCell`, предупреждение при `total_accounts < 50`.

### 5.3. Изолированная per-visitor демо-песочница на `512 MB RAM`
- **Защита от OOM:** только file-backed SQLite в выделенной директории (не `:memory:`), LRU-пул максимум **8–12 открытых `*sql.DB`**, сниженные PRAGMA (`cache_size = -512`, `mmap_size = 0`).
- **Защита диска и inode:** клонирование строго после явного `POST /demo/start` с CSRF и rate-limit по IP (`NORISK_TRUSTED_PROXIES`), потолок `max_sandboxes = 30–50`, TTL `15–20` мин, чистка `.db`/`.db-wal`/`.db-shm` каждые 60 с.
- **Read-only fallback при спайках:** при достижении лимита песочниц или ~75–80 % RAM отдавать общий эталонный снимок в режиме просмотра без создания файлов и с `429 Retry-After` на мутации.
- **Изоляция (IDOR / Path Traversal):** `sandbox_id` только из `crypto/rand` (≥ 128 бит) в server-side сессии (`HttpOnly`, `SameSite=Lax`, `Secure`), никогда из URL/query; проверка `^[a-f0-9]{32}$` и базового каталога; сохранение запрета `POST /import` → `403 Forbidden` до чтения тела.

### 5.4. Мультиоператорский RBAC и append-only аудит-лог
- **Серверный RBAC (A01):** разделение единого `NORISK_ADMIN_PASSWORD` на 3 роли (проверка в middleware и сервисном слое):
  - `owner` — пользователи/роли, настройки, `control_percent`, `erase`, подтверждение `> 20 %`, бэкапы, аудит-лог;
  - `senior_operator` — импорт CSV, подтверждение `> 20 %`, отчёт и очередь, действия по `work`;
  - `operator` — просмотр очереди/карточки и действия только по `work` (запрещены `/import`, `erase`, `control_percent`, `confirm_drop=true`, полный экспорт).
- **Учётные данные (A07):** индивидуальные аккаунты, Argon2id (или bcrypt), отмена активных сессий через `session_version` при смене пароля/роли, rate-limit по `(IP, username)`.
- **Append-only `audit_log` (A09, 152-ФЗ):** таблица с SQLite-триггерами `BEFORE UPDATE` и `BEFORE DELETE` (`RAISE(ABORT, ...)`), только внутренний `account_id`, тип события и `actor_user_id` — без ПДн и заметок, чтобы не нарушать `erase`.

### 5.5. Постоянный том `/data/norisk.db`, горячие бэкапы и защита от «воскрешения» ПДн
- **Права тома (A05):** запрет `USER root` и `0777`; владелец `10001:10001`, `/data` — `0750`, файлы БД — `0640`/`0600`; fail-fast при ошибке write-probe на старте без отката в `/tmp`.
- **Консистентные горячие бэкапы:** встроенная в Go-бинарник команда через SQLite `VACUUM INTO ?` (создаёт консистентный единый файл при работающем WAL без `sqlite3` CLI и без `cp`).
- **Шифрование и ротация (152-ФЗ ст. 19):** шифрование каждого дампа (`age` / `AES-256-GCM`) до выноса с тома, отдельный ключ, TLS-передача, ограниченная ротация (например, 14–30 дней), регулярная проверка `PRAGMA integrity_check`.
- **Предотвращение «воскрешения» после restore:** вести зашифрованный реестр tombstones `erased_external_ids` вне основного бэкапа; в runbook восстановления обязателен шаг повторного применения всех tombstones (`EraseAccount` + `VACUUM` / `wal_checkpoint(TRUNCATE)`) **до открытия HTTP-доступа**.

### Порядок внедрения контуров безопасности и фич P2
1. **Готово (`internal/backup`, `internal/storage/auth_audit.go`, `internal/web/handlers_admin.go`):** горячий бэкап `VACUUM INTO` + шифрование AES-256-GCM + replay `erased_external_ids` при `norisk restore` (§5.5) и индивидуальные аккаунты с RBAC (`owner` / `senior_operator` / `operator`) + append-only `audit_log` (§5.4).
2. **Готово (`internal/web/sandbox.go`, `internal/anonymize`, `internal/notify`):** изолированные per-session песочницы с LRU-пулом и read-only fallback (§5.3), `norisk anonymize` v2 (§5.2) и дайджест без ПДн (`norisk digest`).
3. **Готово частично (`internal/billmanager`):** API-режим `norisk sync-billmanager` с SSRF/TLS-защитой (§2, §5.1); **открыто** до живых провайдеров — SQL-адаптер BILLmanager 6, валидация `D1`–`D5` / пилоты `P1a`/`P1b`, калибровка корзины `70–84`, `customer_locks` и Executive-отчёт / Ed25519 / watchdog.
