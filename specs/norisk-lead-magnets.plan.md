# NoRisk Lead Magnets Test Plan

## Application Overview

Набор E2E-сценариев для новых локальных лид-магнитов **NoRisk**, работающих целиком в браузере без отправки пользовательских или клиентских данных на сервер (требования 152-ФЗ и строгой CSP):
- **Калькулятор потерь от «тихого оттока VPS» (`#calculator`)** на публичном лендинге `/` (`web/templates/landing.html`, `web/static/churn-calc.js`): мгновенный клиентский пересчёт месячных/годовых потерь, адресуемого «тихого» риска и ориентировочного диапазона удержания (10–25%) при изменении 4 параметров (`clients`, `avg_mrr`, `churn_pct`, `silent_share_pct`);
- **Локальный валидатор CSV BILLmanager 6 (`/tools/csv-check`)** (`web/templates/tools_csv_check.html`, `web/static/csv-validator.js`): локальный разбор CSV в памяти браузера через `File.arrayBuffer()`, автоопределение кодировки (`UTF-8` / `Windows-1251`) и разделителя (`,` / `;`), поддержка единого и раздельного формата (`services.csv` + `clients.csv`), 5-колоночного режима «Только сроки и статусы», пропуск промежуточных статусов заказов, отображение структурированной таблицы ошибок без вывода сырых ПДн на экран и скачивание чистых синтетических шаблонов (`web/static/templates/billmanager-services-template.csv`, `web/static/templates/billmanager-clients-template.csv`).

## Test Environment & Isolation Rules

- **Независимость сценариев:** каждый сценарий выполняется в чистом изолированном контексте браузера (`browser.newContext()`) против свежего экземпляра сервера (`serverUrl` из `tests/fixtures.ts`) с отдельной временной БД SQLite.
- **Режим запуска сервера:**
  - `public_demo` (для всех основных сценариев): `NORISK_DEMO_MODE=true`, `NORISK_PUBLIC_LANDING=true`, `NORISK_DEMO_AUTOSEED=true`, `NORISK_COOKIE_SECURE=false`.
  - `standard` (для сценария проверки недоступности `/tools/csv-check` в закрытом контуре): `NORISK_DEMO_MODE=false`, `NORISK_PUBLIC_LANDING=false` (по умолчанию), `NORISK_ADMIN_PASSWORD=test-secret-pass`.
- **Контроль ошибок браузера и сети:**
  - Во всех сценариях строго `0` `pageerror`, `0` нарушений CSP (`securitypolicyviolation`) и `0` `console.error` (включая сценарии с битым CSV — ошибки формата обрабатываются внутри JS и не должны порождать консольных ошибок).
  - На страницах `/` и `/tools/csv-check` все запросы выполняются только к `origin` самого сервера (`serverUrl`) — `0` внешних запросов на сторонние домены и `0` inline `<script>` (исключая `<script type="application/ld+json">`).
  - После полной загрузки страницы `/` или `/tools/csv-check` любые действия в `#calculator` и загрузка/смена файлов в `/tools/csv-check` выполняют **0 сетевых запросов** (`fetch`, `XHR` и любых других).
- **Примечание по форматированию чисел:** `churn-calc.js` форматирует суммы через `toLocaleString('ru-RU')` (с неразрывным пробелом `\u00A0` в качестве разделителя тысяч); при проверке в Playwright (`toContainText` / `toHaveText` с регулярными выражениями вроде `/165[\s\u00a0]000 ₽\/мес/`) учитывать нормализацию пробелов.

---

## Test Scenarios

### 1. Калькулятор потерь `#calculator` на `/` (живой пересчёт, граничные значения, 0 сетевых запросов)

**Seed:** `tests/seed.spec.ts` *(запуск фикстуры в режиме `public_demo`, `NORISK_PUBLIC_LANDING=true`)*

#### 1.1. calculator-live-recalculation-and-zero-network

**File:** `tests/lead-magnets.spec.ts` (секция `1. Калькулятор потерь #calculator на /`)

**Preconditions:** Сервер запущен в режиме `public_demo`. Открыт новый контекст браузера; включён сборщик всех сетевых запросов, консольных сообщений, `pageerror` и `securitypolicyviolation`.

**Steps:**
  1. Открыть `/` и прокрутить до секции `#calculator` (`[data-testid="churn-calculator"]`), дождаться завершения первичной загрузки страницы.
    - expect: На экране видны 4 поля ввода (`[data-testid="calc-clients"]`, `[data-testid="calc-avg-mrr"]`, `[data-testid="calc-churn-pct"]`, `[data-testid="calc-silent-share-pct"]`) со значениями по умолчанию `800`, `1200`, `4`, `50`.
    - expect: После инициализации `churn-calc.js` отображаются корректно рассчитанные стартовые показатели:
      - `[data-testid="calc-monthly-loss"]`: `38 400 ₽/мес` (`800 * 1200 * 4%`);
      - `[data-testid="calc-annual-loss"]`: `460 800 ₽/год` (`38 400 * 12`);
      - `[data-testid="calc-addressable-risk"]`: `19 200 ₽/мес` (`38 400 * 50%`);
      - `[data-testid="calc-addressable-annual"]`: `230 400 ₽/год при текущей доле «тихого» оттока`;
      - `[data-testid="calc-retention-range"]`: `1 920 – 4 800 ₽/мес` (`10%–25%` от `19 200`);
      - `[data-testid="calc-retention-annual-range"]`: `23 040 ₽ – 57 600 ₽/год (10–25% от адресуемого риска)`.
  2. Сбросить счётчик сетевых запросов (зафиксировать текущее количество после `networkidle`) и последовательно изменить значения всех четырёх полей:
     - `calc-clients` → `1500`;
     - `calc-avg-mrr` → `2000`;
     - `calc-churn-pct` → `5.5`;
     - `calc-silent-share-pct` → `40`.
    - expect: Каждый ввод пересчитывает карточки мгновенно без перезагрузки страницы и нажатия кнопок.
    - expect: Итоговые значения совпадают с независимым ручным расчётом:
      - общие потери в месяц = `1500 * 2000 * 0.055 = 165 000 ₽/мес`;
      - общие потери в год = `165 000 * 12 = 1 980 000 ₽/год`;
      - адресуемый риск = `165 000 * 0.40 = 66 000 ₽/мес` и `792 000 ₽/год при текущей доле «тихого» оттока`;
      - ориентир удержания (10–25%) = `6 600 ₽ – 16 500 ₽/мес` и `79 200 ₽ – 198 000 ₽/год (10–25% от адресуемого риска)`.
    - expect: За время всех изменений в `#calculator` отправлено ровно **0 сетевых запросов** (нет `fetch`, XHR, навигаций или обращений к серверу).
  3. Ввести дробные и некруглые значения для проверки округления: `calc-clients = 250`, `calc-avg-mrr = 990`, `calc-churn-pct = 3.2`, `calc-silent-share-pct = 65`.
    - expect: Расчёт соответствует ручной проверке с округлением до целого рубля:
      - `250 * 990 * 0.032 = 7 920 ₽/мес`, `95 040 ₽/год`;
      - `7 920 * 0.65 = 5 148 ₽/мес`, `61 776 ₽/год`;
      - `10%–25%` от `5 148` = `514.8 -> 515 ₽` и `1 287 ₽` (`515 ₽ – 1 287 ₽/мес`);
      - `10%–25%` от `61 776` = `6 177.6 -> 6 178 ₽` и `15 444 ₽` (`6 178 ₽ – 15 444 ₽/год (10–25% от адресуемого риска)`).
    - expect: Сетевые запросы по-прежнему `0`, `console.error = 0`.
  4. Нажать на ссылку `[data-testid="landing-csv-check-link"]` («Проверить свой CSV локально»).
    - expect: Происходит переход на `/tools/csv-check`, заголовок `Локальный валидатор CSV BILLmanager 6` видим.

#### 1.2. calculator-boundary-and-invalid-inputs

**File:** `tests/lead-magnets.spec.ts` (секция `1. Калькулятор потерь #calculator на /`)

**Preconditions:** Сервер запущен в режиме `public_demo`, открыта страница `/`, фокус на секции `#calculator`.

**Steps:**
  1. Очистить поле `calc-clients` (пустая строка `""`), затем ввести `0` в `calc-clients`.
    - expect: В обоих случаях (`""` и `0`) все 6 расчётных полей показывают `0`: `0 ₽/мес`, `0 ₽/год`, `0 ₽/мес`, `0 ₽/год ...`, `0 ₽ – 0 ₽/мес`, `0 ₽ – 0 ₽/год ...` — без `NaN`, `Infinity` и ошибок консоли.
  2. Восстановить `calc-clients = 800`, `calc-avg-mrr = 1200`, `calc-churn-pct = 4`, а в `calc-silent-share-pct` ввести `0`.
    - expect: Общие потери сохраняются (`38 400 ₽/мес`, `460 800 ₽/год`), а адресуемый риск и ориентир удержания равны `0 ₽/мес` и `0 ₽ – 0 ₽/мес`.
  3. Проверить отрицательный ввод через событие `input` (например, `-100` в `calc-avg-mrr` при `calc-clients = 800`).
    - expect: Отрицательное значение не допускается в расчёт (приводится к `0`), итоговые потери равны `0 ₽/мес`, отрицательных сумм на экране нет.
  4. Проверить сверхбольшие значения и ограничение верхними границами (`max`):
     - `calc-clients` → `20000000` (выше `max=10000000`);
     - `calc-avg-mrr` → `1000`;
     - `calc-churn-pct` → `150` (выше `max=100`);
     - `calc-silent-share-pct` → `120` (выше `max=100`).
    - expect: В расчёте применяются верхние границы (`clients=10 000 000`, `churn_pct=100`, `silent_share_pct=100`):
      - `[data-testid="calc-monthly-loss"]`: `10 000 000 000 ₽/мес`;
      - `[data-testid="calc-annual-loss"]`: `120 000 000 000 ₽/год`;
      - `[data-testid="calc-addressable-risk"]`: `10 000 000 000 ₽/мес`;
      - `[data-testid="calc-retention-range"]`: `1 000 000 000 ₽ – 2 500 000 000 ₽/мес`.
    - expect: `0` `pageerror`, `0` `console.error`, `0` сетевых запросов после загрузки страницы.

---

### 2. Локальный валидатор `/tools/csv-check` (UTF-8, Windows-1251, 152-ФЗ, 0 сетевых запросов)

**Seed:** `tests/seed.spec.ts` *(режим `public_demo`, `NORISK_PUBLIC_LANDING=true`)*

#### 2.1. csv-check-valid-utf8-templates-and-zero-network

**File:** `tests/lead-magnets.spec.ts` (секция `2. Локальный валидатор /tools/csv-check`)

**Preconditions:** Сервер запущен в режиме `public_demo`. Страница `/tools/csv-check` открыта, дождались `networkidle`, зафиксирован базовый список сетевых запросов.

**Steps:**
  1. Загрузить эталонный файл `web/static/templates/billmanager-services-template.csv` в input `[data-testid="csv-file-input"]`.
    - expect: Контейнер результатов `#csv-results-wrap` становится видимым (`hidden` снят), а таблица ошибок `#csv-errors-wrap` остаётся скрытой.
    - expect: В `#csv-check-file-meta` отображается имя файла `billmanager-services-template.csv` и размер (`527 Б`).
    - expect: Статус `[data-testid="csv-validation-status"]` имеет класс `alert-success` и заголовок `Файл готов к импорту в NoRisk`.
    - expect: Сводка `[data-testid="csv-summary"]` отображает:
      - Кодировка: `UTF-8`;
      - Разделитель: `Запятая (,)`;
      - Строк услуг: `5`;
      - Уникальных клиентов: `5`;
      - Режим скоринга: `Полный скоринг (с балансом или автопродлением)`;
      - Распознанные колонки: `account_id, auto_prolong, created_at, expires_at, payment_term, plan_name, price, service_id, status`.
  2. Раскрыть блок `<details>` («Выгрузка из BILLmanager 6 двумя файлами? Добавить файл клиентов...») и загрузить `web/static/templates/billmanager-clients-template.csv` в `[data-testid="clients-csv-file-input"]`.
    - expect: Статус `[data-testid="csv-validation-status"]` остаётся успешным (`Файл готов к импорту в NoRisk`).
    - expect: В сводке `[data-testid="csv-summary"]` появляется строка `Доп. файл клиентов (clients.csv)` со значением `Корректен (5 клиентов, UTF-8)`.
    - expect: В `#clients-csv-check-meta` отображается `billmanager-clients-template.csv`.
  3. Проверить журнал сетевых запросов, зарегистрированный с момента окончания загрузки страницы перед шагом 1.
    - expect: За время загрузки и валидации обоих CSV-файлов браузер выполнил ровно **0 сетевых запросов** (`fetch`, XHR, формы не отправлялись).
    - expect: В `console.error`, `pageerror` и `securitypolicyviolation` — ровно `0` событий.

#### 2.2. csv-check-windows1251-semicolon-5col-mode

**File:** `tests/lead-magnets.spec.ts` (секция `2. Локальный валидатор /tools/csv-check`)

**Preconditions:** Сервер запущен в режиме `public_demo`, открыта страница `/tools/csv-check`, зафиксирован счётчик сетевых запросов после загрузки страницы. В тестовом контексте сформирован буфер/временный CSV-файл в кодировке **Windows-1251** с разделителем `;` и русскими заголовками/статусами (только 5 обязательных колонок, без `balance` и `auto_prolong`), содержащий 2 валидные услуги и 1 строку с промежуточным статусом заказа без даты окончания:
- `Код клиента;ID услуги;Цена;Дата окончания;Статус`
- `acc_w1;srv_w1;1500,00;05.12.2026;Активна`
- `acc_w2;srv_w2;2400,50;10.12.2026;Приостановлена`
- `acc_w3;srv_w3;900,00;;Ожидает оплаты`

**Steps:**
  1. Загрузить сформированный Windows-1251 файл в `[data-testid="csv-file-input"]`.
    - expect: В `[data-testid="csv-validation-status"]` отображается успех (`alert-success`): заголовок `Файл готов к импорту в NoRisk` и описание про определение 5-колоночного режима `«Только сроки и статусы» (без баланса и автопродления)`.
    - expect: В сводке `[data-testid="csv-summary"]` отображаются:
      - Кодировка: `Windows-1251`;
      - Разделитель: `Точка с запятой (;)`;
      - Строк услуг: `2`;
      - Уникальных клиентов: `2`;
      - Пропущено промежуточных заказов: `1`;
      - Режим скоринга: `Только сроки и статусы (5-колоночный режим)`;
      - Распознанные колонки: `account_id, expires_at, price, service_id, status`.
    - expect: Таблица ошибок `#csv-errors-wrap` остаётся скрытой.
    - expect: Сетевых запросов во время разбора файла — **0**.
  2. *(Краевой случай переключения единиц цены)* Изменить селект `#csv-check-unit` с `rub` («Рубли (по умолчанию)») на `minor` («Копейки»).
    - expect: Валидация перезапускается автоматически без повторного выбора файла (и без сетевых запросов); так как в файле цена `1500,00` и `2400,50` содержит ненулевую дробную часть (`.50`), появляется ошибка по колонке `price` с кодом `invalid_number` (`для копеек дробная часть не допускается`).

#### 2.3. csv-check-invalid-csv-pii-redaction-152fz

**File:** `tests/lead-magnets.spec.ts` (секция `2. Локальный валидатор /tools/csv-check`)

**Preconditions:** Сервер запущен в режиме `public_demo`, открыта страница `/tools/csv-check`, зафиксирован базовый уровень сетевых запросов. Подготовлен битый CSV-файл, содержащий реальные по формату тестовые ПДн внутри ячеек и ошибки как в обычных полях, так и в ПДн-полях (конфликт `email`/`phone` в рамках одного `account_id`):
- заголовок: `account_id,service_id,price,expires_at,status,email,phone,display_name`
- строка 2: `acc_bad1,srv_bad1,1000,2026-12-05,unknown_state,secret-user@example.test,+79991112233,Иван Секретов` (ошибка статуса `invalid_status`)
- строка 3: `acc_bad1,srv_bad1,-50,not-a-date,active,conflict-mail@example.test,+79994445566,Петр Тестов` (дубликат `srv_bad1`, отрицательная цена `-50`, неверная дата `not-a-date`, а также при отдельной валидной строке — конфликт ПДн)
- строка 4: `acc_bad1,srv_bad2,500,2026-12-10,active,conflict-mail@example.test,+79994445566,Петр Тестов` (строка 2 не попала в `accountsMap` из-за ошибки статуса, поэтому для проверки конфликта ПДн-колонок также добавить строку 5 с тем же `acc_bad1`, `srv_bad3`, другим `email="leak-check@example.test"`, другим `phone="+79990009988"`, другим `display_name="Анна Конфликтова"`).

**Steps:**
  1. Загрузить битый CSV с ПДн в `[data-testid="csv-file-input"]`.
    - expect: Статус `[data-testid="csv-validation-status"]` имеет класс `alert-error` и отображает заголовок `Найдены ошибки формата (...)` с сообщением `(данные не покидали браузер)`.
    - expect: Блок `#csv-errors-wrap` и таблица `[data-testid="csv-errors-table"]` видимы и содержат структурированные ошибки по номерам строк, каноническим именам колонок и кодам:
      - строка `2`, колонка `status`, код `invalid_status`, описание `неизвестный статус услуги`;
      - строка `3`, колонка `service_id`, код `duplicate_service_id`, описание `дубликат идентификатора услуги в файле`;
      - строка `3`, колонка `price`, код `negative_value`, описание `значение не может быть отрицательным`;
      - строка `3`, колонка `expires_at`, код `invalid_date`, описание `некорректный формат даты окончания услуги`;
      - строка `5`, колонка `email` (или первая сработавшая колонка конфликта `account_field_conflict`), описание без подстановки содержимого ячейки.
  2. Проверить весь видимый текст и HTML-разметку страницы (`document.body.innerText` и `document.body.innerHTML`), а также локальное хранилище (`localStorage`, `sessionStorage`).
    - expect: Ни одна из сырых ПДн из ячеек CSV (`secret-user@example.test`, `conflict-mail@example.test`, `leak-check@example.test`, `+79991112233`, `+79994445566`, `+79990009988`, `Иван Секретов`, `Петр Тестов`, `Анна Конфликтова`) **нигде не присутствует** в DOM, таблице ошибок, сводке или storage.
    - expect: Сетевые запросы при загрузке битого CSV с ПДн равны **0** — ПДн не переданы на сервер.
    - expect: `0` `console.error`, `0` `pageerror`, `0` `securitypolicyviolation`.

---

### 3. Скачивание синтетических CSV-шаблонов (`200`, `Content-Type`, формат)

**Seed:** `tests/seed.spec.ts` *(режим `public_demo`, `NORISK_PUBLIC_LANDING=true`)*

#### 3.1. csv-templates-download-headers-and-format

**File:** `tests/lead-magnets.spec.ts` (секция `3. Скачивание синтетических CSV-шаблонов`)

**Preconditions:** Сервер запущен в режиме `public_demo`, открыта страница `/tools/csv-check`.

**Steps:**
  1. Проверить атрибуты ссылок скачивания `[data-testid="download-services-template"]` и `[data-testid="download-clients-template"]`, а также выполнить скачивание обоих файлов через браузерный клик (`page.waitForEvent('download')`) и проверить HTTP-ответы `GET /static/templates/billmanager-services-template.csv` и `GET /static/templates/billmanager-clients-template.csv`.
    - expect: Ссылка услуг имеет `href="/static/templates/billmanager-services-template.csv"` и `download="billmanager-services-template.csv"`.
    - expect: Ссылка клиентов имеет `href="/static/templates/billmanager-clients-template.csv"` и `download="billmanager-clients-template.csv"`.
    - expect: Оба `GET`-запроса возвращают статус `200 OK`, заголовок `Content-Type` начинается с `text/csv` (включая `charset=utf-8`), `X-Content-Type-Options: nosniff`, `Content-Security-Policy` установлен.
  2. Проверить содержимое скачанных файлов (формат UTF-8, заголовок и 5 синтетических строк).
    - expect: `billmanager-services-template.csv` валидный UTF-8 с заголовком `account_id,service_id,plan_name,price,payment_term,status,created_at,expires_at,auto_prolong` и 5 строками услуг (`acc_1001`–`acc_1005`).
    - expect: `billmanager-clients-template.csv` валидный UTF-8 с заголовком `account_id,display_name,email,phone,balance` и 5 строками синтетических клиентов (`acc_1001`–`acc_1005`, домены `.example.test`, фиктивные номера `+7 (900) 000-01-0X`).
  3. *(Сквозная проверка)* Передать скачанные через `download.path()` файлы напрямую в `[data-testid="csv-file-input"]` и `[data-testid="clients-csv-file-input"]` на `/tools/csv-check`.
    - expect: Валидатор принимает оба скачанных шаблона без единой ошибки (`Файл готов к импорту в NoRisk`).

---

### 4. CSP-гигиена, безопасность доступа и мобильная адаптивность (`390×844`)

**Seed:** `tests/seed.spec.ts` *(для `4.1` режим `public_demo`; для `4.2` режим `standard` с `NORISK_PUBLIC_LANDING=false`)*

#### 4.1. lead-magnets-csp-hygiene-and-mobile-layout

**File:** `tests/lead-magnets.spec.ts` (секция `4. CSP-гигиена, безопасность доступа и мобильная адаптивность`)

**Preconditions:** Сервер запущен в режиме `public_demo`. Размер окна браузера установлен на мобильный viewport **`390×844`**.

**Steps:**
  1. Открыть `/` на viewport `390×844`, проверить заголовки ответа и DOM на соблюдение CSP-гигиены.
    - expect: Заголовок `Content-Security-Policy` содержит строгие директивы `default-src 'self'`, `script-src 'self'`, `style-src 'self'` (без `'unsafe-inline'` и `'unsafe-eval'`).
    - expect: На странице **0** inline `<script>` с исполняемым кодом (исключая `<script type="application/ld+json">`), **0** inline `style="..."` атрибутов и **0** запросов к внешним доменам (все запросы строго начинаются с `serverUrl`).
    - expect: `0` `console.error`, `0` `pageerror`, `0` `securitypolicyviolation`.
  2. Прокрутить к `#calculator` на viewport `390×844` и проверить геометрию страницы и контролов.
    - expect: Отсутствует горизонтальный скролл (`document.documentElement.scrollWidth <= window.innerWidth`).
    - expect: Все 4 поля калькулятора, 4 карточки результатов и кнопки (`Запросить расчёт на истории`, `Проверить свой CSV локально`) целиком помещаются в ширину `390px` и не обрезаются.
  3. Перейти на `/tools/csv-check` на viewport `390×844`, проверить CSP-гигиену, сетевые запросы и загрузить `billmanager-services-template.csv` для проверки адаптивности таблицы результатов/ошибок (и затем файл с ошибкой, чтобы проверить отображение `#csv-errors-wrap` на мобильном экране).
    - expect: Заголовок `Content-Security-Policy` соответствует строгой политике, **0** inline `<script>` (кроме `application/ld+json`), **0** внешних запросов, **0** `console.error`, `pageerror` и `securitypolicyviolation`.
    - expect: До и после появления сводки (`[data-testid="csv-summary"]`) и таблицы ошибок (`[data-testid="csv-errors-table"]` внутри `.table-wrapper`) горизонтальный скролл страницы отсутствует (`document.documentElement.scrollWidth <= window.innerWidth`).

#### 4.2. tools-csv-check-private-mode-returns-404

**File:** `tests/lead-magnets.spec.ts` (секция `4. CSP-гигиена, безопасность доступа и мобильная адаптивность`)

**Preconditions:** Сервер запущен в обычном закрытом режиме (`NORISK_DEMO_MODE=false`, `NORISK_PUBLIC_LANDING=false`).

**Steps:**
  1. Выполнить прямой переход / запрос на `GET /tools/csv-check`.
    - expect: Сервер возвращает HTTP `404 Not Found` (публичный инструмент лид-магнита недоступен при отключённом `PublicLanding`, аналогично публичному лендингу).
