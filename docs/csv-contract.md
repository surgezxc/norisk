# Контракт CSV / BILLmanager и эталонные кейсы: NoRisk

> Документ задаёт единый формат входа для пакетов `internal/ingest`, `internal/domain`, `internal/cohort` и команды ИИ-агентов. Все расчёты в эталонных кейсах ниже обязательны для юнит- и интеграционных тестов (`go test ./...`).

---

## 1. Формат файла CSV

- **Кодировка:** `UTF-8` (с BOM или без BOM) или **`Windows-1251` (`CP1251`)** — автодетект с fallback на `Windows-1251` при невалидном UTF-8 (для экспортов Excel и BILLmanager в РФ).
- **Разделитель:** автоопределение по первой строке (`,` или `;`).
- **Лимиты:** максимум `20 МБ` и `100 000` непустых строк данных.
- **Структура:** одна строка = одна услуга клиента (поля клиента повторяются в строках его услуг). Пустые строки игнорируются.
- **Обязательность привязки:** если у одного `account_id` в разных строках файла различаются `email`, `display_name` или `balance` — файл отклоняется целиком.
- **Безопасность (152-ФЗ):** сообщения об ошибках и логи **никогда не возвращают сырое значение поля** (чтобы в лог не попали `email` или ФИО) — только `{row, field, code, message}`.

---

## 2. Словарь колонок (RU / EN / BILLmanager)

Поиск заголовков нечувствителен к регистру, пробелам и `_`/`-`.

| Каноническое поле | Обязательно? | Синонимы в заголовке (в т.ч. экспорт BILLmanager) | Тип и правила разбора |
|---|---|---|---|
| `account_id` | **Да** | `account_id`, `client_id`, `user_id`, `id_клиента`, `код_клиента`, `клиент_id` | Непустая строка (до 128 симв.) → `accounts.external_id` |
| `service_id` | **Да** | `service_id`, `item_id`, `id_услуги`, `код_услуги`, `услуга_id` | Непустая строка (до 128 симв.), уникальна в файле → `services.external_id` |
| `price` | **Да** | `price`, `cost`, `amount`, `цена`, `стоимость`, `сумма` | Десятичное число `>= 0` (`.` или `,`; обычные пробелы и неразрывные пробелы `\u00A0` очищаются); перевод в целые копейки (`price_minor`) строго через точную десятичную арифметику, без `float`. По умолчанию единицы — рубли (100 копеек), опция импорта `--unit=minor` принимает копейки |
| `expires_at` | **Да** | `expires_at`, `expiredate`, `valid_until`, `дата_окончания`, `действует_до`, `окончание` | `YYYY-MM-DD`, `YYYY-MM-DD HH:MM:SS`, `DD.MM.YYYY`, RFC3339 → ISO-8601 UTC (`Z`). Дата без времени трактуется как `00:00:00Z` |
| `status` | **Да** | `status`, `state`, `статус`, `состояние` | Словарь статусов (см. раздел 3). Неизвестный статус отклоняет файл |
| `email` | Нет | `email`, `e_mail`, `почта`, `эл_почта` | Строка (до 320 симв.), при пропуске `NULL` (или пустая строка до нормализации; при `/erase` строго `NULL`) |
| `display_name` | Нет | `display_name`, `name`, `client_name`, `имя`, `клиент`, `компания` | Строка (до 200 симв.), при пропуске `NULL` (или пустая строка до нормализации; при `/erase` строго `NULL`) |
| `balance` | Нет | `balance`, `баланс`, `текущий_баланс` | Десятичное число в рублях → `balance_minor` (допускает отрицательные значения, `.`/`,`, очистку пробелов и `\u00A0`). **Пустая ячейка = `NULL` (неизвестно), никогда не `0`** |
| `plan_name` | Нет | `plan_name`, `tariff`, `product`, `тариф`, `услуга`, `название_услуги` | Строка (до 200 симв.), при пропуске `""` |
| `payment_term` | Нет | `payment_term`, `period`, `cycle`, `период`, `срок` | `hour`, `day`, `week`, `month`, `quarter`, `half_year`, `year`, `other` (при пропуске `'month'`) |
| `created_at` | Нет | `created_at`, `opendate`, `regdate`, `дата_создания`, `дата_открытия` | Формат как у `expires_at`. **Пустая ячейка = `NULL` (никогда не подставлять `expires_at`)** |
| `auto_prolong` | Нет | `auto_prolong`, `autoprolong`, `auto_renew`, `автопродление` | `1/true/yes/да/вкл` → `1`; `0/false/no/нет/выкл` → `0`. **Пустая ячейка = `NULL` (никогда не `0`)** |

---

## 3. Словари значений и политика ошибок

### Статусы услуг (`status`)

| Внутренний статус | Допустимые значения в CSV (регистр не важен) | Участвует в скоринге? |
|---|---|---|
| `active` | `active`, `enabled`, `ok`, `активна`, `активен`, `работает`, `действует` | Да |
| `suspended` | `suspended`, `stopped`, `paused`, `остановлена`, `приостановлена`, `заблокирована` | Да (минимум score 70) |
| `cancelled` | `cancelled`, `canceled`, `отменена`, `отменён` | Нет (исход `churned`) |
| `deleted` | `deleted`, `removed`, `terminated`, `удалена`, `удалён` | Нет (исход `churned`) |

### Граница: «отклонить файл» vs «`no_score`» vs «`NULL`»

1. **Отклоняем снимок целиком (`score_runs.status = 'rejected'`, предыдущие данные не меняются):**
   - нет одной из обязательных колонок (`account_id`, `service_id`, `price`, `expires_at`, `status`);
   - битая дата, отрицательная/нечисловая цена, неизвестный статус, пустой `account_id`/`service_id`, дубликат `service_id` в файле, конфликт полей одного клиента между строками;
   - превышены лимиты (20 МБ / 100 000 строк).
2. **Блокируем авто-`churned` (`score_runs.status = 'awaiting_confirm'`, `FR-004`):**
   - если ранее в БД было `>= 5` активных/приостановленных услуг, и более **20 %** из них исчезли из нового снимка, транзакция не записывает `churned` автоматически, а требует явного флага подтверждения (`confirm_drop=true`).
3. **Ставим `score_status = 'no_score'` (`risk_score = NULL`, `expected_loss_minor = NULL`):**
   - у клиента нет ни одной услуги в статусе `active` или `suspended` (например, все услуги `deleted`/`cancelled`).
4. **Храним `NULL` (неизвестно):**
   - пустые ячейки `balance`, `created_at`, `auto_prolong` сохраняются как `NULL` и не дают штрафных баллов.

---

## 4. Точные формулы скоринга v0 и когорт (`ADR-003`)

Для каждой услуги в статусе `active` или `suspended` относительно даты среза `as_of`:

1. **`days_to_expiry`** (`days = floor((expires_at - as_of) / 24h)`):
   - `days <= 3` (включая просрочку `< 0`) → `+40`
   - `4 <= days <= 7` → `+28`
   - `8 <= days <= 14` → `+16`
   - `days > 14` → `0`
2. **`status`:**
   - `suspended` → `+25` и **нижний порог услуги = `70`**
   - `active` → `0`
3. **`balance_coverage`:**
   - если `balance_minor IS NOT NULL` и `price_minor > 0`:
     `coverage = clamp(balance_minor / price_minor, 0.0, 1.0)` → `+round((1.0 - coverage) * 20)`
   - иначе → `0` (в `risk_reason` добавляется пометка «баланс неизвестен», если `balance_minor IS NULL`)
4. **`auto_prolong`:**
   - `0` → `+10`; `1` или `NULL` → `0` (при `NULL` пометка «автопродление неизвестно»)
5. **`service_tenure`:**
   - если `created_at IS NOT NULL` и `(as_of - created_at) < 60 дней` → `+5`; иначе `0`

**Итог по услуге:**
- `service_score = min(100, max(floor, sum_of_factors))`, где `floor = 70` для `suspended` и `0` для `active`.
- Условный коэффициент риска: `P(service_score) = service_score / 100.0`.
- Смягчение балансом: `mitigation = clamp((balance_minor / price_minor) * 0.5, 0.0, 0.5)` при `balance_minor IS NOT NULL` и `price_minor > 0`, иначе `0.0`. **Отрицательный баланс (`balance_minor < 0`) даёт `mitigation = 0.0`** (а `balance_coverage` даёт `coverage = 0.0` → `+20`), поэтому ожидаемые потери никогда не превышают `price_minor * P(service_score)`.
- `service_expected_loss_minor = round(price_minor * P(service_score) * (1.0 - mitigation))`.

**Агрегация на клиента (`accounts`):**
- `at_risk_count` = число услуг клиента со `service_score >= 40`.
- `risk_score = min(100, max(service_score) + 4 * max(0, at_risk_count - 1))`.
- `expected_loss_minor = sum(service_expected_loss_minor)`.

**Корзины стратификации (`work_assignments.loss_bucket`) для `score >= 70`:**
- `low`: `< 100 000` копеек (`< 1 000 ₽`)
- `mid`: `100 000 .. 499 999` (`1 000 – 4 999 ₽`)
- `high`: `500 000 .. 1 999 999` (`5 000 – 19 999 ₽`)
- `vip`: `>= 2 000 000` (`>= 20 000 ₽`)

**Детерминированный алгоритм назначения когорт (`FR-002`):**
1. Кандидаты на назначение: клиенты с `erased_at IS NULL`, `score_status = 'scored'`, `risk_score >= 70`, `expected_loss_minor >= NORISK_MIN_LOSS_RUB * 100` (единый порог, по умолчанию `0`), у которых нет активного `WorkAssignment` (`is_active = 1`).
2. Обход кандидатов выполняется строго в детерминированном порядке **`accounts.external_id ASC`**.
3. **VIP-обход:** если `NORISK_VIP_LOSS_RUB > 0` и `expected_loss_minor >= NORISK_VIP_LOSS_RUB * 100` (граница **`>=`**), клиент получает когорту `vip_work` и не участвует в балансировке счётчиков `work`/`control`.
4. **Стратифицированный сплит `work` / `control`:** пусть `split_pct = 100 - NORISK_CONTROL_PERCENT` (доля рабочей группы; при `NORISK_CONTROL_PERCENT = 30` получаем `split_pct = 70`). Для каждой корзины `loss_bucket` предварительно считаются существующие активные (`is_active = 1`) назначения `work_count` и `control_count` (и обновляются по мере обхода текущего прогона):
   - если `work_count * (100 - split_pct) <= control_count * split_pct`, назначается **`work`** (`work_count++`);
   - иначе назначается **`control`** (`control_count++`).
   - При `NORISK_CONTROL_PERCENT = 0` (`split_pct = 100`) условие `0 <= control_count * 100` истинно всегда → режим `100/0` (все в `work`).
   - На эталонном Снимке 1 (кандидаты корзины `mid`: `acc_101`, `acc_102`, `acc_105` при `split_pct = 70`) алгоритм без ручных подстановок даёт: `acc_101 → work`, `acc_102 → control`, `acc_105 → work`, что в точности совпадает с `docs/fixtures/expected.json`.

**Правила транзакционного diff и статусов (`FR-004`):**
- Перед расчётом diff закрываются все истёкшие окна наблюдения: `work_assignments` с `is_active = 1` и `window_end_at < as_of` переводятся в `is_active = 0`.
- Предохранитель > 20 % срабатывает, только если в предыдущем состоянии БД было `>= 5` активных/приостановленных услуг и пропало строго более `20 %` (`missing_count * 100 > prev_active_count * 20`).
- Поле `service_events.detected_at` всегда равно `score_runs.as_of` (дата среза снимка, не системное время).
- Поле `service_events.contact_status` определяется по последней записи `action_logs` (по `created_at DESC, id DESC`) для активного `assignment_id`: `'contacted' → 'contacted'`, `'skipped' → 'skipped'`, **`'undone'` или отсутствие записей → `'none'`**.
- При исчезновении ранее активной/приостановленной услуги (после прохождения или подтверждения предохранителя) записывается `ServiceEvent(churned, new_expires_at = NULL)`, а её статус в `services` обновляется до `deleted`.

---

## 5. Эталонные тестовые кейсы (Golden Cases)

Срез **Снимка 1**: `as_of = 2026-12-01T00:00:00Z`, валюта `RUB`.

| Кейс | Входные данные | Ожидаемый `score_status` / `risk_score` | Ожидаемый `expected_loss_minor` | Что проверяет тест |
|---|---|---|---|---|
| **G1** (`acc_101`, `srv_1001`) | `price=5000.00`, `balance=0.00`, `status=active`, `expires_at=2026-12-04`, `auto_prolong=0`, `created_at=2026-11-01` | `scored` / **`75`** (`40+0+20+10+5`) | **`375000`** (`3 750,00 ₽`) | Попадает в `score >= 70` (`loss_bucket='mid'`), базовый расчёт |
| **G2** (`acc_102`, `srv_1002`) | `price=2000.00`, `balance=1000.00`, `status=suspended`, `expires_at=2026-12-10`, `auto_prolong=1`, `created_at=2025-01-01` | `scored` / **`70`** (сумма `16+25+10=51`, подтянуто полом `suspended=70`) | **`105000`** (`1 050,00 ₽`: `200000*0.70*0.75`) | Пол `suspended = 70` и смягчение потерь балансом (`mitigation=0.25`) |
| **G3** (`acc_103`, `srv_1003`) | `price=3000.00`, `balance=""`, `status=active`, `expires_at=2026-12-06`, `auto_prolong=""`, `created_at=""` | `scored` / **`28`** (`28+0+0+0+0`) | **`84000`** (`840,00 ₽`: `300000*0.28*1.0`) | **Пропуски = `NULL`, а не `0`/`false`** (иначе вышло бы `58`) |
| **G4** (`acc_104`, `srv_1004`) | `price=1000.00`, `balance=0.00`, `status=deleted`, `expires_at=2026-11-20` | **`no_score`** / **`NULL`** | **`NULL`** | Неактивный клиент получает `no_score`, а не `0` |
| **G5** (`acc_105`, 2 услуги: `srv_1005a`, `srv_1005b`) | `balance=0.00`, `created_at=2025-05-01`; `a`: `4000.00`, `active`, `2026-12-03`, `auto=0` (`score=70`, loss `280000`); `b`: `1000.00`, `active`, `2026-12-07`, `auto=0` (`score=58`, loss `58000`) | `scored` / **`74`** (`max(70,58) + 4*(2-1)`) | **`338000`** (`3 380,00 ₽`: `280000+58000`) | Мульти-услуга: добавка `+4` и суммирование потерь |

### Эталонный переход на Снимок 2 (`as_of = 2026-12-08T00:00:00Z`)

Пусть после Снимка 1:
- `acc_101` в `work`, статус `contacted`;
- `acc_102` в `control`, без контакта;
- `acc_105` в `work`, статус `skipped`.

В Снимке 2:
- `srv_1001` (`acc_101`): `expires_at` сдвинулся на `2027-01-04` → событие **`renewed`** (`cohort=work`, `contact_status=contacted`, `amount_minor=500000`).
- `srv_1002` (`acc_102`): статус стал `deleted` → событие **`churned`** (`cohort=control`, `contact_status=none`, `amount_minor=200000`).
- `srv_1005a` (`acc_105`): `expires_at` сдвинулся на `2027-01-03` (`renewed`, `400000`); `srv_1005b` (`acc_105`): статус стал `cancelled` (`churned`, `100000`).

**Ожидаемые цифры отчёта (`FR-005`):**
- **`work` (Intention-to-Treat):** всего клиентов с исходами = `2` (`renewed = 1` [`acc_101`], `churned = 0`, `mixed = 1` [`acc_105`]), сумма продлений = **`900000`** (`9 000,00 ₽`).
  - Разбивка внутри `work`: `contacted` (`acc_101`: `renewed = 1`, `500000`), `skipped` (`acc_105`: `mixed = 1`, `400000`).
- **`control`:** всего клиентов с исходами = `1` (`renewed = 0`, `churned = 1` [`acc_102`], `mixed = 0`), сумма продлений = **`0`**.
- **Флаг малой выборки:** `small_sample_warning = true` (в обеих группах `< 20` клиентов).

### Эталонный тест предохранителя (`G6`, `FR-004`)
- В БД 10 активных услуг. Загружается Снимок 2, в котором осталось только 7 услуг (пропало 3 = `30 % > 20 %`) без флага подтверждения.
- **Ожидание:** `score_runs.status = 'awaiting_confirm'`, **0 новых событий `churned`** записано в `service_events`, таблица `services` не испорчена.
