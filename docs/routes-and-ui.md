# Контракт маршрутов, экранов и HTMX: NoRisk

> Единый контракт между `internal/web` и `web/templates/` для команды ИИ-агентов. Все маршруты возвращают серверный HTML (`html/template`), а частичные обновления помечены заголовком `HX-Request: true`.

---

## 1. Навигация и общие правила UI

- **4 основных экрана** в левой/верхней панели навигации (и публичный лендинг `/` / `/landing` с правовыми страницами при `NORISK_PUBLIC_LANDING=true`):
  1. `Импорт` (`/import`) — загрузка CSV-снимка (или двух CSV из BILLmanager 6: `file` + `clients_file`), выбор режима распределения очереди (**«С контрольной группой (70/30)»** или **«Все в работу (без контроля)»** до появления активных назначений), скачивание шаблона CSV и сводка последних 10 прогонов; в демо-режиме — карточка управления песочницей («Загрузить День 1», «Сбросить песочницу» / «Сбросить к Дню 1»).
  2. `Очередь` (`/queue`) — селект **«Выборка»** («Рабочая очередь», «Контрольная группа» read-only, «Низкий риск < 70», «Без оценки»), поиск `q` (имя, ID, email, телефон с учётом кириллицы/«ё»), быстрые фильтры сигналов (`all`, `suspended`, `expiring_3d`, `vip`), сортировка, выгрузка CSV (`GET /queue/export.csv`) и быстрый пропуск/отмена через OOB HTMX.
  3. `Клиент` (`/customers/{id}`) — карточка клиента (`email` `mailto:`, `phone` `tel:`, ссылка в BILLmanager), причины риска (топ-3 фактора), таблица услуг, черновик обращения (`DraftEmail` / `DraftShort`, редактируемый `<textarea id="draft-text">` с копированием и `mailto:`), единая форма фиксации результата (`contacted` / `skipped` с общими `reason_tag` и `note`, кнопка **«Отметить и к следующему →»**, «Отменить отметку»), переход «Следующий в очереди →» и обезличивание по 152-ФЗ (подтверждение словом `УДАЛИТЬ`).
  4. `Отчёт` (`/report`) — сравнение рабочей и контрольной групп по уникальным клиентам (учитывается вся рабочая группа целиком, а не только клиенты с контактом) + разбивка рабочей группы по статусу контакта («Связались», «Пропущены», «Без контакта») + строка «VIP-клиенты» + таблица «Причины обращений и потерь» (с фактическим потерянным MRR) + просроченные приостановленные услуги. В демо-режиме на Дне 1 — кнопка «Прокрутить 7 дней (День 8) и рассчитать отчёт» (`POST /demo/advance`). В режиме «Все в работу (без контроля)» отчёт адаптируется: скрывает карточки и строки контрольной группы и показывает спокойное уведомление вместо предупреждения о малой выборке.
- **Единицы и язык:** весь видимый пользователю интерфейс на чистом русском языке (без технических англицизмов и имён переменных окружения в баннерах/кнопках); деньги отображаются в рублях с копейками (`3 750,00 ₽`, источник — целые `*_minor`).
- **Безопасность (сессии, CSRF, 152-ФЗ):**
  - Никакие ПДн (`email`, `display_name`, сырые ячейки CSV, `action_logs.note`) не пишутся в серверные логи и ответы об ошибках.
  - Авторизация оператора через серверную сессию (HttpOnly cookie с `SameSite=Lax`, `Path=/`, `Secure` за HTTPS / `X-Forwarded-Proto: https`):
    - вход по паролю `NORISK_ADMIN_PASSWORD` (constant-time сравнение) с обязательным вводом `operator_name` (до 64 симв., сохраняется в сессии и пишется в `action_logs.operator_id`);
    - в демо-режиме (`NORISK_DEMO_MODE=true`) на `/login` доступен вход в 1 клик (с полем имени оператора, по умолчанию `«Демо-оператор»`), а на лендинге `/landing` — запуск демо в 1 клик с выбором режима распределения очереди (`ab_70_30` / `all_work`);
    - в шапке и баннере демо-режима показывается русскоязычный бейдж `Демо` и текст: `Включён демо-режим: используются тестовые данные, загрузка произвольных CSV отключена.`;
    - защищённые `POST`/`DELETE` и HTMX-запросы (`HX-Request: true`) без валидной сессии возвращают **`401 Unauthorized`**; обычные браузерные `GET`-запросы защищённых страниц без сессии перенаправляют `303 → /login`.
  - **CSRF-защита** всех изменяющих запросов (`POST`/`DELETE`): проверка `SameSite=Lax` + совпадение заголовка `Origin` (или `Referer`, если задан) с `Host` **+** синхронизаторный CSRF-токен, привязанный к сессии (передаётся через скрытое поле `_csrf` в формах и/или заголовок `X-CSRF-Token` через `hx-headers` на `<body>`). При отсутствии или несовпадении CSRF-токена возвращается **`403 Forbidden`**.
  - **Защита демо-режима от чужих ПДн (`NORISK_DEMO_MODE=true`):** на публичном демо-стенде загрузка произвольных пользовательских CSV через `POST /import` **запрещена (`403 Forbidden`)** — чтобы никто не мог загрузить реальные ПДн клиентов на публичный инстанс. Пользователю доступны встроенные демо-маршруты (`/demo/start`, `/demo/load`, `/demo/advance`, `/demo/reset`) и скачивание пустого шаблона CSV. В рабочем режиме (`NORISK_DEMO_MODE=false`) маршруты `POST /demo/start`, `POST /demo/load`, `POST /demo/advance` и `POST /demo/reset` отключены (`403 Forbidden`), чтобы исключить случайную перезапись или очистку боевой БД.

---

## 2. Таблица HTTP-маршрутов

| Метод и путь | Тип ответа | Что делает | Ошибки / особые состояния |
|---|---|---|---|
| `GET /healthz` | `200 text/plain` (`ok`) | Проверка живости контейнера + ping SQLite (без авторизации) | `503` при недоступной БД |
| `GET /robots.txt` | `200 text/plain` | Правила индексации (`Disallow: /` при `NORISK_PUBLIC_LANDING=false`; разрешены `/`, `/landing`, `/llms.txt`, `/privacy`, `/terms`, `/contacts-requisites`, `/static/`, плюс `Clean-param` и `Sitemap` при публичном лендинге) | — |
| `GET /sitemap.xml` | `200 application/xml` | Карта публичных URL (`/`, `/privacy`, `/terms`, `/contacts-requisites`, без `/landing`) | `404`, если `NORISK_PUBLIC_LANDING=false` или пуст `NORISK_TRUSTED_ORIGINS` |
| `GET /llms.txt` | `200 text/plain; charset=utf-8` | Структурированное описание продукта для ИИ-поисковиков (GEO) | `404`, если `NORISK_PUBLIC_LANDING=false` или пуст `NORISK_TRUSTED_ORIGINS` |
| `GET /favicon.ico` | `200 image/png` | Отдаёт встроенный `static/favicon-120.png` (`Cache-Control: public, max-age=86400`) | — |
| `GET /landing` | `200 HTML` | Публичный лендинг с превью очереди, JSON-LD `@graph`, выбором режима демо и формой обратной связи (rate-limit `30/5m` по IP) | `404` при `NORISK_PUBLIC_LANDING=false`; `429` при превышении лимита |
| `GET /privacy`, `GET /terms`, `GET /contacts-requisites` | `200 HTML` | Правовые страницы и реквизиты оператора (`NORISK_OPERATOR_*`, валидация email) с JSON-LD `BreadcrumbList` | — |
| `POST /feedback` | `303 /landing?feedback=ok#feedback` или HTMX `feedback_result` | Сохраняет отзыв в `feedback_entries` (honeypot `website`, согласие `privacy_consent`, длина 3..2000 симв., rate-limit по IP/сессии/глобально) | `404` при `NORISK_PUBLIC_LANDING=false`; `422` при ошибке валидации; `429` при превышении лимитов |
| `GET /login`, `POST /login`, `POST /logout` | HTML / `303` | Вход (`password`, `operator_name`) и выход оператора (HttpOnly cookie + очистка серверной сессии и связанных `pending_token`) | `401` при неверном пароле или пустом `operator_name`; `429` при превышении лимита (`GET /login` `60/5m`, `POST /login` `10/5m` или `20/5m` в демо) |
| `GET /` | `303 → /queue` (или `200` лендинг) | При `NORISK_PUBLIC_LANDING=true` для неавторизованного пользователя рендерит лендинг; для авторизованного — `303 → /queue` (или `/import`, если завершённых снимков ещё нет) | — |
| `GET /import` | HTML | Форма загрузки CSV (`file`, опциональный `clients_file`, дата среза, единицы «Рубли» / «Копейки», выбор режима распределения очереди `70/30` или `100/0`, если активных назначений ещё нет), ссылка «Скачать шаблон CSV» (`GET /demo/template.csv`), история последних 10 прогонов. В демо-режиме — карточка управления песочницей («Загрузить День 1», «Сбросить песочницу» / «Сбросить к Дню 1») | Пустое состояние с подсказкой формата CSV (UTF-8 / Windows-1251, `,` или `;`) |
| `POST /import` | HTML / HTMX-фрагмент `#import-result` | Валидация CSV (или двух CSV: `file` + опциональный `clients_file`) → единая транзакция: предохранитель > 20 % → закрытие истёкших окон → умный diff услуг + `ServiceEvent` → `UPSERT` + скоринг v2 → назначение sticky-когорт (`FR-001`, `FR-002`, `FR-004`). Показывает счётчик пропущенных промежуточных статусов и предупреждение режима «Только сроки и статусы» (`limited_data_mode`). Семафор до 2 одновременных импортов | `403` в демо-режиме (защита от чужих ПДн); `422` (`{row, field, code, message}` **без сырых значений**); `409` (`awaiting_confirm` или `ErrOutOfOrderSnapshot`); `429` при переполнении очереди импорта |
| `POST /demo/start` | `303 → /queue` | *(Только при `NORISK_DEMO_MODE=true`)* Запускает демо с лендинга `/landing`: принимает `queue_mode` (`ab_70_30` или `all_work`), при необходимости пересиживает демо Снимком 1 в выбранном режиме, открывает сессию демо-оператора и перенаправляет в `/queue` (rate-limit `10/5m` по IP) | `403`, если `NORISK_DEMO_MODE=false` или неверный CSRF; `400` при некорректном `queue_mode`; `429` при превышении лимита |
| `POST /demo/load` | HTML / HTMX `#import-result` (или `303`) | *(Только при `NORISK_DEMO_MODE=true`)* Загружает встроенный через `embed.FS` тестовый снимок (`step=1` — «День 1» с поддержкой `queue_mode`, `step=2` — «День 8», `step=all` или `step=advance`, `source='demo'`) через тот же `ingest`-пайплайн | `403`, если `NORISK_DEMO_MODE=false`; `400` при некорректном `step`/`queue_mode`; `429` при cooldown |
| `POST /demo/advance` | `303 → /report` (или `HX-Redirect`) | *(Только при `NORISK_DEMO_MODE=true`)* Прокручивает песочницу к Дню 8: сохраняет действия пользователя, добавляет детерминированные контакты команды за неделю для неотработанных клиентов `work`/`vip_work` и загружает `demo/snapshot_2.csv` (идемпотентно, `redirect=/report\|/import\|/queue`) | `403`, если `NORISK_DEMO_MODE=false` |
| `POST /demo/reset` | `303 → /import` (или HTMX `#import-result`) | *(Только при `NORISK_DEMO_MODE=true`)* Полностью очищает тестовые данные демо-БД в транзакции (сохраняя/применяя `queue_mode` и пересиживая Снимок 1 при `NORISK_DEMO_AUTOSEED=true`) | `403`, если `NORISK_DEMO_MODE=false`; `429` при cooldown |
| `GET /demo/template.csv` | `200 text/csv; charset=utf-8` | Скачивание эталонного шаблона CSV с заголовками и 1–2 тестовыми строками без реальных ПДн (доступно в обоих режимах для авторизованного оператора) | — |
| `GET /queue` | HTML / HTMX `#queue-table` | Очередь клиентов (`erased_at IS NULL`). Селект **«Выборка»** (`tab=work\|control\|low_risk\|no_score`, по умолч. `work`: `work` + `vip_work`), `min_loss` (в рублях), `status=all\|pending\|contacted\|skipped`, быстрый фильтр `signal=all\|suspended\|expiring_3d\|vip`, поиск `q` (по имени, ID, email, телефону с регистронезависимым сравнением и заменой `ё→е`), `sort=loss_desc\|loss_asc\|risk_desc\|risk_asc\|client_asc\|client_desc\|status_asc\|status_desc` (для `no_score` — `SHA256(split_salt + ":" + external_id)` по умолчанию или `client_*`), `page`. В шапке показан активный режим, пороги и кнопка «Экспорт CSV». В строках `work` — дата окончания услуги и быстрый пропуск/отмена с OOB-обновлением (`#queue-row-{id}` / `#queue-table`, `#queue-header-cta`, `#queue-kpi-strip`, сайдбар) | Вкладка контрольной группы не содержит кнопок действия и черновика; пустое состояние «Сначала загрузите снимок» или «Нет клиентов по текущему фильтру» |
| `GET /queue/export.csv` | `200 text/csv; charset=utf-8` | Экспорт отфильтрованной очереди (`tab`, `min_loss`, `status`, `signal`, `q`, `sort`) без `erased_at IS NOT NULL`: UTF-8 BOM, `Cache-Control: no-store`, защита от CSV Formula Injection (`sanitizeCSVFormulaCell` нейтрализует `=`, `+`, `-`, `@`, `\t`, `\r` префиксом `'`) | Перенаправляет на `/login` (GET) без сессии |
| `GET /customers/{id}` | HTML | Карточка клиента: бейдж оценки риска (или «Нет оценки»), MRR под риском и ближайший платёж, причина риска и топ-3 фактора (с корректным знаком для отрицательных бонусов вроде `-10`), кликабельные `mailto:` и `tel:`, кнопка «Открыть в BILLmanager ↗» (при `NORISK_BILLING_ACCOUNT_URL`), таблица услуг, когорта, редактируемый черновик обращения (`#draft-text` с `DraftEmail` по умолчанию и атрибутами `data-draft-short` / `data-draft-email`, кнопка «Написать» `mailto:` и «Копировать»), единая форма фиксации результата (`contacted` / `skipped` + **«Отметить и к следующему →»** `?next=1`, общие `reason_tag` и `note`, кнопка «Отменить отметку»), «Следующий в очереди →» (с сохранением `min_loss`, `sort`, `return_to`) и форма обезличивания ПДн (`confirm=УДАЛИТЬ`) | `404`, если клиент не найден или уже обезличен (`erased_at IS NOT NULL`). Если клиент в контрольной группе — блок действий и черновик скрыты |
| `POST /customers/{id}/actions` | HTMX-фрагмент `#action-panel`, OOB-пакет `queue_action_oob`, `HX-Redirect` (`?next=1`) или `303` | Сохраняет действие оператора (`status=contacted\|skipped\|undone`, `note`, опциональный обезличенный `reason_tag`, `score_at_action`, `operator_id` из сессии) (`FR-003`) для рабочей группы и VIP-клиентов. При `source=queue` (HTMX) выполняет OOB-свап строки/таблицы, KPI, `#queue-header-cta` и бейджа сайдбара. В публичном демо действует rate-limit (`60/5m` IP/сессия, `500/1h` глобально) | `409`, если клиент в контрольной группе, обезличен или не имеет активного назначения; `400` при некорректном `reason_tag`/`status`/`note`; `429` при превышении лимита в публичном демо |
| `POST /customers/{id}/erase` | `303 → /queue?erased=1` (или `HX-Redirect`) | **Обезличивание ПДн по 152-ФЗ:** в одной транзакции сохраняет salted SHA-256 tombstone в `erased_external_ids`, обновляет `accounts` (`external_id = 'erased:' || <random_hex>`, `display_name = NULL`, `email = NULL`, `phone = NULL`, `erased_at = <now>`), обезличивает `services`, очищает `action_logs.note = NULL` (сохраняя `reason_tag`), деактивирует `work_assignments.is_active = 0`, удаляет `account_cohorts`, очищает RAM-буфер `PendingStore.PurgeExternalID`, сбрасывает WAL (`PRAGMA wal_checkpoint(TRUNCATE)`) и пишет обезличенную строку в лог | Требует `confirm=УДАЛИТЬ` (`400` при несовпадении), валидную сессию и CSRF-токен; `429` при cooldown в публичном демо |
| `GET /report` | HTML / HTMX `#report-body` | Отчёт за окно (`window=30\|60\|90`, по умолч. `30`) и единый порог потерь. В режиме с контрольной группой: сравнение всей рабочей и контрольной групп по уникальным клиентам (доли продлений среди клиентов с исходом и по всей группе, сумма продлений ₽, просроченные приостановленные услуги), разбивка рабочей группы («Связались», «Пропущены», «Без контакта»), секция «VIP-клиенты» и таблица «Причины обращений и потерь» (теги причин, число клиентов, ушедших и фактический потерянный месячный MRR `LostMRRMinor`). В демо-режиме на Дне 1 — кнопка «Прокрутить 7 дней (День 8) и рассчитать отчёт» (`POST /demo/advance`), после расчёта — «Сбросить к Дню 1» (`POST /demo/reset`). В режиме без контроля (`control_percent == 0 && control_assigned == 0`): заголовок «Отчёт по продлениям и удержанию», спокойная инфо-плашка без жёлтого алерта, 3 KPI-карточки рабочей группы, таблицы без строки «Контрольная группа» | При `< 20` клиентов с исходами в рабочей или контрольной группе (в режиме с контролем) — жёлтый баннер предупреждения. Если исходов нет — информационное сообщение |

---

## 3. HTMX-соглашения и прогрессивное улучшение

- Локальный `web/static/htmx.min.js` встроен через `embed.FS` (без внешних CDN — работает в закрытом контуре 152-ФЗ).
- **Безопасный свап HTMX и запрет inline-JS:** в `<head>` базового шаблона (`web/templates/layout.html`) включается конфигурация HTMX, разрешающая свап ответов `400`, `409`, `422` и `429` и отключающая `eval` / `<script>`-теги во фрагментах:
  ```html
  <meta name="htmx-config" content='{"allowEval":false,"allowScriptTags":false,"includeIndicatorStyles":false,"defaultSettleDelay":0,"attributesToSettle":["class","width","height"],"responseHandling":[{"code":"204","swap":false},{"code":"[23]..","swap":true},{"code":"400","swap":true},{"code":"409","swap":true},{"code":"422","swap":true},{"code":"429","swap":true},{"code":"[45]..","swap":false,"error":true},{"code":"...","swap":false}]}'>
  ```
- CSRF-токен текущей сессии прокидывается в HTMX через `hx-headers='{"X-CSRF-Token": "{{.CSRFToken}}"}'` на `<body>` и продублирован скрытым `<input type="hidden" name="_csrf" value="{{.CSRFToken}}">` в обычных HTML-формах.
- Все HTMX-эндпоинты работают и при обычном HTTP-запросе (progressive enhancement), чтобы их было просто проверять стандартными Go `httptest`-тестами.
- Фрагменты для частичной подмены (`hx-target`):
  - `#import-result` — результат загрузки CSV / список ошибок `422` / баннер подтверждения `409` с `pending_token` при пропаже > 20 % услуг (с OOB-обновлением `#demo-card` / `#import-mode-block` и `#runs-history`);
  - `#queue-table` (и строки `#queue-row-{id}` с OOB-обновлением `#queue-header-cta`, `#queue-kpi-strip` и бейджа сайдбара) — переключение выборки, фильтры `min_loss`/`status`/`signal`/`q`, пагинация, сортировка и быстрый `skipped`/`undone`;
  - `#action-panel` — мгновенное переключение статуса `contacted` / `skipped` / «Отменить отметку» (`undone`) с общим `reason_tag`/`note` (плюс `?next=1` для «Отметить и к следующему →»);
  - `#report-body` — переключение окна `30 / 60 / 90` дней и фильтра `min_loss`.

---

## 4. Черновики обращения (`BuildDraftVariants`) и fallback копирования на HTTP

- **Выбор главной услуги для черновика (`domain.SelectPrimaryService`):** среди `active`/`suspended` услуг клиента платные (`price_minor > 0`) имеют приоритет над бесплатными, далее максимальный `service_score`, максимальный `expected_loss_minor` (MRR) и `services.external_id ASC`.
- **Два варианта текста (`domain.BuildDraftVariants`):**
  - `Email` (развёрнутый шаблон для письма со списком до 5 услуг под риском, если их `>= 2`);
  - `Short` (краткий вариант для тикета/чата).
  - В карточке клиента редактируемый `<textarea id="draft-text">` по умолчанию заполнен `DraftEmail` и несёт атрибуты `data-draft-short` / `data-draft-email`, а рядом доступны кнопки «Написать» (`mailto:`, при наличии email) и «Копировать».
- **Копирование черновика с fallback на HTTP (`web/static/app.js`):**
  1. Если доступен `navigator.clipboard && window.isSecureContext`, выполняется `navigator.clipboard.writeText(text)`;
  2. Иначе (работа по обычному HTTP внутри локальной сети on-prem) выполняется fallback: выделение содержимого `#draft-text` (`select()`, `setSelectionRange(0, text.length)`) и `document.execCommand('copy')` с визуальной подсказкой в `#copy-status` (если браузер запретил и это — показывается подсказка «Выделите и скопируйте текст вручную (Ctrl+C / Cmd+C)»).

---

## 5. Команды CLI: `norisk backtest` (`FR-006`) и `norisk stats`

### `norisk backtest`

```bash
norisk backtest --snapshots snap1.csv:2026-10-01,snap2.csv:2026-11-01,snap3.csv:2026-12-01 \
  --preset balanced --min-loss 500 --unit rub
```

- Поддерживает 2-файловый формат BILLmanager 6: `<services.csv>+<clients.csv>:<YYYY-MM-DD|RFC3339>`.
- Флаги: `--preset balanced|money|urgency|status|all`, `--min-loss <руб>`, `--unit rub|minor`, `--confirm-drop`, `--json`.
- Выводит в stdout (и в JSON):
  - число уникальных клиентов с исходами (`events_total`, разбивка `renewed`/`churned`/`mixed` и `service_events_total`);
  - раздельно `[Все клиенты]` и `[Только active]`: `base_churn_rate`, `high_churn_rate` (`score >= 70`), `queue_share` (доля клиентов в очереди), `churn_recall` (полнота захвата ушедших очередью) и `lift`;
  - MRR-метрики (`total_churned_mrr_minor`, `high_churn_mrr_minor`, `high_churn_mrr_share`, `revenue_lift`) и калибровку по корзинам `score_bins` (`0-39`, `40-54`, `55-69`, `70-84`, `85-100`);
  - предупреждения `large_gap_warning` (шаг > 14 дн.) и `small_sample_warning` (`events_total < 50`).

### `norisk stats`

```bash
norisk stats --db ./data/norisk.db --days 7
```

- Флаги: `--db` (по умолч. `NORISK_DB_PATH` или `./data/norisk.db`), `--days` (по умолч. `7`), `--json`.
- Выводит воронку Product Radar (`product_events`), **операционную сводку по БД** (`score_runs`, активные `work_assignments`, долю отработки очереди и `action_logs`), источники (`referrer_host`, `utm_source`) и отзывы (`feedback_entries`).
