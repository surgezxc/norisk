# План тестов — NoRisk

## 1. Главный сценарий (P1 из spec.md) по шагам
1. Оператор входит в систему (пароль `NORISK_ADMIN_PASSWORD` + `operator_name`) и загружает валидную CSV-выгрузку клиентов и услуг из биллинга (UTF-8 или Windows-1251).
2. Система в одной транзакции рассчитывает оценку риска услуг (скоринг v2: `0..100`, с полом `70` для `suspended` и `stale`), риск клиента `min(100, max + 4 * max(0, at_risk_count - 1))`, ожидаемые потери MRR с сигмоидой вероятности, текстовую причину риска и черновики обращения; детерминированно распределяет клиентов высокого риска (`>= 70`, выше единого порога `NORISK_MIN_LOSS_RUB`) по корзинам `loss_bucket` в хэш-порядке **`SHA256(split_salt + ":" + external_id) ASC`** (с учётом sticky-когорт `account_cohorts`) в `work` и `control` (70/30) и выводит VIP (`>= NORISK_VIP_LOSS_RUB`) в `vip_work` (секция «VIP-клиенты»).
3. Оператор открывает рабочую очередь (`work` + `vip_work`, сортировка по убыванию ожидаемых потерь), при необходимости использует поиск `q`, фильтры `signal` и быстрый пропуск клиента прямо из очереди (`skipped` с OOB-обновлением), открывает карточку клиента, копирует черновик (с fallback на HTTP), при желании выбирает тег причины `reason_tag` и заметку, в один клик фиксирует статус `contacted` (либо «Отметить и к следующему →», с возможностью отмены `undone`) и переходит к «Следующему в очереди».
4. Через период оператор загружает следующую CSV-выгрузку — система в одной транзакции проверяет предохранитель (> 20 % пропавших активных услуг при `>= 5` активных в базе → `409` + in-memory `pending_token`), закрывает истёкшие окна (`window_end_at < as_of` → `is_active = 0`), сравнивает снимки (1-к-1 детектор замены/апгрейда MRR, `renewed` строго для `active`) и фиксирует исходы `renewed` / `churned` (`detected_at = as_of`, маппинг `undone → none`).
5. Оператор открывает отчёт за период (`window=30|60|90`, единый фильтр `min_loss`) и видит раздельно по всей рабочей группе (`work` ITT) и контрольной группе (`control`): `renewed / resolved`, `renewed / assigned_total`, сумму продлений, категорию `mixed`, отдельно просроченные `suspended`, разбивку внутри `work` (`contacted`/`skipped`/`none`), секцию «VIP-клиенты», таблицу «Причины обращений и потерь» (с фактическим потерянным MRR) и предупреждение при `< 20` клиентов с исходами в группе.

Готово, когда: по двум загруженным CSV-снимкам клиент А (`acc_101`, `work`, `contacted`, дата окончания сдвинулась вперёд) получил исход `renewed`, клиент Б (`acc_102`, `control`, услуга удалена) получил исход `churned`, клиент В (`acc_105`, `work`, `skipped`, 1 услуга продлена + 1 отменена) получил `mixed`, все цифры совпали с `docs/fixtures/expected.json`, и выведено предупреждение о малой выборке (`< 20` в группе).

## 2. Что будет стоить дорого, если сломается
- **Искажение A/B-разделения и утечка между группами** (клиент перескакивает между `work` и `control` внутри окна, `control` можно отработать через POST, или VIP попадает в контроль) — провайдер не сможет доказать эффект удержания на пилоте.
- **Ложные массовые «уходы» при битой/неполной выгрузке** (не сработал предохранитель > 20 % пропавших услуг) — испортит отчёт и историю снимков.
- **Утечка ПДн по 152-ФЗ** (сырые `email`/ФИО в ответах `422`/логах, временные CSV на диске, внешние CSV в демо-режиме, неполное обезличивание `/erase`).
- **Ошибки расчёта ожидаемых потерь в рублях и оценки риска** (отрицательный баланс раздувает потери из-за отсутствия clamp на `mitigation`, `0` вместо `no_score` или `NULL`, поломка `CP1251` / `\u00A0`).
- **Повреждение базы при загрузке битого CSV** (частичная запись вместо отклонения снимка целиком).
- **Неверный подсчёт отчёта** (двойной учёт клиента при `mixed`, попадание `unassigned`, игнорирование `undone → none`, искажение агрегатов после `/erase`).

## 3. Тесты по уровням

### E2E (обязательно Playwright)
- **Playwright E2E (`specs/norisk-mvp.plan.md` + расширение v2 `specs/norisk-v2-audit-improvements.plan.md`)** против живого Go-сервера / Docker-контейнера:
  - вход через `/login` с паролем и `operator_name`, неавторизованный редирект, выход (`tests/auth/*`);
  - загрузка Снимка 1 (`snapshot_1.csv` / демо-режим) → проверка сводки, очереди `work` (и режима 100/0 без контроля), вкладки `control` (read-only) и `no_score` (`tests/p1-core/*`, `tests/demo/*`);
  - быстрый `skipped` в очереди с OOB-обновлением, поиск `q` и быстрые фильтры `signal`, безопасный экспорт `GET /queue/export.csv` (UTF-8 BOM + защита от CSV Formula Injection), переход в карточку клиента, копирование черновика + фиксация `contacted`, отмена `undone`, «Отметить и к следующему →»;
  - загрузка Снимка 2 (`snapshot_2.csv` / `POST /demo/advance` в демо) → проверка `/report` (`work` vs `control`, `renewed/resolved`, `renewed/assigned_total`, `mixed`, жёлтый баннер `< 20`, таблица «Причины обращений и потерь»);
  - проверка `409`-баннера предохранителя > 20 % (свап HTMX через `<meta name="htmx-config">`, подтверждение через `pending_token`), `409` out-of-order и `422`-ошибок валидации без ПДн (`tests/guardrails/*`);
  - обезличивание клиента через `/customers/{id}/erase` (`confirm=УДАЛИТЬ`) и проверка, что клиент исчез из очереди и `phone` стёрт, а агрегаты отчёта сохранились;
  - XSS-регрессия в браузере (`tests/guardrails/xss-injection-escaped-in-browser.spec.ts`), CSP/гигиена консоли (`0` ошибок, `0` внешних запросов), сортировка/скролл и адаптивная вёрстка `390px`/`1440px` (`tests/quality/*`);
  - план v2-сценариев (`specs/norisk-v2-audit-improvements.plan.md`): раздельный импорт BILLmanager 6 (`services.csv + clients.csv` с промежуточными статусами и годовым MRR), режим «Только сроки и статусы», поиск с «ё», OOB-пропуск, экспорт CSV, `DraftShort`/`DraftEmail` и `reason_tag`, лояльность `-10`, SEO/GEO (`/llms.txt`, `/sitemap.xml`, `canonical`, JSON-LD без нарушений CSP).

### Security-тесты (`internal/web`, гейты G0 и G2)
1. **Доступ без сессии (`401` / редирект):** `POST /import`, `POST /customers/{id}/actions`, `POST /customers/{id}/erase` и `HX-Request: true` без cookie сессии возвращают `401 Unauthorized`; браузерный `GET /queue` редиректит `303 → /login`.
2. **CSRF-защита (`403`):** любой `POST` с валидной сессией, но без `_csrf` / `X-CSRF-Token`, с неверным токеном или с чужим `Origin` возвращает `403 Forbidden`.
3. **Изоляция `control` (`409`):** `POST /customers/{id}/actions` для клиента в `control` (или без активного `WorkAssignment`, или уже обезличенного) возвращает `409 Conflict` и не пишет в `action_logs`.
4. **Защита от утечки ПДн (152-ФЗ):** при загрузке `docs/fixtures/snapshot_invalid.csv` ни тело ответа `422`, ни захваченный буфер серверных логов не содержат `secret-pii@example.test` и `other-pii@example.test`.
5. **Обезличивание `/erase` (152-ФЗ):** `POST /customers/{id}/erase` с `confirm=УДАЛИТЬ` заменяет `external_id` на `erased:<hex>`, обнуляет `display_name = NULL`, `email = NULL`, `phone = NULL`, `action_logs.note = NULL`, удаляет `account_cohorts`, выставляет `erased_at` и `work_assignments.is_active = 0`, пишет salted SHA-256 tombstone в `erased_external_ids`, очищает `PendingStore.PurgeExternalID` в RAM, скрывает клиента из `/queue` и `/customers/{id}` (`404`), но сохраняет его обезличенные события `service_events` в `/report`.
6. **Защита демо-режима (`NORISK_DEMO_MODE=true`):** `POST /import` с произвольным CSV возвращает `403 Forbidden` (защита от заливки реальных ПДн на публичный стенд); при `NORISK_DEMO_MODE=false` маршруты `POST /demo/load` и `POST /demo/reset` возвращают `403 Forbidden`.

### Интеграционные тесты (`internal/ingest`, `internal/cohort`, `internal/report`, `go test -race ./...`)
1. **Эталонные фикстуры `G1`–`G6` (`docs/fixtures/expected.json`):**
   - атомарный импорт `snapshot_1.csv` (`as_of=2026-12-01`) и проверка `accounts_total`, `scored_count`, `no_score_count`, всех оценок, потерь, корзин `loss_bucket`, детерминированного сплита (`acc_101 → work`, `acc_102 → control`, `acc_105 → work`);
   - битый CSV `snapshot_invalid.csv` отклоняется целиком (`rejected`) без изменений БД;
   - повторная загрузка внутри 30 дней не размораживает и не меняет `cohort`;
   - импорт `snapshot_2.csv` (`as_of=2026-12-08`): проверка `expected_events` (`detected_at = as_of`) и всех цифр `report_30d`;
   - предохранитель `G6` (`snapshot_drop_base.csv` → `snapshot_drop_30pct.csv`): статус `awaiting_confirm`, `0` новых `churned`, затем успешное подтверждение с `pending_token` и отклонение чужого/протухшего токена.
2. **Расширенные интеграционные кейсы:**
   - **Цепочка `contacted → undone → renewed`:** после отмены действия (`undone`) и последующего продления в `service_events` фиксируется `contact_status = 'none'`, а не `'contacted'`;
   - **Закрытие истёкших окон (`window_end_at < as_of`):** при загрузке снимка после окончания 30-дневного окна старый `WorkAssignment` закрывается (`is_active = 0`), после чего клиент при `score >= 70` может получить новое назначение;
   - **Единый порог `min_loss` и исключение `unassigned`:** клиенты ниже `NORISK_MIN_LOSS_RUB` не назначаются; события с `cohort = 'unassigned'` исключаются из отчёта; фильтр `min_loss` в `/report` одинаково применяется к `work`, `control` и `vip_work`;
   - **Просроченные `suspended` и обе доли продлений в отчёте:** клиент в `work`/`control` с услугой `suspended` и `expires_at < latest_as_of` без события `renewed`/`churned` попадает в `assigned_total` и в отдельный счётчик просроченных `suspended`, снижая `renewed / assigned_total` при неизменном `renewed / resolved`;
   - **Порог предохранителя `< 5` активных услуг:** если в базе было 4 активные услуги и 2 пропали (50 %), предохранитель не блокирует импорт (срабатывает строго при `>= 5` активных услугах).

### Юнит-тесты (`internal/domain`, `go test -race ./...`)
1. **Парсер и валидатор CSV:**
   - UTF-8 (с BOM и без BOM) **и `Windows-1251` (`CP1251`)** с кириллическими заголовками/значениями;
   - очистка обычных и **неразрывных пробелов `\u00A0`** в `price` и `balance`, десятичные `.` и `,`, точная арифметика в целых копейках без `float`;
   - разделение `NULL` vs `0` для `balance`, `auto_prolong`, `created_at`;
   - отклонение дубликатов `service_id`, конфликтов полей одного `account_id`, отрицательной `price`, битых дат и неизвестных статусов без утечки сырых значений ПДн.
2. **Скоринг, потери и черновик:**
   - эталонные кейсы `G1`–`G5`, граница `score = 70` vs `69`, пол `suspended = 70` (включая просроченные `expires_at < as_of`), `no_score` при отсутствии `active`/`suspended` услуг;
   - **отрицательный баланс (`balance_minor < 0`):** `balance_coverage` даёт `+20`, а `mitigation = clamp((balance/price)*0.5, 0.0, 0.5) = 0.0` (потери не превышают `price_minor * P(service_score)`);
   - генератор черновика: подстановка `display_name`/`plan_name` и fallback на `account.external_id`/`service.external_id` при их отсутствии.
3. **Детерминированный сплит и VIP-граница:**
   - обход в хэш-порядке `SHA256(split_salt + ":" + external_id) ASC`, формула `work_count * (100 - split_pct) <= control_count * split_pct` для `70/30`, `50/50`, `100/0` (`NORISK_CONTROL_PERCENT = 0`), сохранение sticky-когорт (`account_cohorts`);
   - граница VIP строго `>=` (`expected_loss_minor == NORISK_VIP_LOSS_RUB * 100` → `vip_work`, на 1 копейку меньше → `work`/`control`).

## 4. Откуда берутся ожидаемые значения
- `docs/spec.md` (требования `FR-001`–`FR-006`, 152-ФЗ, сценарий приёмки), `docs/csv-contract.md` (формулы и правила), `docs/adr/003-rules-snapshot-diff-and-cohort-freeze.md`.
- Канонические эталоны в `docs/fixtures/expected.json` и фикстурные CSV (`snapshot_1.csv`, `snapshot_2.csv`, `snapshot_drop_base.csv`, `snapshot_drop_30pct.csv`, `snapshot_invalid.csv`), посчитанные вручную независимо от кода.

## 5. Что сейчас НЕ тестируем и почему
- Нагрузочное тестирование под десятками одновременно пишущих операторов — в P1 работают 1–5 операторов локально, профиль SQLite WAL покрывает этот масштаб.
- Автоинтеграции с BILLmanager / CRM / отправку писем — вынесены за границы MVP (P2, раздел 6 `docs/spec.md`).
- Калибровку весов скоринга на реальной истории (`lift >= 1.5x`) — выполняется аналитически через `norisk backtest` в Фазе 4 (Pre-Pilot) на исторических выгрузках провайдера, а не автотестом веб-MVP.
