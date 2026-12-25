# Контракт CSV / BILLmanager и эталонные кейсы: NoRisk

> Документ задаёт единый формат входа для пакетов `internal/ingest`, `internal/domain`, `internal/cohort` и команды ИИ-агентов. Все расчёты в эталонных кейсах ниже обязательны для юнит- и интеграционных тестов (`go test ./...`).

---

## 1. Формат файла CSV

- **Кодировка:** `UTF-8` (с BOM или без BOM) или **`Windows-1251` (`CP1251`)** — автодетект с fallback на `Windows-1251` при невалидном UTF-8 (для экспортов Excel и BILLmanager в РФ).
- **Разделитель:** автоопределение по первой строке (`,` или `;`).
- **Лимиты:** максимум `20 МБ` на файл (для пары `services.csv + clients.csv` общий multipart-буфер ограничен `41 MiB` в RAM без временных файлов на диске), не более `256` колонок в заголовке (`MaxCSVColumns = 256`), `150 000` суммарных записей в файле (`MaxTotalCSVRecords = 150 000`, включая пустые и пропущенные промежуточные строки) и `100 000` валидных строк данных (`MaxCSVRows = 100 000`).
- **Структура:** одна строка = одна услуга клиента (поля клиента повторяются в строках его услуг). Пустые строки игнорируются.
- **Слияние опциональных полей у одного клиента:** если у одного `account_id` в одной строке опциональное поле (`email`, `phone`, `display_name`, `balance`) пустое (`NULL`), а в другой заполнено — значения аккуратно сливаются (`mergeOptionalStringPtr` / `mergeOptionalInt64Ptr`). Файл отклоняется ошибкой `account_field_conflict` только если у одного `account_id` различаются два **непустых** значения.
- **Безопасность (152-ФЗ):** сообщения об ошибках и логи **никогда не возвращают сырое значение поля** (чтобы в лог не попали `email`, `phone` или ФИО) — только `{row, field, code, message}`.
- **Раздельная загрузка двумя CSV (BILLmanager 6):** опционально можно загрузить два файла — `services.csv` (обязательны `account_id`, `service_id`, `price`, `expires_at`, `status`; опциональны `plan_name`, `payment_term`, `created_at`, `auto_prolong` и любые клиентские поля) и `clients.csv` (обязателен только `account_id`; опциональны `display_name`, `email`, `phone`, `balance`). Оба файла могут иметь разную кодировку/разделитель. При объединении по `account_id` непустые поля из `clients.csv` имеют приоритет как мастер-справочник клиентов.

---

## 2. Словарь колонок (RU / EN / BILLmanager)

Поиск заголовков нечувствителен к регистру, пробелам (` `, `\t`, `\u00A0`, `\u202F`) и `_`/`-`.

### Файл услуг (`services.csv` или единый CSV)

| Каноническое поле | Обязательно? | Синонимы в заголовке (в т.ч. экспорт BILLmanager) | Тип и правила разбора |
|---|---|---|---|
| `account_id` | **Да** | `account_id`, `client_id`, `user_id`, `id_клиента`, `код_клиента`, `клиент_id` | Непустая строка (до 128 симв.) → `accounts.external_id` |
| `service_id` | **Да** | `service_id`, `item_id`, `id_услуги`, `код_услуги`, `услуга_id` | Непустая строка (до 128 симв.), уникальна в файле → `services.external_id` |
| `price` | **Да** | `price`, `cost`, `amount`, `цена`, `стоимость`, `сумма` | Десятичное число `>= 0` (`.` или `,`; обычные пробелы, `\u00A0` и суффиксы/префиксы валют `RUB`, `RUR`, `руб.`, `руб`, `₽`, `USD`, `EUR`, `$`, `€` очищаются); перевод в целые копейки (`price_minor`) строго через точную десятичную арифметику, без `float`. По умолчанию единицы — рубли (100 копеек), опция импорта `--unit=minor` принимает копейки |
| `expires_at` | **Да** | `expires_at`, `expiredate`, `valid_until`, `дата_окончания`, `действует_до`, `окончание` | `YYYY-MM-DD`, `YYYY-MM-DD HH:MM:SS`, `YYYY-MM-DDTHH:MM:SS`, `DD.MM.YYYY`, `DD.MM.YYYY HH:MM:SS`, RFC3339 → ISO-8601 UTC (`Z`). Дата без времени трактуется как `00:00:00Z` |
| `status` | **Да** | `status`, `state`, `service_status`, `статус`, `состояние` | Словарь статусов (см. раздел 3). Промежуточные статусы заказов пропускаются до проверки `price`/`expires_at`; неизвестный статус отклоняет файл |
| `email` | Нет | `email`, `почта`, `эл_почта` | Строка (до 320 симв.), при пропуске `NULL` (при `/erase` строго `NULL`) |
| `phone` | Нет | `phone`, `tel`, `telephone`, `телефон`, `номер_телефона`, `моб_телефон` | Строка (до 64 симв.), при пропуске `NULL` (при `/erase` строго `NULL`, не попадает в ошибки/логи) |
| `display_name` | Нет | `display_name`, `name`, `client_name`, `account_name`, `имя`, `клиент`, `компания` | Строка (до 200 симв.), при пропуске `NULL` (при `/erase` строго `NULL`) |
| `balance` | Нет | `balance`, `баланс`, `текущий_баланс` | Десятичное число в рублях → `balance_minor` (допускает отрицательные значения, `.`/`,`, очистку пробелов, `\u00A0` и валютных суффиксов). **Пустая ячейка = `NULL` (неизвестно), никогда не `0`** |
| `plan_name` | Нет | `plan_name`, `tariff`, `product`, `pricelist`, `тариф`, `тарифный_план` (`тарифный план`), `услуга`, `название_услуги` | Строка (до 200 симв.), при пропуске `""` |
| `payment_term` | Нет | `payment_term`, `period`, `cycle`, `период`, `срок` | `hour`, `day`, `week`, `month`, `quarter`, `half_year`, `year`, `other` (в т.ч. расширенные русские формулировки BILLmanager: `1 месяц`, `месячный`, `ежемесячно`, `30 дней` → `month`; `3 месяца`, `ежеквартально` → `quarter`; `6 месяцев` → `half_year`; `12 месяцев`, `1 год`, `ежегодно`, `раз в год` → `year`; `7 дней`, `1 неделя` → `week`; `1 день`, `ежедневно` → `day`; `1 час`, `почасовой` → `hour`; при пропуске `'month'`) |
| `created_at` | Нет | `created_at`, `opendate`, `regdate`, `дата_создания`, `дата_открытия` | Формат как у `expires_at`. **Пустая ячейка = `NULL` (никогда не подставлять `expires_at`)** |
| `auto_prolong` | Нет | `auto_prolong`, `autoprolong`, `auto_renew`, `автопродление` | `1/true/yes/да/вкл/on` → `1`; `0/false/no/нет/выкл/off` → `0`. **Пустая ячейка = `NULL` (никогда не `0`)** |

### Отдельный словарь файла клиентов (`clients.csv` для двухфайлового импорта)

| Каноническое поле | Обязательно? | Синонимы в заголовке (`clientHeaderSynonyms`) |
|---|---|---|
| `account_id` | **Да** | `account_id`, `client_id`, `user_id`, **`id`**, `id_клиента`, `код_клиента`, `клиент_id` |
| `display_name` | Нет | `display_name`, `name`, `client_name`, `account_name`, **`название`**, **`фио`**, `имя`, `клиент`, `компания` |
| `email` | Нет | `email`, `почта`, `эл_почта` |
| `phone` | Нет | `phone`, `tel`, `telephone`, `телефон`, `номер_телефона`, `моб_телефон` |
| `balance` | Нет | `balance`, `баланс`, `текущий_баланс` |

---

## 3. Словари значений и политика ошибок

### Статусы услуг (`status`)

| Внутренний статус | Допустимые значения в CSV (регистр не важен) | Участвует в скоринге? |
|---|---|---|
| `active` | `active`, `enabled`, `ok`, `активна`, `активен`, `работает`, `действует` | Да |
| `suspended` | `suspended`, `stopped`, `stopping`, `paused`, `остановлена`, `останавливается`, `приостановлена`, `заблокирована` | Да (минимум score 70) |
| `cancelled` | `cancelled`, `canceled`, `отменена`, `отменён`, `отменен` | Нет (исход `churned`) |
| `deleted` | `deleted`, `deleting`, `removed`, `terminated`, `удалена`, `удаляется`, `удалён`, `удален` | Нет (исход `churned`) |

**Промежуточные статусы BILLmanager (пропускаются без `422` до валидации полей):** `ordered`, `processing`, `pending`, `in_progress`, `awaiting_payment`, `unpaid`, `заказана`, `заказан`, `обрабатывается`, `в обработке`, `ожидает оплаты`, `создается`, `создаётся`, `настраивается`. Проверка статуса на принадлежность к `ignoredStatusDictionary` выполняется **сразу после проверки числа колонок**, до валидации `account_id`, `service_id`, `price` и `expires_at` (поэтому заказы в статусе «ожидает оплаты» с пустой датой окончания не вызывают `422`). Каждая такая строка увеличивает счётчик `SkippedOrderRows`, но не отклоняет снимок. (Если после пропуска в файле 0 валидных строк — возвращается ошибка `empty_data`.)

### Граница: «отклонить файл» vs «`no_score`» vs «`NULL`»

1. **Отклоняем снимок целиком (`score_runs.status = 'rejected'`, предыдущие данные не меняются):**
   - нет одной из обязательных колонок (`account_id`, `service_id`, `price`, `expires_at`, `status`);
   - битая дата, отрицательная/нечисловая цена, неизвестный статус, пустой `account_id`/`service_id`, дубликат `service_id` в файле, конфликт непустых полей одного клиента между строками;
   - превышены лимиты (`20 МБ` на файл, `256` колонок, `150 000` записей всего, `100 000` валидных строк данных).
2. **Блокируем авто-`churned` (`score_runs.status = 'awaiting_confirm'`, `FR-004`):**
   - если ранее в БД было `>= 5` активных/приостановленных услуг, и более **20 %** из них исчезли из нового снимка, транзакция не записывает `churned` автоматически, а требует явного флага подтверждения (`confirm_drop=true`).
3. **Ставим `score_status = 'no_score'` (`risk_score = NULL`, `expected_loss_minor = NULL`):**
   - у клиента нет ни одной услуги в статусе `active` или `suspended` (например, все услуги `deleted`/`cancelled`).
4. **Храним `NULL` (неизвестно):**
   - пустые ячейки `balance`, `created_at`, `auto_prolong` сохраняются как `NULL` и не дают штрафных баллов.

---

## 4. Точные формулы скоринга v2 (MRR, `payment_term`, режим 5 колонок, динамика) и когорт (`ADR-003`)

Для каждой услуги в статусе `active` или `suspended` относительно даты среза `as_of`:

**Месячный эквивалент цены (`monthly_price_minor`, целая арифметика без `float`, half-away-from-zero):**
- `month`/`other`/`""` → `price_minor`;
- `quarter` → `round(price_minor / 3)`; `half_year` → `round(price_minor / 6)`; `year` → `round(price_minor / 12)`;
- `week` → `round(price_minor * 30 / 7)`; `day` → `price_minor * 30`; `hour` → `price_minor * 720`.

**Пул ближайших обязательств для проверки баланса (`duePriceMinor`):**
Для услуги со сроком `days_s = (expires_at - as_of) / 24h` сумма `price_minor` считается только по оцениваемым услугам аккаунта с `days <= max(14.0, days_s)` (не штрафуя завтрашний SSL за сервер через 25 дней).

**Режим «Только сроки и статусы» (если `balance_minor IS NULL` и `auto_prolong IS NULL`):**
- Выставляется `LimitedDataMode = true` на услуге, аккаунте и прогоне `score_runs.limited_data_mode = 1`.
- Для `active` (не `stale`) базовый вклад срочности масштабируется как `0.78 * expiry_pressure` (при `days = 1 → 78`, `days = 3 → 70`, `days = 5 → 63`).
- Если `statusVal > 0` (`suspended` или `stale`), к `rawScore` дополнительно добавляется `weights.StatusPressure * statusVal` с сохранением `floor = 70` (и фактор `status` попадает в список причин).
- При `created_at != NULL` добавляется вклад `0.05 * tenure_pressure`.

**Обычный режим (известен `balance_minor` или `auto_prolong`):**
В знаменателе используется сумма весов **фактически присутствующих** сигналов `availableWeight` (если не переданы `balance`, `auto_prolong`, `created_at` или `auto_off_share` — их веса не включаются в знаменатель, чтобы пропуски необязательных полей не размывали и не занижали оценку). Доступны 4 встроенных пресета (`NORISK_SCORING_PRESET`):
- `balanced` (по умолчанию): `ExpiryPressure = 0.42`, `FundsGap = 0.23`, `StatusPressure = 0.15`, `AutorenewOff = 0.10`, `ServiceTenure = 0.05`, `AutoOffShare = 0.05`;
- `money`: `0.30 / 0.43 / 0.12 / 0.08 / 0.02 / 0.05`;
- `urgency`: `0.56 / 0.17 / 0.10 / 0.09 / 0.03 / 0.05`;
- `status`: `0.34 / 0.20 / 0.23 / 0.13 / 0.05 / 0.05`.

1. **`days_to_expiry` (`expiry_pressure`):** кусочно-линейная кривая с учётом `payment_term`:
   - `month`/`other`/`""`: `<=1 → 1.00`, `1..3 → 1.00..0.90`, `3..7 → 0.90..0.72`, `7..14 → 0.72..0.48`, `14..30 → 0.48..0.22`, `30..60 → 0.22..0.05`, `>60 → 0.05`.
   - `quarter`: `<=2 → 1.00`, `2..7 → 1.00..0.85`, `7..14 → 0.85..0.65`, `14..30 → 0.65..0.38`, `30..60 → 0.38..0.15`, `60..90 → 0.15..0.05`, `>90 → 0.05`.
   - `half_year`/`year`: `<=3 → 1.00`, `3..14 → 1.00..0.82`, `14..30 → 0.82..0.60`, `30..60 → 0.60..0.32`, `60..90 → 0.32..0.12`, `>90 → 0.05`.
   - `week`: `<=0.5 → 1.00`, `0.5..1.5 → 1.00..0.75`, `1.5..3 → 0.75..0.40`, `3..7 → 0.40..0.10`, `>7 → 0.05`.
   - `day`/`hour`: `<=0 → 0.90`, `0..0.5 → 0.55`, `0.5..1.5 → 0.25`, `>1.5 → 0.05`.
   - Если `auto_prolong = 1` **и** `balance_minor >= duePriceMinor`, значение умножается на **`0.40`**.
2. **`status` (`status_pressure`):** `stale_status` (`expires_at + 24h < as_of`) → `1.00` + `floor = 70`; `suspended` → `0.70` + `floor = 70`; `active` → `0.00`.
3. **`balance_coverage` (`funds_gap`, только при `balance_minor IS NOT NULL` и `duePriceMinor > 0`):** `<0 → 1.00`; `0 → 1.00`; `0..duePriceMinor → 0.70 + 0.30*(1 - bal/duePriceMinor)`; `>= duePriceMinor → max(0, 0.30*(1 - bal/(3*duePriceMinor)))`.
4. **`auto_prolong` (`autorenew_off`, только при `auto_prolong IS NOT NULL`):** `0 → 1.00`; `1 → 0.00`.
5. **`service_tenure` (только при `created_at IS NOT NULL`):** `< 7` дн → `1.00`; `7..90` дн → `1.00..0.00`; `>= 90` дн → `0.00`.
6. **`auto_off_share`:** доля остальных оцениваемых услуг клиента с `auto_prolong = 0` (только для мульти-услуг).

**Межснимковые модификаторы (со 2-го снимка, `AccountHistory`):**
- `auto_prolong: true → false`: **`+12`**;
- `price_minor < prev_price_minor` (даунгрейд): **`+8`**;
- клиент отключил другую услугу за последние 60 дн. (`churned`): **`+10`**;
- клиент продлил `>= 3` услуг за 120 дн. без уходов: **`−10`** (не опускает ниже `floor`).

**Итог по услуге и аккаунту (без двойного учёта баланса):**
- `service_score = clamp(round(rawScore) + historyDelta, floor, 100)`.
- Сигмоида вероятности оттока: `P(service_score) = clamp(1 / (1 + exp(-(service_score - 85) / 16)), 0.01, 0.70)`.
- `service_expected_loss_minor = round(monthly_price_minor * P(service_score))`.
- Бесплатные услуги (`price_minor = 0`) имеют `expected_loss_minor = 0` и не участвуют в `at_risk_count` и `maxServiceScore` для `HighRiskThreshold` (если у клиента только бесплатные услуги → `risk_score = 0`).
- `risk_score = min(100, max(paid_service_score) + 4 * max(0, at_risk_count - 1))`.
- `expected_loss_minor = sum(service_expected_loss_minor)` (MRR под риском), `nearest_payment_minor = sum(price_minor)`.

**Корзины стратификации (`work_assignments.loss_bucket`) для `score >= 70`:**
- `low`: `< 100 000` копеек (`< 1 000 ₽`)
- `mid`: `100 000 .. 499 999` (`1 000 – 4 999 ₽`)
- `high`: `500 000 .. 1 999 999` (`5 000 – 19 999 ₽`)
- `vip`: `>= 2 000 000` (`>= 20 000 ₽`)

**Детерминированный алгоритм назначения когорт (`FR-002`):**
1. Кандидаты: `erased_at IS NULL`, `score_status = 'scored'`, `risk_score >= 70`, `expected_loss_minor >= NORISK_MIN_LOSS_RUB * 100`, без активного `WorkAssignment`.
2. Обход кандидатов выполняется в детерминированном хэш-порядке **`SHA256(split_salt + ":" + external_id) ASC`** (по умолчанию `split_salt = 'norisk-split-v2'`).
3. **VIP-обход:** если `NORISK_VIP_LOSS_RUB > 0` и `expected_loss_minor >= NORISK_VIP_LOSS_RUB * 100`, клиент получает `vip_work`.
4. **Sticky-когорта:** если у клиента уже есть запись в `account_cohorts` и `NORISK_CONTROL_PERCENT > 0`, он снова получает закреплённую когорту (`work` или `control`), чтобы не перетекать между группами на окне 60/90 дней.
5. **Стратифицированный сплит `work` / `control`:** `split_pct = 100 - NORISK_CONTROL_PERCENT`; если `work_count * (100 - split_pct) <= control_count * split_pct`, назначается `work`, иначе `control` (и фиксируется в `account_cohorts`).

**Правила транзакционного diff и статусов (`FR-004`):**
- Перед расчётом diff закрываются истёкшие окна (`window_end_at < as_of` → `is_active = 0`).
- Предохранитель > 20 %: `prev_active_count >= 5` и `missing_count * 100 > prev_active_count * 20`.
- `renewed`: событие фиксируется **только если в новом снимке статус услуги `active`** (`inc.Status == 'active'`) и `inc.ExpiresAt - prev.ExpiresAt >= minRenewalShift(prev.PaymentTerm)` (`month`/`other`: `7 дн.`, `quarter`/`half_year`/`year`: `14 дн.`, `week`: `3 дн.`, `day`/`hour`: `> 0`).
- Замена/апгрейд 1-к-1 (`consumeReplacementMRR`): по каждому клиенту строится отсортированный по возрастанию пул MRR (`MonthlyPriceMinor`) новых активных услуг в текущем снимке; если пропавшая или `cancelled`/`deleted` услуга находит в пуле этого клиента новую активную услугу с `newMRR >= prevMRR`, эта пара списывается 1-к-1 (из пула удаляется использованный элемент), `churned` не записывается, а пропавшая услуга помечается `deleted`.
- `service_events.detected_at = score_runs.as_of`; `'undone'` → `'none'`.

---

## 5. Эталонные тестовые кейсы (Golden Cases)

Срез **Снимка 1**: `as_of = 2026-12-01T00:00:00Z`, валюта `RUB`.

| Кейс | Входные данные | Ожидаемый `score_status` / `risk_score` | Ожидаемый `expected_loss_minor` | Что проверяет тест |
|---|---|---|---|---|
| **G1** (`acc_101`, `srv_1001`) | `price=5000.00`, `balance=0.00`, `status=active`, `expires_at=2026-12-04`, `auto_prolong=0`, `created_at=2026-11-01` | `scored` / **`78`** (`mid`) | **`196168`** (`1 961,68 ₽`) | Попадает в `score >= 70` (`loss_bucket='mid'`), базовый расчёт MRR с сигмоидой v2 |
| **G2** (`acc_102`, `srv_1002`) | `price=2000.00`, `balance=1000.00`, `status=suspended`, `expires_at=2026-12-10`, `auto_prolong=1`, `created_at=2025-01-01` | `scored` / **`70`** (подтянуто полом `suspended=70`) | **`56281`** (`562,81 ₽`) | Пол `suspended = 70`, `loss_bucket='low'`, без двойного учёта баланса |
| **G3** (`acc_103`, `srv_1003`) | `price=3000.00`, `balance=""`, `status=active`, `expires_at=2026-12-06`, `auto_prolong=""`, `created_at=""` | `scored` / **`63`** | **`60544`** (`605,44 ₽`) | Режим «Только сроки и статусы» (5 дн. → `63 < 70`) |
| **G4** (`acc_104`, `srv_1004`) | `price=1000.00`, `balance=0.00`, `status=deleted`, `expires_at=2026-11-20` | **`no_score`** / **`NULL`** | **`NULL`** | Неактивный клиент получает `no_score`, а не `0` |
| **G5** (`acc_105`, 2 услуги: `srv_1005a`, `srv_1005b`) | `balance=0.00`, `created_at=2025-05-01`; `a`: `4000.00`, `active`, `2026-12-03`, `auto=0`; `b`: `1000.00`, `active`, `2026-12-07`, `auto=0` | `scored` / **`82`** (`max + 4*(2-1)`) | **`185076`** (`1 850,76 ₽`) | Мульти-услуга: добавка `+4`, `auto_off_share` и суммирование MRR-потерь |

### Эталонный переход на Снимок 2 (`as_of = 2026-12-08T00:00:00Z`)

Пусть после Снимка 1:
- `acc_101` в `work`, статус `contacted`;
- `acc_102` в `work`, статус `skipped`;
- `acc_105` в `control`, без контакта.

В Снимке 2:
- `srv_1001` (`acc_101`): `expires_at` сдвинулся на `2027-01-04` → событие **`renewed`** (`cohort=work`, `contact_status=contacted`, `amount_minor=500000`).
- `srv_1002` (`acc_102`): статус стал `deleted` → событие **`churned`** (`cohort=work`, `contact_status=skipped`, `amount_minor=200000`).
- `srv_1005a` (`acc_105`): `expires_at` сдвинулся на `2027-01-03` (`renewed`, `400000`); `srv_1005b` (`acc_105`): статус стал `cancelled` (`churned`, `100000`).

**Ожидаемые цифры отчёта (`FR-005`):**
- **`work` (Intention-to-Treat):** всего клиентов с исходами = `2` (`renewed = 1` [`acc_101`], `churned = 1` [`acc_102`], `mixed = 0`), сумма продлений = **`500000`** (`5 000,00 ₽`).
  - Разбивка внутри `work`: `contacted` (`acc_101`: `renewed = 1`, `500000`), `skipped` (`acc_102`: `churned = 1`, `0`).
- **`control`:** всего клиентов с исходами = `1` (`renewed = 0`, `churned = 0`, `mixed = 1` [`acc_105`]), сумма продлений = **`400000`** (`4 000,00 ₽`).
- **Флаг малой выборки:** `small_sample_warning = true` (в обеих группах `< 20` клиентов).

### Эталонный тест предохранителя (`G6`, `FR-004`)
- В БД 10 активных услуг. Загружается Снимок 2, в котором осталось только 7 услуг (пропало 3 = `30 % > 20 %`) без флага подтверждения.
- **Ожидание:** `score_runs.status = 'awaiting_confirm'`, **0 новых событий `churned`** записано в `service_events`, таблица `services` не испорчена.
