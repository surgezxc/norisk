# Карта риска портфеля по тарифам (Вариант D) Test Plan

## Application Overview

Серверная **«Карта риска портфеля по тарифам»** (`squarified treemap` на чистом `<svg>` без внешних JS-библиотек и без inline `style=""`) в верхней части экрана `/report` и сквозной фильтр по тарифу `plan` на экране `/queue` (включая переход по плитке в `/queue?tab=work&plan=...`, сохранение `plan` при сортировке/поиске/переходе в карточку клиента и сброс через HTMX без перезагрузки страницы).

Фича закрывает проблему «пустого» `/report` на Дне 1 (до появления событий продления/оттока) и даёт владельцу хостинга и оператору за один взгляд увидеть, в каких тарифах сосредоточен активный MRR под высоким риском (`service_score >= 70`), с переходом в один клик к отработке клиентов конкретного тарифа.

## Test Environment & Isolation Rules

- **Независимость сценариев:** каждый сценарий использует фикстуры `tests/fixtures.ts` (`serverUrl`, `runtimeMonitor`, `_autoRuntimeGuards`, `loginAsOperator`), запускается на **чистой изолированной временной БД SQLite** (`NORISK_DB_PATH`) в стандартном режиме (`noriskMode: 'standard'`, `NORISK_DEMO_MODE=false`, `NORISK_ADMIN_PASSWORD=test-secret-pass`, `NORISK_CONTROL_PERCENT=30`, `NORISK_MIN_LOSS_RUB=0`, `NORISK_VIP_LOSS_RUB=0`, `NORISK_WINDOW_DAYS=30`) и в изолированном контексте браузера.
- **Эталонные данные:** для Дня 1 и Дня 8 используются файлы `web/demo/snapshot_1.csv` (дата среза `2026-12-01`) и `web/demo/snapshot_2.csv` (дата среза `2026-12-08`), загружаемые через форму `/import` (`#csv-file`, поле `Дата среза (опционально)`).
- **Контроль CSP, консоли и сетевой изоляции (152-ФЗ):** во всех сценариях `runtimeMonitor` обязан фиксировать строго `0` `pageErrors`, `0` `cspViolations`, `0` `consoleErrors` и `0` внешних сетевых запросов (только `127.0.0.1`/`localhost`). На страницах `/report` и `/queue` проверяется отсутствие элементов с inline `style=""` (`document.querySelectorAll('[style]').length === 0`).
- **Ожидание HTMX без флакинга:** после HTMX-переходов (`hx-get`, сортировка, поиск, сброс `queue-plan-reset`) необходимо дожидаться ответа `GET /queue` и проверки отсутствия класса `htmx-settling` на `#queue-table` (`await expect(page.locator('#queue-table')).not.toHaveClass(/htmx-settling/)`) — **без** `waitForTimeout` и `networkidle`.

---

## Test Scenarios

### 1. Пустое состояние до Дня 1

**Seed:** `tests/seed.spec.ts` *(обычный режим, чистая БД, авторизованный оператор `Анна Смирнова`, вьюпорт `1440×900`)*

#### 1.1. empty-report-hides-portfolio-risk-map

**File:** `tests/p1-core/portfolio-risk-map-empty-and-day1.spec.ts`

**Preconditions:** Чистая БД без загруженных снимков. Оператор авторизован через `loginAsOperator(page)`, размер окна браузера `1440×900`.

**Steps:**
  1. Открыть страницу `/report`.
    - expect: Страница загружается с HTTP `200 OK`, отображается заголовок `Отчёт: сравнение рабочей и контрольной групп` и пустое состояние `Нет завершённых снимков для расчёта отчёта`.
    - expect: Карточка карты портфеля `[data-testid="portfolio-risk-map"]` полностью отсутствует в DOM (`toHaveCount(0)`), отсутствуют `[data-testid="portfolio-treemap"]` и `[data-testid="portfolio-mobile-list"]`.
  2. Проверить CSP, отсутствие inline-стилей и ошибки среды выполнения.
    - expect: В DOM страницы `0` элементов с атрибутом `style` (`document.querySelectorAll('[style]').length === 0`).
    - expect: `runtimeMonitor.cspViolations`, `runtimeMonitor.pageErrors`, `runtimeMonitor.consoleErrors` и список внешних запросов равны `[]`.

---

### 2. День 1 (`1440×900`) — рендер карты портфеля

**Seed:** `tests/seed.spec.ts` *(обычный режим, чистая БД, авторизованный оператор `Анна Смирнова`, вьюпорт `1440×900`)*

#### 2.1. day-1-portfolio-risk-map-render-and-csp

**File:** `tests/p1-core/portfolio-risk-map-empty-and-day1.spec.ts`

**Preconditions:** Чистая БД, оператор авторизован, размер окна `1440×900`.

**Steps:**
  1. Перейти на `/import`, выбрать файл `web/demo/snapshot_1.csv`, указать дату среза `2026-12-01` и нажать «Загрузить и рассчитать».
    - expect: `POST /import` возвращает HTTP `200 OK`.
  2. Перейти на `/report`.
    - expect: В верхней части `/report` (над регионом `Резюме сравнения`) отображается карточка `[data-testid="portfolio-risk-map"]` с заголовком `Карта риска портфеля по тарифам` и подзаголовком `Площадь — месячная выручка тарифа, цвет — доля выручки под высоким риском (≥ 70)`.
    - expect: Видна легенда 4 уровней риска с подписями `< 10 %`, `10–29 %`, `30–59 %`, `≥ 60 %`.
  3. Проверить геометрию SVG-treemap, состав плиток и `<title>` подсказки.
    - expect: Внутри `[data-testid="portfolio-treemap"]` виден элемент `svg.portfolio-treemap-svg` с атрибутом `viewBox="0 0 960 360"`.
    - expect: Внутри SVG ровно `11` плиток `[data-testid="portfolio-tile"]` (Топ-10 тарифов по активному MRR + агрегированная плитка `Прочие тарифы`).
    - expect: У каждой из 11 плиток присутствует дочерний `<title>` с полными цифрами (название тарифа, общий MRR в ₽, MRR под риском в ₽ и %, ожидаемые потери, число клиентов под риском), в том числе:
      - `Colocation 2U` (`data-risk-level="low"`, `0%`, `147 925,00 ₽`, `0 из 9`);
      - `Dedicated Xeon E` (`data-risk-level="medium"`, `17%`, `25 000,00 ₽`, `1 из 11`);
      - `1С-облако Про` (`data-risk-level="high"`, `36%`, `46 020,00 ₽`, `5 из 14`);
      - `VPS HighLoad` (`data-risk-level="critical"`, `100%`, `34 640,00 ₽`, `4 из 4`);
      - `Прочие тарифы` (`data-risk-level="critical"`, `79%`, `12 тарифов`, `141 440,00 ₽`, `43 из 72`).
  4. Проверить кликабельность плиток.
    - expect: Ровно `10` именных плиток Топ-10 являются ссылками `<a class="portfolio-tile-link">` с атрибутом `href`, начинающимся с `/queue?tab=work&plan=` (включая `1С-облако Про` и `VPS HighLoad`).
    - expect: Плитка `Прочие тарифы` отрендерена некликабельным элементом `<g class="portfolio-tile-static">` без атрибута `href`.
  5. Проверить адаптивность на `1440×900`, отсутствие inline-стилей и чистоту браузера.
    - expect: Мобильный список `[data-testid="portfolio-mobile-list"]` скрыт (`not.toBeVisible()`), а `[data-testid="portfolio-treemap"]` видим.
    - expect: Горизонтального скролла нет (`document.documentElement.scrollWidth <= document.documentElement.clientWidth`).
    - expect: В DOM страницы `0` элементов с атрибутом `style=""`.
    - expect: `runtimeMonitor.cspViolations`, `runtimeMonitor.pageErrors`, `runtimeMonitor.consoleErrors` и внешние запросы строго пусты (`[]`).

---

### 3. Переход по плитке в `/queue`, сквозное сохранение фильтра и сброс

**Seed:** `tests/seed.spec.ts` *(обычный режим, чистая БД, авторизованный оператор `Анна Смирнова`, вьюпорт `1440×900`)*

#### 3.1. tile-click-queue-plan-filter-persistence-and-reset

**File:** `tests/p1-core/portfolio-risk-map-queue-flow.spec.ts`

**Preconditions:** Чистая БД, оператор авторизован, размер окна `1440×900`, загружен `web/demo/snapshot_1.csv` с датой среза `2026-12-01`.

**Steps:**
  1. Открыть `/report` и зафиксировать (через переход на `/queue?tab=work` или проверку после сброса), что в полной очереди Дня 1 на первой странице отображается `50` строк клиентов. Вернуться на `/report` и кликнуть по именной плитке `1С-облако Про` (`[data-testid="portfolio-tile"][data-plan="1С-облако Про"]`).
    - expect: Происходит переход на `/queue` с параметрами `tab=work` и `plan=1%D0%A1-%D0%BE%D0%B1%D0%BB%D0%B0%D0%BA%D0%BE+%D0%9F%D1%80%D0%BE`.
    - expect: Над таблицей отображается плоская плашка `[data-testid="queue-plan-filter"]` с текстом `Тариф: 1С-облако Про` и кнопкой сброса `[data-testid="queue-plan-reset"]` (`×`).
    - expect: В таблице очереди показаны только клиенты рабочей группы тарифа `1С-облако Про` — `3` строки (`ООО «Вектор-Мед»`, `АО «УралХимСбыт»`, `ООО «СибЭнергоМонтаж»`), что строго меньше полной очереди Дня 1.
  2. Изменить сортировку через `[data-testid="queue-sort-select"]` (выбрать `risk_desc` — «Сначала высокий риск»), дождаться ответа `GET /queue` и завершения settling.
    - expect: `#queue-table` не содержит класса `htmx-settling` (`not.toHaveClass(/htmx-settling/)`).
    - expect: URL сохраняет `plan=1%D0%A1-...` и добавляет `sort=risk_desc`; плашка `[data-testid="queue-plan-filter"]` остаётся видимой, а в таблице по-прежнему `3` клиента тарифа `1С-облако Про`.
  3. Ввести `Урал` в поле поиска `[data-testid="queue-search-input"]` и нажать кнопку поиска `[data-testid="queue-search-submit"]` (или `Enter`), дождаться ответа `GET /queue` и завершения settling.
    - expect: `#queue-table` не содержит класса `htmx-settling`.
    - expect: URL содержит одновременно `plan=...`, `sort=risk_desc` и `q=...`; в таблице остаётся `1` клиент (`АО «УралХимСбыт»`), плашка фильтра по тарифу сохраняется.
  4. Очистить поиск (оставив фильтр `plan` и `sort=risk_desc`), затем открыть карточку первого клиента в таблице и проверить ссылки навигации по очереди.
    - expect: URL карточки клиента содержит `plan=...` и `return_to=...` с сохранённым фильтром `plan`.
    - expect: Ссылка `[data-testid="next-in-queue-link"]` («Следующий в очереди →») содержит параметр `plan=`; клик по ней переводит на следующего клиента этого же тарифа (`ООО «СибЭнергоМонтаж»` / второй клиент выборки).
    - expect: Клик по ссылке возврата `← Вернуться в очередь` возвращает на `/queue` с активным параметром `plan` и видимой плашкой `[data-testid="queue-plan-filter"]`.
  5. На `/queue` с активным фильтром `Тариф: 1С-облако Про` нажать кнопку сброса `[data-testid="queue-plan-reset"]` (`×`), дождаться ответа `GET /queue` и завершения HTMX settling.
    - expect: `#queue-table` не содержит класса `htmx-settling`.
    - expect: Параметр `plan` удалён из URL браузера.
    - expect: Плашка `[data-testid="queue-plan-filter"]` скрыта (`toHaveCount(0)`), а в таблице восстановлен полный список клиентов очереди `tab=work` (`50` строк на странице, включая клиентов других тарифов, например `ООО «СеверЛогистик»`).
  6. Проверить отсутствие CSP-нарушений и ошибок консоли за весь сценарий.
    - expect: `runtimeMonitor.cspViolations`, `runtimeMonitor.pageErrors`, `runtimeMonitor.consoleErrors` и внешние запросы равны `[]`.

---

### 4. День 8 (`1440×900`) — обновление карты портфеля

**Seed:** `tests/seed.spec.ts` *(обычный режим, чистая БД, авторизованный оператор `Анна Смирнова`, вьюпорт `1440×900`)*

#### 4.1. day-8-portfolio-risk-map-update-and-shared-s-excluded

**File:** `tests/p1-core/portfolio-risk-map-day8.spec.ts`

**Preconditions:** Чистая БД, оператор авторизован, размер окна `1440×900`.

**Steps:**
  1. На `/import` загрузить снимок Дня 1 (`web/demo/snapshot_1.csv`, дата среза `2026-12-01`) и открыть `/report`.
    - expect: Зафиксированы метрики Дня 1: `11` плиток, `1С-облако Про` в уровне `high` (`36%`, MRR под риском `46 020,00 ₽`), `VPS HighLoad` в уровне `critical` (`100%`, `34 640,00 ₽`), `Dedicated Xeon E` в уровне `medium` (`17%`, `25 000,00 ₽`), `Прочие тарифы` в уровне `critical` (`79%`, `141 440,00 ₽`).
  2. Вернуться на `/import` и загрузить снимок Дня 8 (`web/demo/snapshot_2.csv`, дата среза `2026-12-08`).
    - expect: `POST /import` возвращает HTTP `200 OK`.
  3. Открыть `/report`.
    - expect: Карточка `[data-testid="portfolio-risk-map"]` и `<svg viewBox="0 0 960 360">` отображаются и содержат ровно `11` плиток (Топ-10 + `Прочие тарифы`).
    - expect: После продлений суммы/доли риска и цветовые классы риска плиток снижаются относительно Дня 1:
      - `1С-облако Про`: `data-risk-level="low"` (`0%`, под риском `0,00 ₽`);
      - `VPS HighLoad`: `data-risk-level="low"` (`0%`, под риском `0,00 ₽`);
      - `Dedicated Xeon E`: `data-risk-level="low"` (`0%`, под риском `0,00 ₽`);
      - `Прочие тарифы`: `data-risk-level="low"` (`3%`, под риском `4 150,00 ₽` из `133 963,33 ₽`).
    - expect: Плитка `Shared S` не появляется на карте (`[data-testid="portfolio-tile"][data-plan="Shared S"]` имеет count `0`, так как активный MRR = `0`).
  4. Проверить чистоту DOM и отсутствие ошибок браузера.
    - expect: `0` inline `style=""` на странице, `runtimeMonitor.cspViolations`, `runtimeMonitor.pageErrors`, `runtimeMonitor.consoleErrors` равны `[]`.

---

### 5. Адаптив `390×844` (День 1 `/report` и `/queue?tab=work&plan=...`)

**Seed:** `tests/seed.spec.ts` *(обычный режим, чистая БД, авторизованный оператор `Анна Смирнова`, вьюпорт `390×844`)*

#### 5.1. mobile-390-portfolio-list-navigation-and-reset

**File:** `tests/quality/portfolio-risk-map-mobile-390.spec.ts`

**Preconditions:** Чистая БД, оператор авторизован, загружен `web/demo/snapshot_1.csv` (`2026-12-01`). Размер окна браузера установлен на `390×844`.

**Steps:**
  1. Открыть `/report` в окне `390×844`.
    - expect: Контейнер SVG-treemap `[data-testid="portfolio-treemap"]` скрыт (`not.toBeVisible()`).
    - expect: Компактный мобильный список `[data-testid="portfolio-mobile-list"]` видим и содержит `11` строк (`.portfolio-mobile-item`): `10` кликабельных ссылок (`a.portfolio-mobile-link`) и `1` некликабельный элемент `Прочие тарифы (12)`.
    - expect: В каждой строке мобильного списка присутствует горизонтальная полоса риска `svg.portfolio-mobile-bar`, при этом на странице `0` элементов с inline `style=""`.
    - expect: Горизонтальный скролл отсутствует (`document.documentElement.scrollWidth <= document.documentElement.clientWidth`).
  2. Нажать на именную строку мобильного списка `1С-облако Про` (`a.portfolio-mobile-link[href*="1%D0%A1-%D0%BE%D0%B1%D0%BB%D0%B0%D0%BA%D0%BE"]`).
    - expect: Происходит переход на `/queue?tab=work&plan=1%D0%A1-%D0%BE%D0%B1%D0%BB%D0%B0%D0%BA%D0%BE+%D0%9F%D1%80%D0%BE`.
    - expect: На мобильном экране отображается плашка `[data-testid="queue-plan-filter"]` (`Тариф: 1С-облако Про`) и отфильтрованный список из `3` клиентов тарифа, при этом горизонтальный скролл отсутствует (`scrollWidth <= clientWidth`).
  3. Нажать кнопку сброса `[data-testid="queue-plan-reset"]` (`×`) на `390×844`, дождаться ответа `GET /queue` и завершения settling.
    - expect: `#queue-table` не содержит класса `htmx-settling`.
    - expect: Параметр `plan` удалён из URL, плашка `[data-testid="queue-plan-filter"]` скрыта, восстановлена полная очередь, горизонтального скролла по-прежнему нет (`scrollWidth <= clientWidth`).
  4. Проверить CSP и консоль.
    - expect: `runtimeMonitor.cspViolations`, `runtimeMonitor.pageErrors`, `runtimeMonitor.consoleErrors` и внешние запросы равны `[]`.

---

### 6. Краевые и негативные сценарии фильтра по тарифу

**Seed:** `tests/seed.spec.ts` *(обычный режим, чистая БД, авторизованный оператор `Анна Смирнова`, вьюпорт `1440×900`)*

#### 6.1. unknown-plan-empty-state-and-reset

**File:** `tests/p1-core/portfolio-risk-map-edge-cases.spec.ts`

**Preconditions:** Чистая БД, оператор авторизован, загружен `web/demo/snapshot_1.csv` (`2026-12-01`), вьюпорт `1440×900`.

**Steps:**
  1. Выполнить прямой переход на `/queue?tab=work&plan=НесуществующийТариф`.
    - expect: Страница открывается со статусом `200 OK`.
    - expect: Отображается пустое состояние очереди `[data-testid="queue-empty"]` («Нет клиентов по текущему фильтру») и плашка `[data-testid="queue-plan-filter"]` с текстом `Тариф: НесуществующийТариф`.
  2. Нажать кнопку сброса `[data-testid="queue-plan-reset"]` (`×`), дождаться ответа `GET /queue` и завершения settling.
    - expect: `#queue-table` не содержит класса `htmx-settling`.
    - expect: Параметр `plan` удалён из URL, плашка `[data-testid="queue-plan-filter"]` исчезает, в таблице восстанавливается полная очередь `tab=work` (`50` строк на странице).
    - expect: `runtimeMonitor.cspViolations`, `runtimeMonitor.pageErrors`, `runtimeMonitor.consoleErrors` равны `[]`.

#### 6.2. control-tab-plan-filter-readonly-isolation

**File:** `tests/p1-core/portfolio-risk-map-edge-cases.spec.ts`

**Preconditions:** Чистая БД, оператор авторизован, загружен `web/demo/snapshot_1.csv` (`2026-12-01`), вьюпорт `1440×900`.

**Steps:**
  1. Выполнить прямой переход на `/queue?tab=control&plan=1С-облако%20Про`.
    - expect: Отображается уведомление контрольной группы `[data-testid="control-tab-notice"]` («Контрольная группа защищена от действий: только чтение...») и плашка `[data-testid="queue-plan-filter"]` (`Тариф: 1С-облако Про`).
    - expect: В таблице отображаются только контрольные клиенты данного тарифа (`2` строки: `ООО «ФинУчёт Онлайн»`, `ООО «РосМеталлГрупп»`).
    - expect: В таблице отсутствуют кнопки быстрого действия (`Пропустить`, `Отметить контакт`).
  2. Перейти в карточку одного из отфильтрованных контрольных клиентов.
    - expect: На странице карточки клиента отображается заголовок `Контрольная группа — только просмотр` и отсутствуют кнопки/формы логирования контакта или пропуска.
    - expect: `runtimeMonitor.cspViolations`, `runtimeMonitor.pageErrors`, `runtimeMonitor.consoleErrors` равны `[]`.

#### 6.3. special-chars-plan-plus-decoding

**File:** `tests/p1-core/portfolio-risk-map-edge-cases.spec.ts`

**Preconditions:** Чистая БД, оператор авторизован, загружен `web/demo/snapshot_1.csv` (`2026-12-01`, содержит тариф `SSL + DNS Pro`), вьюпорт `1440×900`.

**Steps:**
  1. Выполнить прямой переход на `/queue?tab=work&plan=SSL+%2B+DNS+Pro`.
    - expect: В плашке `[data-testid="queue-plan-filter"]` название тарифа корректно декодировано как `Тариф: SSL + DNS Pro` (символ `+` не потерян и не заменён пробелом).
    - expect: В таблице отображаются ровно `8` клиентов рабочей группы тарифа `SSL + DNS Pro` (например, `ООО «СмартКофе»`, `АО «БалтМарин»`), не пустое состояние.
    - expect: Нажатие `[data-testid="queue-plan-reset"]` (с ожиданием `GET /queue` и `not.toHaveClass(/htmx-settling/)`) сбрасывает фильтр и восстанавливает полный список очереди.
    - expect: `runtimeMonitor.cspViolations`, `runtimeMonitor.pageErrors`, `runtimeMonitor.consoleErrors` равны `[]`.
