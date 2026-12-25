# NoRisk v2 Audit Improvements Test Plan

## Application Overview

Набор E2E-сценариев для новых и ранее непокрытых возможностей **NoRisk v2** по итогам UX/продуктового и SEO/GEO-аудита:
- раздельный импорт двух CSV из BILLmanager 6 (`services.csv` + `clients.csv` с колонками `id`, `Название`, `phone`, пропуском промежуточных статусов вроде `ожидает оплаты` без `expires_at` и расчётом годового `payment_term = "1 год"` в месячный MRR), а также упрощённый 5-колоночный режим «Только сроки и статусы» (`limited-data mode`);
- расширенный рабочий пульт `/queue`: поиск `q` (включая кириллицу и «ё»), быстрые фильтры `signal` (`suspended`, `expiring_3d`, `vip`) со сроком окончания в строке, мгновенный OOB-пропуск (`status=pending` → исчезновение строки + обновление KPI, `#queue-header-cta` и бейджа сайдбара; `status=all` → смена кнопки на «Отменить») и безопасный CSV-экспорт `/queue/export.csv` (UTF-8 BOM + защита от CSV Formula Injection);
- обновлённая карточка клиента `/customers/{id}`: ссылки `tel:` / `mailto:` / `Открыть в BILLmanager`, переключение черновика «Короткий (тикет / чат)» ↔ «Письмо (email)» с редактируемостью и живой синхронизацией `mailto:`, единая форма для `note` + `reason_tag` (работающая и для «Отметить контакт», и для «Пропустить»), кнопка «Отметить и к следующему →», сохранение контекста очереди, корректный знак отрицательного фактора лояльности (`-10`) и полное обезличивание по 152-ФЗ (слово `УДАЛИТЬ`, стирание `phone` и `404` по прямому URL);
- отчёт `/report`: таблица «Причины обращений и потерь» (`reason-breakdown-table`) в демо-цикле и в обычном режиме (исключение отменённых через `undone` тегов и отображение фактических месячных потерь ушедших услуг);
- публичный лендинг, SEO/GEO и CSP-гигиена: `canonical`, `twitter:card`, JSON-LD `@graph` при `0` ошибок консоли и CSP, адаптивная таблица `#comparison`, `GET /llms.txt`, `GET /sitemap.xml` без `/landing` и `X-Robots-Tag: noindex, nofollow` на `/login`.

## Test Environment & Isolation Rules

- **Независимость сценариев:** каждый сценарий выполняется на **чистой временной БД SQLite** (`NORISK_DB_PATH`) и в изолированном контексте браузера (`browser.newContext()`).
- **Режимы запуска сервера:**
  - `standard`: `NORISK_DEMO_MODE=false`, `NORISK_ADMIN_PASSWORD=test-secret-pass`, `NORISK_CONTROL_PERCENT=30`, `NORISK_MIN_LOSS_RUB=0`, `NORISK_VIP_LOSS_RUB=0` (или `> 0` в сценариях с VIP), `NORISK_WINDOW_DAYS=30`, опционально `NORISK_BILLING_ACCOUNT_URL`.
  - `public_demo`: `NORISK_DEMO_MODE=true`, `NORISK_PUBLIC_LANDING=true`, `NORISK_DEMO_AUTOSEED=true`, `NORISK_TRUSTED_ORIGINS=<serverUrl>` (или канонический origin для проверки `canonical`/`sitemap.xml`/`llms.txt`).
- **Контроль ошибок браузера:** во всех сценариях строго `0` `pageerror` и `0` нарушений CSP (`securitypolicyviolation`); в happy-path и SEO/GEO-проверках дополнительно строго `0` `console.error` (в негативных кейсах с намеренным `400`/`404`/`422` учитываются только ожидаемые сетевые 4xx-логи Chromium).

---

## Test Scenarios

### 1. Dual-CSV импорт BILLmanager 6 и режим «Только сроки и статусы» (`limited-data mode`)

**Seed:** `tests/seed.spec.ts` *(обычный режим `NORISK_DEMO_MODE=false`, `NORISK_ADMIN_PASSWORD=test-secret-pass`, чистая БД, авторизованный оператор)*

#### 1.1. dual-csv-billmanager-import-and-intermediate-statuses

**File:** `tests/import/dual-csv-billmanager-import-and-intermediate-statuses.spec.ts`

**Preconditions:** Обычный режим, чистая БД, оператор `Анна Смирнова` авторизован и находится на `/import`. Подготовлены два CSV-файла в стиле выгрузки BILLmanager 6:
- `services.csv` (UTF-8, разделитель `,`): содержит `account_id`, `service_id`, `price`, `expires_at`, `status`, `plan_name`, `payment_term`, `auto_prolong`:
  - строка 1 (`acc_bm1`, `srv_bm1`): `price=12000.00`, `payment_term=1 год`, `status=active`, `expires_at=2026-12-03`, `auto_prolong=0`;
  - строка 2 (`acc_bm2`, `srv_bm2`): промежуточный статус `ожидает оплаты` и **пустая** ячейка `expires_at=""`, `price=3000.00`.
- `clients.csv` (Windows-1251, разделитель `;`): содержит колонки `id;Название;phone;email;balance`:
  - строка для `acc_bm1`: `Название="ООО «БиллХост»"`, `phone="+7 900 123-45-67"`, `email="bm1@example.test"`, `balance="0"`.

**Steps:**
  1. На `/import` выбрать `services.csv` в поле `#csv-file`, раскрыть блок «Выгрузка из BILLmanager двумя файлами? Добавить файл клиентов (опционально)» (`[data-testid="split-csv-details"]`) и загрузить `clients.csv` в поле `#clients-csv-file`, указать дату среза `2026-12-01` и нажать «Загрузить и рассчитать».
    - expect: `POST /import` возвращает HTTP `200 OK` (не `422`, несмотря на пустую `expires_at` в строке со статусом `ожидает оплаты` и разные кодировки/разделители двух файлов).
    - expect: В `#import-result` отображается успешный импорт и счётчик пропущенных промежуточных строк: `Пропущено промежуточных строк (заказы/обработка): 1`.
    - expect: Учтён 1 оцениваемый клиент (`acc_bm1`); клиент `acc_bm2`, у которого была только строка `ожидает оплаты`, не сломал валидацию и не получил ложный скор.
  2. Перейти на `/queue` и открыть карточку клиента `acc_bm1`.
    - expect: Заголовок карточки показывает имя из колонки `Название` файла `clients.csv` (`ООО «БиллХост»`).
    - expect: В шапке карточки отображается телефон `+7 900 123-45-67` (кликабельная ссылка `tel:+79001234567`) и email `bm1@example.test`.
    - expect: «Ожидаемые потери (MRR)» рассчитаны от **месячного** эквивалента годового тарифа (`round(1200000 / 12) = 100000` коп. = `1 000,00 ₽/мес`, умноженные на `P(score)`), т.е. строго меньше `1 000,00 ₽`, тогда как строка «Ближайший платёж» показывает полную сумму счёта `12 000,00 ₽` (а в таблице услуг указан период `Год`).
  3. *(Краевой случай)* На `/import` загрузить CSV, где **все** строки имеют промежуточный статус `ожидает оплаты` и пустую `expires_at` (указать более позднюю дату `2026-12-02`).
    - expect: `POST /import` отклоняет файл со статусом `422 Unprocessable Entity` (ошибка пустых валидных данных), а данные `acc_bm1` в очереди остаются без изменений.

#### 1.2. limited-data-mode-5-column-csv-banners

**File:** `tests/import/limited-data-mode-5-column-csv-banners.spec.ts`

**Preconditions:** Обычный режим, чистая БД, оператор авторизован на `/import`. Подготовлен минимальный 5-колоночный CSV (`account_id,service_id,price,expires_at,status`) без `balance` и `auto_prolong`:
- `acc_lim1` (`srv_l1`): `price=4000.00`, `expires_at=2026-12-03` (через 2 дня от среза, срочная активная услуга), `status=active`;
- `acc_lim2` (`srv_l2`): `price=3000.00`, `expires_at=2026-12-06` (через 5 дней от среза), `status=active`.

**Steps:**
  1. Загрузить 5-колоночный CSV с датой среза `2026-12-01` и нажать «Загрузить и рассчитать».
    - expect: `POST /import` возвращает HTTP `200 OK`.
    - expect: В `#import-result` отображается уведомление `[data-testid="import-limited-mode-notice"]` с текстом про режим «Только сроки и статусы» («в файле отсутствуют баланс и автопродление — точность оценки снижена, срочные активные услуги (≤ 3 дн.) добавлены в очередь»).
    - expect: Оба клиента получили оценку (`оценено: 2, без оценки: 0`).
  2. Перейти на `/queue`.
    - expect: Над таблицей очереди отображается информационный баннер `[data-testid="queue-limited-mode-banner"]` с текстом «Режим «Только сроки и статусы»: в последнем снимке нет баланса и автопродления — точность оценки снижена.».
    - expect: Срочный клиент `acc_lim1` (`expires_at = 2026-12-03`, `score >= 70`) попал в рабочую очередь (`tab=work`) и не помечен как `no_score`.
    - expect: Переключение выборки на «Низкий риск < 70» (`tab=low_risk`) показывает `acc_lim2` (`score = 63 < 70`).
  3. *(Краевой случай выхода из режима)* Вернуться на `/import` и загрузить следующий полный CSV за `2026-12-08`, содержащий заполненные колонки `balance` и `auto_prolong`.
    - expect: `POST /import` возвращает `200 OK`; в `#import-result` отсутствует `[data-testid="import-limited-mode-notice"]`, а на `/queue` баннер `[data-testid="queue-limited-mode-banner"]` больше не отображается.

---

### 2. Рабочий пульт `/queue`: поиск, быстрые фильтры, быстрый «Пропустить» с OOB и экспорт CSV

**Seed:** `tests/seed.spec.ts` *(обычный режим `NORISK_DEMO_MODE=false`, `NORISK_ADMIN_PASSWORD=test-secret-pass`, `NORISK_VIP_LOSS_RUB=3000`, чистая БД)*

#### 2.1. queue-search-cyrillic-yo-and-quick-signals

**File:** `tests/queue/queue-search-cyrillic-yo-and-quick-signals.spec.ts`

**Preconditions:** Обычный режим (`NORISK_VIP_LOSS_RUB=3000`), чистая БД, оператор авторизован. Загружен снимок за `2026-12-01` со следующими клиентами высокого риска (в рабочей группе и VIP):
- `acc_vip`: `display_name="ООО «Артём-Хост»"`, `email="artem@example.test"`, `phone="+7 911 555-01-01"`, активная услуга `price=10000.00` (ожидаемые потери `>= 3000 ₽`, когорта `vip_work`), `expires_at=2026-12-03`;
- `acc_exp3`: `display_name="ИП Вектор"`, `email="vector@example.test"`, `phone="+7 922 777-02-02"`, активная услуга `price=3500.00`, `expires_at=2026-12-04` (истекает `<= 3` дней от среза);
- `acc_susp`: `display_name="ЗАО Облако"`, `email="oblako@example.test"`, `phone="+7 933 888-03-03"`, услуга `status=suspended`, `price=2000.00`, `expires_at=2026-12-12`.

**Steps:**
  1. Открыть `/queue` и проверить отображение срока окончания в строках очереди.
    - expect: В строках очереди для клиентов отображается дата окончания основной услуги под риском (например, `03.12.2026`, `04.12.2026`, `12.12.2026`).
  2. В поле поиска `q` ввести запрос на кириллице с буквой «ё» (`Артём`), затем с заменой на «е» (`артем`) и в разном регистре (`АРТЁМ`), нажимая поиск / дожидаясь HTMX-обновления `#queue-table`.
    - expect: В обоих вариантах (`Артём` и `артем`) находится `ООО «Артём-Хост»` (`acc_vip`), остальные клиенты отфильтрованы; параметр `q=...` отражён в URL.
  3. Проверить поиск `q` по `external_id` (`acc_exp3`), по `email` (`oblako@example.test`) и по фрагменту телефона (`922 777`).
    - expect: По каждому типу идентификатора (ID, email, телефон) находится ровно соответствующий клиент.
  4. Проверить поиск со спецсимволами (`%`, `_`, `'`, несуществующая строка `неттакогоклиента`).
    - expect: Сервер не падает (HTTP `200 OK`), отображается корректное пустое состояние «Нет клиентов по текущему фильтру» с кнопкой сброса фильтров.
  5. Очистить поиск `q` и последовательно активировать быстрые фильтры `signal`:
     - `signal=suspended` («Приостановленные»);
     - `signal=expiring_3d` («Истекают ≤ 3 дн.»);
     - `signal=vip` («VIP-клиенты»).
    - expect: При `signal=suspended` в таблице остаётся только `ЗАО Облако` (`acc_susp`), URL содержит `signal=suspended`.
    - expect: При `signal=expiring_3d` остаются только клиенты с услугами, истекающими в пределах 3 дней от среза (`acc_vip` и `acc_exp3`), а `acc_susp` (`12.12.2026`) скрыт.
    - expect: При `signal=vip` в таблице остаётся только VIP-клиент `ООО «Артём-Хост»` (`acc_vip`, бейдж `VIP-клиенты`).
  6. Скомбинировать фильтр `signal=expiring_3d` с поиском `q=Вектор` и переключить сортировку.
    - expect: Параметры `signal` и `q` сохраняются в URL и скрытых полях формы; в таблице показан только `ИП Вектор` (`acc_exp3`).

#### 2.2. queue-quick-skip-oob-and-status-toggle

**File:** `tests/queue/queue-quick-skip-oob-and-status-toggle.spec.ts`

**Preconditions:** Обычный режим, чистая БД, оператор авторизован, загружен `docs/fixtures/snapshot_1.csv` (`as_of=2026-12-01`). В рабочей очереди 2 неотработанных клиента (`acc_101` и `acc_102`).

**Steps:**
  1. Открыть `/queue?tab=work&status=pending`.
    - expect: В таблице отображаются 2 строки (`acc_101` и `acc_102`).
    - expect: KPI «Осталось отработать» показывает `2` (прогресс `из 2 в работе · отработано 0`).
    - expect: В шапке отображается `#queue-header-cta` («Начать отработку →», `[data-testid="start-work-btn"]`) со ссылкой на первого неотработанного клиента (`acc_101`).
    - expect: В левом сайдбаре у пункта «Очередь» отображается бейдж `.ant-menu-badge` со значением `2`.
  2. Нажать кнопку быстрого пропуска «Пропустить» в первой строке (`acc_101`, `[data-testid="quick-skip-acc_101"]`).
    - expect: `POST /customers/{id}/actions` (`status=skipped`, `source=queue`) возвращает `200 OK` **без полной перезагрузки страницы**.
    - expect: Строка `acc_101` исчезает из видимого списка (так как активен фильтр `status=pending`), остаётся только `acc_102`.
    - expect: Через OOB-свап без перезагрузки: KPI «Осталось отработать» обновляется на `1` (`отработано 1`), ссылка `#queue-header-cta` («Начать отработку →») обновляется на карточку `acc_102`, а бейдж `.ant-menu-badge` в сайдбаре обновляется на `1`.
  3. Нажать «Пропустить» во второй оставшейся строке (`acc_102`).
    - expect: KPI «Осталось отработать» становится `0` (`отработано 2`), таблица переходит в пустое состояние отработанных, `#queue-header-cta` больше не содержит кнопку «Начать отработку →», а бейдж `.ant-menu-badge` в сайдбаре исчезает.
  4. Переключить фильтр статуса на `Все` (`/queue?tab=work&status=all`).
    - expect: Обе строки (`acc_101` и `acc_102`) снова видны со статусом «Пропущен» (`row-handled`), а вместо кнопки «Пропустить» в каждой строке отображается кнопка «Отменить».
  5. В строке `acc_101` нажать «Отменить» (`status=undone`).
    - expect: `POST /customers/{id}/actions` возвращает `200 OK`; без перезагрузки строка `acc_101` меняет статус на «Не отработан», кнопка в строке меняется обратно на «Пропустить», KPI «Осталось отработать» становится `1`, появляется кнопка `#queue-header-cta` («Начать отработку →» на `acc_101`), а в сайдбаре снова появляется бейдж `.ant-menu-badge` с `1`.

#### 2.3. queue-export-csv-bom-and-formula-injection

**File:** `tests/queue/queue-export-csv-bom-and-formula-injection.spec.ts`

**Preconditions:** Обычный режим, чистая БД, оператор авторизован. Загружен снимок за `2026-12-01` с клиентами высокого риска:
- `acc_inj1`: `display_name="=CMD|'/C calc'!A0"`, `email="inj1@example.test"`, `phone="+7 900 111-22-33"`, `plan_name="+SUM(1,2)"`, `price=5000.00`, `expires_at=2026-12-02`, `auto_prolong=0`;
- `acc_inj2`: `display_name="@evil_macro"`, `plan_name="-2+3"`, `price=4500.00`, `expires_at=2026-12-03`, `auto_prolong=0`;
- `acc_normal`: `display_name="ООО «Безопасный»"`, `price=4000.00`, `expires_at=2026-12-03`, `auto_prolong=0` (будет обезличен до экспорта для проверки исключения `erased_at`).

**Steps:**
  1. Обезличить `acc_normal` через форму 152-ФЗ (подтверждение `УДАЛИТЬ`).
  2. На `/queue?tab=work` нажать кнопку/ссылку экспорта CSV (либо выполнить переход/запрос `GET /queue/export.csv?tab=work` с активной сессией и текущим фильтром, например `q=CMD` и без фильтра).
    - expect: Ответ имеет статус `200 OK`, заголовок `Content-Type` содержит `text/csv`, `Content-Disposition` указывает вложение `.csv`.
    - expect: Сырые байты тела ответа начинаются строго с UTF-8 BOM (`0xEF 0xBB 0xBF`).
    - expect: Обезличенный клиент `acc_normal` отсутствует в выгруженном CSV.
    - expect: Все опасные формульные значения в ячейках нейтрализованы префиксом одинарной кавычки `'`: `"'=CMD|'/C calc'!A0"`, `"'+SUM(1,2)"`, `"'@evil_macro"`, `"'-2+3"`.
    - expect: При применении фильтра на `/queue` (например, `q=evil_macro`) и скачивании `/queue/export.csv?tab=work&q=evil_macro` в CSV попадает только отфильтрованный клиент `acc_inj2`.

---

### 3. Карточка клиента `/customers/{id}`: контакты, черновик, `reason_tag`, конвейер и 152-ФЗ

**Seed:** `tests/seed.spec.ts` *(обычный режим `NORISK_DEMO_MODE=false`, `NORISK_ADMIN_PASSWORD=test-secret-pass`, `NORISK_BILLING_ACCOUNT_URL=https://billing.example.test/billmgr?func=client.edit&id={account_id}`, чистая БД)*

#### 3.1. customer-card-contacts-billing-link-and-clipboard

**File:** `tests/customer/customer-card-contacts-billing-link-and-clipboard.spec.ts`

**Preconditions:** Сервер запущен с `NORISK_BILLING_ACCOUNT_URL=https://billing.example.test/billmgr?func=client.edit&id={account_id}`. Загружен снимок, где у клиента `acc_101` заполнены `display_name="ООО Альфа"`, `email="alpha@example.test"`, `phone="+7 900 123-45-67"`, клиент в когорте `work`.

**Steps:**
  1. Открыть карточку клиента `acc_101` (`/customers/{id}`).
    - expect: Телефон отображается в виде кликабельной ссылки `<a href="tel:+79001234567">` (или нормализованного `tel:`).
    - expect: Email отображается в виде кликабельной ссылки `<a href="mailto:alpha@example.test">`.
    - expect: Кнопка `[data-testid="billing-account-link"]` («Открыть в BILLmanager ↗») присутствует, имеет `href="https://billing.example.test/billmgr?func=client.edit&id=acc_101"`, `target="_blank"` и `rel="noopener noreferrer"`.
  2. Нажать кнопку копирования телефона/email и кнопку копирования черновика.
    - expect: В первом случае обновляется `#meta-copy-status`, во втором — `#copy-status` (`[data-testid="copy-status"]`), оба сообщают об успешном копировании (либо HTTP-fallback без ошибок JS и без блокировки интерфейса).

#### 3.2. customer-draft-mode-switch-edit-and-mailto-sync

**File:** `tests/customer/customer-draft-mode-switch-edit-and-mailto-sync.spec.ts`

**Preconditions:** Обычный режим, чистая БД, загружен снимок с клиентом `acc_101` в `work` с заполненным `email="alpha@example.test"` и услугой `VPS Pro`.

**Steps:**
  1. Открыть карточку `acc_101` (`/customers/{id}`) и проверить блок черновика `[data-testid="draft-section"]`.
    - expect: Поле `#draft-text` (`textarea`) доступно для редактирования (не имеет атрибута `readonly` / `disabled`).
    - expect: Присутствует переключатель формата черновика: «Короткий (тикет / чат)» и «Письмо (email)».
  2. Переключить формат на «Короткий (тикет / чат)», затем обратно на «Письмо (email)».
    - expect: Содержимое `#draft-text` меняется в зависимости от выбранного режима (короткий вариант лаконичен для тикета/чата, вариант письма содержит полный развёрнутый шаблон с приветствием и уточнением).
    - expect: Ссылка «Написать» (`[data-testid="mailto-draft-link"]`) обновляет свой `href` (`mailto:alpha@example.test?...&body=...`) в соответствии с активным текстом черновика.
  3. Вручную отредактировать текст в `#draft-text` (добавить в конец строку `Спецпредложение: скидка 10% при оплате до пятницы.`).
    - expect: Пользовательский текст сохраняется в `#draft-text`, а `href` ссылки `[data-testid="mailto-draft-link"]` синхронно обновляется и в query-параметре `body=` содержит URL-кодированную фразу `Спецпредложение: скидка 10% при оплате до пятницы.`.

#### 3.3. customer-unified-action-form-reason-tag-and-pipeline

**File:** `tests/customer/customer-unified-action-form-reason-tag-and-pipeline.spec.ts`

**Preconditions:** Обычный режим, чистая БД, загружен снимок с 2 неотработанными клиентами в `work` (`acc_101` и `acc_102`). Оператор открывает `/queue?tab=work&status=pending&min_loss=100&sort=risk_desc` и переходит в карточку `acc_101`.

**Steps:**
  1. Проверить ссылку «Вернуться в очередь» в хлебных крошках карточки `acc_101`.
    - expect: Ссылка «Вернуться в очередь» сохраняет контекст параметров очереди (`tab=work`, `status=pending`, `min_loss=100`, `sort=risk_desc`).
  2. В единой форме `#action-panel` выбрать тег причины `reason_tag` = `price` («Цена / дорого»), ввести заметку `Клиент сравнивает тариф с другим хостингом` и нажать кнопку **«Пропустить»** (`[data-testid="mark-skipped-btn"]`).
    - expect: `POST /customers/{id}/actions` возвращает HTTP `200 OK` с `status=skipped`, `reason_tag=price` и `note`.
    - expect: В `#action-panel` статус меняется на «Пропущен», а в «История действий» отображаются статус `Пропущен`, `Причина: Цена / дорого` и текст заметки `Клиент сравнивает тариф с другим хостингом`.
  3. Нажать «Отменить отметку» (`[data-testid="mark-undone-btn"]`).
    - expect: Статус возвращается в «Не отработан», в истории появляется запись `Отменено`.
  4. *(Негативный кейс)* Подменить значение селекта `reason_tag` на недопустимое `invalid_tag` и отправить форму.
    - expect: `POST /customers/{id}/actions` возвращает HTTP `400 Bad Request`; в `#action-panel` отображается сообщение об ошибке «Недопустимый тег причины.», кнопки и история действий остаются в рабочем состоянии.
  5. Выбрать валидный `reason_tag` = `will_renew` («Планирует продлить»), ввести заметку `Оплатит до конца недели` и нажать кнопку быстрого конвейера **«Отметить и к следующему →»**.
    - expect: Действие `contacted` с `reason_tag=will_renew` и заметкой сохраняется на сервере, и браузер переходит напрямую на карточку следующего неотработанного клиента `acc_102` (с сохранением контекста очереди в URL и ссылке «Вернуться в очередь»).
  6. Вернуться в карточку `acc_101` и проверить «История действий».
    - expect: Последняя запись — `Связались`, `Причина: Планирует продлить`, заметка `Оплатит до конца недели`.

#### 3.4. customer-loyalty-factor-and-snapshot-2-score-consistency

**File:** `tests/customer/customer-loyalty-factor-and-snapshot-2-score-consistency.spec.ts`

**Preconditions:** Обычный режим, чистая БД, оператор авторизован. Подготовлена последовательность снимков для клиента `acc_loyal` (услуга `srv_l1` продлевается 3 раза между снимками `2026-10-01` → `2026-10-20` → `2026-11-10` → `2026-12-01` без единого ухода, при этом на снимке `2026-12-01` услуга имеет истекающий срок и отключённое автопродление, так что без фактора лояльности скор выше, а с историей `>= 3` продлений за 120 дней срабатывает модификатор `loyal_renewal_history = -10`).

**Steps:**
  1. Загрузить последовательность снимков (`2026-10-01`, `2026-10-20`, `2026-11-10`, `2026-12-01`) на `/import`.
    - expect: Все снимки успешно импортируются (`200 OK`), зафиксировано `>= 3` событий `renewed` для `acc_loyal` без `churned`.
  2. Открыть `/queue` (проверить нужную вкладку — `work` или `low_risk`, в зависимости от итогового балла `acc_loyal`) и зафиксировать числовое значение риска `acc_loyal` в таблице очереди.
  3. Открыть карточку `acc_loyal` (`/customers/{id}`).
    - expect: Значение риска в карточке (`[data-testid="customer-risk-score"]`) **строго совпадает** со значением риска этого клиента в таблице `/queue` после последнего (2-го/очередного) снимка.
    - expect: В блоке «Ключевые факторы риска» (`[data-testid="top-factors"]`) для фактора «регулярно продлевает услуги» отображается точный бейдж **`-10`** (ни в коем случае не `+-10`).

#### 3.5. customer-152fz-erase-udali-clears-phone

**File:** `tests/customer/customer-152fz-erase-udali-clears-phone.spec.ts`

**Preconditions:** Обычный режим, чистая БД, выполнен цикл `snapshot_1.csv` (с заполненным `phone="+7 900 555-44-33"` у `acc_101`) → `acc_101` отмечен `contacted` с `reason_tag=price` и заметкой `Тестовая ПДн заметка` → загружен `snapshot_2.csv`.

**Steps:**
  1. Открыть карточку `acc_101`, запомнить её URL (`/customers/{id}`).
  2. В форме «152-ФЗ: Обезличить ПДн» ввести старое/неверное слово `DELETE` (или `удалить` в нижнем регистре) и нажать «Обезличить ПДн».
    - expect: `POST /customers/{id}/erase` возвращает HTTP `400 Bad Request`.
    - expect: В `#erase-result` отображается ошибка «Для подтверждения обезличивания введите ровно УДАЛИТЬ.», клиент остаётся в системе.
  3. Ввести точное подтверждение **`УДАЛИТЬ`** и нажать «Обезличить ПДн».
    - expect: Происходит редирект на `/queue?erased=1` с зелёным баннером `[data-testid="erased-flash"]` («Обезличивание по 152-ФЗ выполнено»).
  4. Перейти по запомненному URL `/customers/{id}`.
    - expect: Сервер возвращает HTTP `404 Not Found` и страницу «Клиент не найден».
    - expect: В DOM ответа строго **0 вхождений** `ООО Альфа`, `alpha@example.test`, `+7 900 555-44-33`, `acc_101` и `Тестовая ПДн заметка`.
  5. На `/queue` выполнить поиск по телефону `q=555-44-33` и запросить `/queue/export.csv`.
    - expect: Обезличенный клиент не находится поиском и не присутствует в CSV-экспорте.
  6. Открыть `/report`.
    - expect: Агрегаты продлений и обезличенная строка причины `Цена / дорого` в `reason-breakdown-table` сохранены (без ПДн и без заметок).

---

### 4. Отчёт `/report`: таблица «Причины обращений и потерь» (`reason-breakdown-table`) и демо-цикл

**Seed:** `tests/seed.spec.ts`

#### 4.1. report-reason-breakdown-demo-cycle-and-undone

**File:** `tests/report/report-reason-breakdown-demo-cycle-and-undone.spec.ts`

**Preconditions:** Сервер запущен в режиме `public_demo` (`NORISK_DEMO_MODE=true`, `NORISK_PUBLIC_LANDING=true`, `NORISK_DEMO_AUTOSEED=true`) на чистой БД.

**Steps:**
  1. Открыть `/` и нажать «Открыть живое демо в 1 клик» (`POST /demo/start`) → попадание в `/queue` Дня 1.
  2. Открыть карточку первого клиента рабочей очереди, выбрать `reason_tag = competitor` («Переход к конкуренту»), нажать «Отметить контакт», затем сразу нажать «Отменить отметку» (`undone`).
    - expect: Последнее действие клиента имеет статус `undone`; ошибочно проставленный тег `competitor` аннулирован и не должен учитываться в отчёте как актуальная причина.
  3. Перейти в `/report` и нажать кнопку «Прокрутить 7 дней (День 8) и рассчитать отчёт» (`[data-testid="demo-advance-btn"]`).
    - expect: `POST /demo/advance` завершается успешно (`303 → /report`).
    - expect: На странице `/report` видна секция `[data-testid="reason-breakdown-section"]` с заголовком «Причины обращений и потерь» и таблица `[data-testid="reason-breakdown-table"]`.
    - expect: В `tbody` таблицы `[data-testid="reason-breakdown-table"]` присутствует **`>= 3` строк** с причинами.
    - expect: Ошибочно отмеченная и отменённая через `undone` причина у данного клиента не искажает счётчики таблицы (если причина `competitor` не использована у других клиентов в демо — строка `Переход к конкуренту` отсутствует; если использована у других — счётчик учитывает только их).

#### 4.2. report-reason-breakdown-monthly-lost-mrr-and-undone-cleanup

**File:** `tests/report/report-reason-breakdown-monthly-lost-mrr-and-undone-cleanup.spec.ts`

**Preconditions:** Обычный режим (`NORISK_DEMO_MODE=false`), чистая БД, оператор авторизован. Подготовлены 2 снимка:
- Снимок 1 (`2026-12-01`):
  - `acc_yr` (попадёт в `work`): годовая услуга `payment_term=year`, `price=12000.00` (месячный MRR = `1 000,00 ₽`), `expires_at=2026-12-03`, `auto_prolong=0`;
  - `acc_mo` (попадёт в `work`): месячная услуга `payment_term=month`, `price=2500.00`, `expires_at=2026-12-03`, `auto_prolong=0`;
  - (при необходимости дополнительные клиенты, чтобы `acc_yr` и `acc_mo` распределились в `work`).
- Снимок 2 (`2026-12-08`): услуга `acc_yr` ушла (`status=deleted`), услуга `acc_mo` продлилась (`expires_at=2027-01-03`).

**Steps:**
  1. Загрузить Снимок 1 (`2026-12-01`).
  2. В карточке `acc_yr` выбрать `reason_tag = price` («Цена / дорого») и нажать «Отметить контакт».
  3. В карточке `acc_mo` выбрать `reason_tag = payment_failed` («Ошибка оплаты / карты»), нажать «Отметить контакт», затем нажать «Отменить отметку» (`undone`).
  4. Загрузить Снимок 2 (`2026-12-08`) и перейти на `/report`.
    - expect: В таблице `[data-testid="reason-breakdown-table"]` присутствует строка `Цена / дорого`: Клиентов = `1`, Ушли = `1`, колонка «Потери MRR» показывает фактические потери **в месяц** ушедшей услуги — **`1 000,00 ₽`** (а НЕ годовой платёж `12 000,00 ₽`).
    - expect: Строка `Ошибка оплаты / карты` (`acc_mo`, отменённая через `undone`) отсутствует в таблице (а при продлении в любом случае не даёт потерь MRR).

---

### 5. Публичный лендинг, SEO & GEO и CSP-гигиена

**Seed:** `tests/seed.spec.ts` *(публичный демо-режим `NORISK_PUBLIC_LANDING=true`, `NORISK_DEMO_MODE=true`, `NORISK_DEMO_AUTOSEED=true`, задан `NORISK_TRUSTED_ORIGINS=<serverUrl>`)*

#### 5.1. public-landing-seo-jsonld-and-csp-hygiene

**File:** `tests/seo-geo/public-landing-seo-jsonld-and-csp-hygiene.spec.ts`

**Preconditions:** Сервер запущен в режиме `public_demo` с заданным `NORISK_TRUSTED_ORIGINS` (равным `serverUrl`). Подключены слушатели `pageerror`, `console`, `securitypolicyviolation`.

**Steps:**
  1. Открыть корневой URL `/` (неавторизованный пользователь).
    - expect: HTTP-статус `200 OK`, URL остаётся `/`.
    - expect: В `<head>` присутствует `<link rel="canonical">` с `href` вида `<origin>/` (ровно корень сайта с завершающим `/`).
    - expect: В `<head>` присутствует `<meta name="twitter:card" content="summary_large_image">` и мета-теги OpenGraph (`og:title`, `og:description`, `og:url`).
    - expect: В DOM присутствует тег `<script type="application/ld+json">`, содержимое которого успешно парсится через `JSON.parse()` и содержит массив `@graph` с сущностями всех 4 типов `@type`: `Organization`, `WebSite`, `SoftwareApplication`, `FAQPage`.
  2. Открыть URL `/landing`.
    - expect: HTTP-статус `200 OK`.
    - expect: `<link rel="canonical">` на `/landing` также указывает на канонический корень `<origin>/` (НЕ на `/landing`), присутствуют `twitter:card="summary_large_image"` и валидный JSON-LD `@graph` (`Organization`, `WebSite`, `SoftwareApplication`, `FAQPage`).
  3. Проверить состояние консоли, CSP и заголовков после загрузки `/` и `/landing`.
    - expect: Строго `0` необработанных JS-ошибок (`pageerror`), строго `0` ошибок консоли (`console.error`) и строго `0` нарушений политики безопасности контента (`securitypolicyviolation`, несмотря на строгий заголовок `Content-Security-Policy` с `script-src 'self'`).

#### 5.2. landing-comparison-table-responsive-1440-and-390

**File:** `tests/seo-geo/landing-comparison-table-responsive-1440-and-390.spec.ts`

**Preconditions:** Сервер запущен в режиме `public_demo`.

**Steps:**
  1. Установить viewport `1440×900` (desktop) и открыть `/`.
    - expect: Секция `#comparison` с заголовком «NoRisk и встроенный BI BILLmanager 6» и таблицей сравнения видна и корректно свёрстана (колонки читаемы, нет наложений).
    - expect: Отсутствует горизонтальный скролл документа: `document.documentElement.scrollWidth <= window.innerWidth` (`<= 1440`).
  2. Установить viewport `390×844` (mobile) и прокрутить к секции `#comparison`.
    - expect: Секция `#comparison` и её таблица (или адаптивная прокрутка внутри контейнера таблицы) отображаются корректно без обрезания и наложения текста.
    - expect: Отсутствует горизонтальный скролл документа: `document.documentElement.scrollWidth <= window.innerWidth` (`<= 390`).

#### 5.3. seo-geo-endpoints-llms-sitemap-and-noindex

**File:** `tests/seo-geo/seo-geo-endpoints-llms-sitemap-and-noindex.spec.ts`

**Preconditions:** Сервер запущен в режиме `public_demo` с заданным `NORISK_TRUSTED_ORIGINS` (равным `serverUrl`).

**Steps:**
  1. Выполнить `GET /llms.txt`.
    - expect: HTTP `200 OK`, `Content-Type` содержит `text/plain; charset=utf-8`.
    - expect: Тело ответа непустое и содержит структурированное описание NoRisk, целевую аудиторию, функциональность и ссылки.
  2. Выполнить `GET /sitemap.xml`.
    - expect: HTTP `200 OK`, `Content-Type` содержит `application/xml`.
    - expect: Валидный XML (`urlset`) содержит канонический `<loc><origin>/</loc>` и правовые документы, но **строго НЕ содержит** `/landing`.
  3. Выполнить `GET /login` (как в режиме `public_demo`, так и в `standard` режиме).
    - expect: HTTP `200 OK`.
    - expect: HTTP-заголовок ответа `X-Robots-Tag` присутствует и содержит `noindex, nofollow`.
