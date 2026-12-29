# Контракт маршрутов, экранов и HTMX: NoRisk

> Единый контракт между `internal/web` и `web/templates/` для команды ИИ-агентов. Все маршруты возвращают серверный HTML (`html/template`), а частичные обновления помечены заголовком `HX-Request: true`.

---

## 1. Навигация и общие правила UI

- **4 основных экрана** в левой/верхней панели навигации (+ админ-разделы `Пользователи и роли` `/admin/users` и `Журнал аудита` `/admin/audit` для роли `owner`, а также публичный лендинг `/` / `/landing`, `#calculator`, `/tools/csv-check` и правовые страницы при `NORISK_PUBLIC_LANDING=true`):
  1. `Импорт` (`/import`) — загрузка CSV-снимка (или двух CSV из BILLmanager 6: `file` + `clients_file`), выбор режима распределения очереди (**«С контрольной группой (70/30)»** или **«Все в работу (без контроля)»** до появления активных назначений), скачивание шаблона CSV и сводка последних 10 прогонов; в демо-режиме — карточка управления песочницей («Загрузить День 1», «Сбросить песочницу» / «Сбросить к Дню 1»).
  2. `Очередь` (`/queue`) — селект **«Выборка»** («Рабочая очередь», «Контрольная группа» read-only, «Низкий риск < 70», «Без оценки»), поиск `q` (имя, ID, email, телефон с учётом кириллицы/«ё»), быстрые фильтры сигналов (`all`, `suspended`, `expiring_3d`, `vip`), сортировка, выгрузка CSV (`GET /queue/export.csv`) и быстрый пропуск/отмена через OOB HTMX.
  3. `Клиент` (`/customers/{id}`) — карточка клиента (`email` `mailto:`, `phone` `tel:`, ссылка в BILLmanager), причины риска (топ-3 фактора), таблица услуг, черновик обращения (`DraftEmail` / `DraftShort`, редактируемый `<textarea id="draft-text">` с копированием и `mailto:`), единая форма фиксации результата (`contacted` / `skipped` с общими `reason_tag` и `note`, кнопка **«Отметить и к следующему →»**, «Отменить отметку»), переход «Следующий в очереди →» и обезличивание по 152-ФЗ (подтверждение словом `УДАЛИТЬ`).
  4. `Отчёт` (`/report`) — сравнение рабочей и контрольной групп по уникальным клиентам (учитывается вся рабочая группа целиком, а не только клиенты с контактом) + разбивка рабочей группы по статусу контакта («Связались», «Пропущены», «Без контакта») + строка «VIP-клиенты» + таблица «Причины обращений и потерь» (с фактическим потерянным MRR) + просроченные приостановленные услуги. В демо-режиме на Дне 1 — кнопка «Прокрутить 7 дней (День 8) и рассчитать отчёт» (`POST /demo/advance`). В режиме «Все в работу (без контроля)» отчёт адаптируется: скрывает карточки и строки контрольной группы и показывает спокойное уведомление вместо предупреждения о малой выборке.
- **Единицы и язык:** весь видимый пользователю интерфейс на чистом русском языке (без технических англицизмов и имён переменных окружения в баннерах/кнопках); деньги отображаются в рублях с копейками (`3 750,00 ₽`, источник — целые `*_minor`).
- **Безопасность (сессии, CSRF, 152-ФЗ):**
  - Никакие ПДн (`email`, `display_name`, сырые ячейки CSV, `action_logs.note`) не пишутся в серверные логи и ответы об ошибках.
  - Авторизация оператора через серверную сессию (HttpOnly cookie с `SameSite=Lax`, `Path=/`, `Secure` за HTTPS / `X-Forwarded-Proto: https`):
    - поддержка индивидуальных учётных записей из таблицы `users` с ролями RBAC (`owner`, `senior_operator`, `operator`), паролями PBKDF2-HMAC-SHA256 (`600 000` итераций, ≥ 10 символов) и мгновенным отзывом сессий через `session_version` при смене роли/пароля/отключении (`internal/storage/auth_audit.go`);
    - если таблица `users` пуста, работает fallback-вход по общему паролю `NORISK_ADMIN_PASSWORD` (constant-time SHA-256, роль `owner`) с вводом `operator_name` (до 64 симв., сохраняется в сессии и пишется в `action_logs.operator_id`);
    - в демо-режиме (`NORISK_DEMO_MODE=true`) на `/login` доступен вход в 1 клик (с полем имени оператора, по умолчанию `«Демо-оператор»`), а на лендинге `/landing` — запуск персональной изолированной песочницы в 1 клик с выбором режима распределения очереди (`ab_70_30` / `all_work`);
    - в шапке и баннере демо-режима показывается русскоязычный бейдж `Демо` и текст: `Включён демо-режим: используются тестовые данные, загрузка произвольных CSV отключена.`;
    - защищённые `POST`/`DELETE` и HTMX-запросы (`HX-Request: true`) без валидной сессии возвращают **`401 Unauthorized`**; обычные браузерные `GET`-запросы защищённых страниц без сессии перенаправляют `303 → /login`; при нехватке прав роли RBAC возвращается **`403 Forbidden`** и пишется событие `role_denied` в `audit_log`.
  - **CSRF-защита** всех изменяющих запросов (`POST`/`DELETE`): проверка `SameSite=Lax` + совпадение заголовка `Origin` (или `Referer`, если задан) с `Host` **+** синхронизаторный CSRF-токен, привязанный к сессии (передаётся через скрытое поле `_csrf` в формах и/или заголовок `X-CSRF-Token` через `hx-headers` на `<body>`). При отсутствии или несовпадении CSRF-токена возвращается **`403 Forbidden`**.
  - **Защита демо-режима от чужих ПДн (`NORISK_DEMO_MODE=true`):** на публичном демо-стенде загрузка произвольных пользовательских CSV через `POST /import` **запрещена (`403 Forbidden`)** — чтобы никто не мог загрузить реальные ПДн клиентов на публичный инстанс. Пользователю доступны встроенные демо-маршруты (`/demo/start`, `/demo/load`, `/demo/advance`, `/demo/reset`) и скачивание пустого шаблона CSV. В рабочем режиме (`NORISK_DEMO_MODE=false`) маршруты `POST /demo/start`, `POST /demo/load`, `POST /demo/advance` и `POST /demo/reset` отключены (`403 Forbidden`), чтобы исключить случайную перезапись или очистку боевой БД.

---

## 2. Таблица HTTP-маршрутов

| Метод и путь | Тип ответа | Что делает | Ошибки / особые состояния |
|---|---|---|---|
| `GET /healthz` | `200 text/plain` (`ok`) | Проверка живости контейнера + ping SQLite (без авторизации) | `503` при недоступной БД |
| `GET /robots.txt` | `200 text/plain` | Правила индексации (`Disallow: /` при `NORISK_PUBLIC_LANDING=false`; разрешены `/`, `/landing`, `/llms.txt`, `/privacy`, `/terms`, `/consent`, `/contacts-requisites`, `/tools/`, `/static/`, плюс `Clean-param` и `Sitemap` при публичном лендинге) | — |
| `GET /sitemap.xml` | `200 application/xml` | Карта публичных URL (`/`, `/tools/csv-check`, `/privacy`, `/terms`, `/consent`, `/contacts-requisites`, без `/landing`) | `404`, если `NORISK_PUBLIC_LANDING=false` или пуст `NORISK_TRUSTED_ORIGINS` |
| `GET /llms.txt` | `200 text/plain; charset=utf-8` | Структурированное описание продукта для ИИ-поисковиков (GEO), позитивные актуальные факты | `404`, если `NORISK_PUBLIC_LANDING=false` или пуст `NORISK_TRUSTED_ORIGINS` |
| `GET /favicon.ico` | `200 image/png` | Отдаёт встроенный `static/favicon-120.png` (`Cache-Control: public, max-age=86400`) | — |
| `GET /landing` | `200 HTML` | Публичный лендинг с превью очереди, калькулятором потерь `#calculator` (`web/static/churn-calc.js`), JSON-LD `@graph`, выбором режима демо и формой обратной связи (rate-limit `30/5m` по IP) | `404` при `NORISK_PUBLIC_LANDING=false`; `429` при превышении лимита |
| `GET /tools/csv-check` | `200 HTML` | Локальный валидатор CSV-выгрузок (совместимость с BILLmanager 6) (`web/static/csv-validator.js`, UTF-8 / Windows-1251, `,`/`;`, 1 или 2 файла, 5-колоночный режим, скачивание шаблонов, 0 сетевых запросов при проверке) | `404` при `NORISK_PUBLIC_LANDING=false` |
| `GET /privacy`, `GET /terms`, `GET /consent`, `GET /contacts-requisites` | `200 HTML` | Правовые страницы, отдельное согласие на обработку ПДн (`/consent`, версия `2026-12-v1`) и реквизиты оператора (`NORISK_OPERATOR_*`, валидация email) с JSON-LD `BreadcrumbList` | `404` при `NORISK_PUBLIC_LANDING=false && NORISK_DEMO_MODE=false` |
| `POST /feedback` | `303 /landing?feedback=ok#feedback` или HTMX `feedback_result` | Сохраняет отзыв в `feedback_entries` с полями согласия `consent_accepted_at` (RFC3339) и `consent_version` (honeypot `website`, чекбокс `privacy_consent`, длина 3..2000 симв., rate-limit по IP/сессии/глобально) | `404` при `NORISK_PUBLIC_LANDING=false`; `422` при ошибке валидации; `429` при превышении лимитов |
| `GET /login`, `POST /login`, `POST /logout` | HTML / `303` | Вход (индивидуальный логин/пароль из `users` или fallback `NORISK_ADMIN_PASSWORD` + `operator_name`) и выход оператора (HttpOnly cookie + очистка серверной сессии, демо-песочницы и связанных `pending_token`) | `401` при неверных учётных данных или пустом `operator_name`; `429` при превышении лимита (`GET /login` `60/5m`, `POST /login` `10/5m` IP/логин или `20/5m` в демо) |
| `GET /` | `303 → /queue` (или `200` лендинг) | При `NORISK_PUBLIC_LANDING=true` для неавторизованного пользователя рендерит лендинг (включая `#calculator`); для авторизованного — `303 → /queue` (или `/import`, если завершённых снимков ещё нет) | — |
| `GET /import` | HTML | *(RBAC: `owner`, `senior_operator`)* Форма загрузки CSV (`file`, опциональный `clients_file`, дата среза, единицы «Рубли» / «Копейки», выбор режима распределения очереди `70/30` или `100/0` для `owner`, если активных назначений ещё нет), ссылка «Скачать шаблон CSV» (`GET /demo/template.csv`), история последних 10 прогонов. В демо-режиме — карточка управления песочницей («Загрузить День 1», «Сбросить песочницу» / «Сбросить к Дню 1») | `403` для роли `operator`; пустое состояние с подсказкой формата CSV (UTF-8 / Windows-1251, `,` или `;`) |
| `POST /import` | HTML / HTMX-фрагмент `#import-result` | *(RBAC: `owner`, `senior_operator`)* Валидация CSV (или двух CSV: `file` + опциональный `clients_file`) → единая транзакция: предохранитель > 20 % → закрытие истёкших окон → умный diff услуг + `ServiceEvent` → `UPSERT` + скоринг v2 → назначение sticky-когорт (`FR-001`, `FR-002`, `FR-004`). Показывает счётчик пропущенных промежуточных статусов и предупреждение режима «Только сроки и статусы» (`limited_data_mode`). Семафор до 2 одновременных импортов | `403` в демо-режиме (защита от чужих ПДн), для `operator` или при попытке `senior_operator` изменить `control_percent`; `422` (`{row, field, code, message}` **без сырых значений**); `409` (`awaiting_confirm` или `ErrOutOfOrderSnapshot`); `429` при переполнении очереди импорта |
| `POST /demo/start` | `303 → /queue` | *(Только при `NORISK_DEMO_MODE=true`)* Принимает `queue_mode` (`ab_70_30` или `all_work`), создаёт для сессии изолированную SQLite-песочницу из эталонного шаблона Снимка 1 (или переподключает при смене режима), открывает сессию демо-оператора и перенаправляет в `/queue` (rate-limit `10/5m` по IP, cooldown `60s` при смене `queue_mode`) | `403`, если `NORISK_DEMO_MODE=false` или неверный CSRF; `400` при некорректном `queue_mode`; `429` при превышении лимита/cooldown |
| `POST /demo/load` | HTML / HTMX `#import-result` (или `303`) | *(Только при `NORISK_DEMO_MODE=true`)* Загружает встроенный через `embed.FS` тестовый снимок (`step=1` — «День 1» с поддержкой `queue_mode`, `step=2` — «День 8», `step=all` или `step=advance`, `source='demo'`) через тот же `ingest`-пайплайн | `403`, если `NORISK_DEMO_MODE=false`; `400` при некорректном `step`/`queue_mode`; `429` при cooldown |
| `POST /demo/advance` | `303 → /report` (или `HX-Redirect`) | *(Только при `NORISK_DEMO_MODE=true`)* Прокручивает песочницу к Дню 8: сохраняет действия пользователя, добавляет детерминированные контакты команды за неделю для неотработанных клиентов `work`/`vip_work` и загружает `demo/snapshot_2.csv` (идемпотентно, `redirect=/report\|/import\|/queue`) | `403`, если `NORISK_DEMO_MODE=false` |
| `POST /demo/reset` | `303 → /import` (или HTMX `#import-result`) | *(Только при `NORISK_DEMO_MODE=true`)* Полностью очищает тестовые данные демо-БД в транзакции (сохраняя/применяя `queue_mode` и пересиживая Снимок 1 при `NORISK_DEMO_AUTOSEED=true`) | `403`, если `NORISK_DEMO_MODE=false`; `429` при cooldown |
| `GET /demo/template.csv` | `200 text/csv; charset=utf-8` | Скачивание эталонного шаблона CSV с заголовками и 1–2 тестовыми строками без реальных ПДн (доступно в обоих режимах для авторизованного оператора) | — |
| `GET /queue` | HTML / HTMX `#queue-table` | Очередь клиентов (`erased_at IS NULL`). Селект **«Выборка»** (`tab=work\|control\|low_risk\|no_score`, по умолч. `work`: `work` + `vip_work`), `min_loss` (в рублях), `status=all\|pending\|contacted\|skipped`, быстрый фильтр `signal=all\|suspended\|expiring_3d\|vip`, поиск `q` (по имени, ID, email, телефону с регистронезависимым сравнением и заменой `ё→е`), `sort=loss_desc\|loss_asc\|risk_desc\|risk_asc\|client_asc\|client_desc\|status_asc\|status_desc` (для `no_score` — `SHA256(split_salt + ":" + external_id)` по умолчанию или `client_*`), `page`. В шапке показан активный режим, пороги и кнопка «Экспорт CSV». В строках `work` — дата окончания услуги и быстрый пропуск/отмена с OOB-обновлением (`#queue-row-{id}` / `#queue-table`, `#queue-header-cta`, `#queue-kpi-strip`, сайдбар) | Вкладка контрольной группы не содержит кнопок действия и черновика; пустое состояние «Сначала загрузите снимок» или «Нет клиентов по текущему фильтру» |
| `GET /queue/export.csv` | `200 text/csv; charset=utf-8` | *(RBAC: `owner`, `senior_operator`)* Экспорт отфильтрованной очереди (`tab`, `min_loss`, `status`, `signal`, `q`, `sort`) без `erased_at IS NOT NULL`: UTF-8 BOM, `Cache-Control: no-store`, защита от CSV Formula Injection (`sanitizeCSVFormulaCell` нейтрализует `=`, `+`, `-`, `@`, `\t`, `\r` префиксом `'`) | `403` для `operator`; перенаправляет на `/login` (GET) без сессии |
| `GET /customers/{id}` | HTML | Карточка клиента: бейдж оценки риска (или «Нет оценки»), MRR под риском и ближайший платёж, причина риска и топ-3 фактора (с корректным знаком для отрицательных бонусов вроде `-10`), кликабельные `mailto:` и `tel:`, кнопка «Открыть в BILLmanager ↗» (при `NORISK_BILLING_ACCOUNT_URL`), таблица услуг, когорта, редактируемый черновик обращения (`#draft-text` с `DraftEmail` по умолчанию и атрибутами `data-draft-short` / `data-draft-email`, кнопка «Написать» `mailto:` и «Копировать»), единая форма фиксации результата (`contacted` / `skipped` + **«Отметить и к следующему →»** `?next=1`, общие `reason_tag` и `note`, кнопка «Отменить отметку»), «Следующий в очереди →» (с сохранением `min_loss`, `sort`, `return_to`) и форма обезличивания ПДн (`confirm=УДАЛИТЬ`, только для `owner`) | `404`, если клиент не найден или уже обезличен (`erased_at IS NOT NULL`). Если клиент в контрольной группе — блок действий и черновик скрыты |
| `POST /customers/{id}/actions` | HTMX-фрагмент `#action-panel`, OOB-пакет `queue_action_oob`, `HX-Redirect` (`?next=1`) или `303` | Сохраняет действие оператора (`status=contacted\|skipped\|undone`, `note`, опциональный обезличенный `reason_tag`, `score_at_action`, `operator_id` из сессии) (`FR-003`) для рабочей группы и VIP-клиентов. При `source=queue` (HTMX) выполняет OOB-свап строки/таблицы, KPI, `#queue-header-cta` и бейджа сайдбара. В публичном демо действует rate-limit (`60/5m` IP/сессия, `500/1h` глобально) | `409`, если клиент в контрольной группе, обезличен или не имеет активного назначения; `400` при некорректном `reason_tag`/`status`/`note`; `429` при превышении лимита в публичном демо |
| `POST /customers/{id}/erase` | `303 → /queue?erased=1` (или `HX-Redirect`) | *(RBAC: только `owner`)* **Обезличивание ПДн по 152-ФЗ:** в одной транзакции сохраняет salted SHA-256 tombstone в `erased_external_ids`, обновляет `accounts` (`external_id = 'erased:' || <random_hex>`, `display_name = NULL`, `email = NULL`, `phone = NULL`, `erased_at = <now>`), обезличивает `services`, очищает `action_logs.note = NULL` (сохраняя `reason_tag`), деактивирует `work_assignments.is_active = 0`, удаляет `account_cohorts`, очищает RAM-буфер `PendingStore.PurgeExternalID`, сбрасывает WAL (`PRAGMA wal_checkpoint(TRUNCATE)`), пишет запись в `audit_log` и обезличенную строку в лог | Требует `confirm=УДАЛИТЬ` (`400` при несовпадении), роль `owner` (`403` для других ролей), валидную сессию и CSRF-токен; `429` при cooldown в публичном демо |
| `GET /report` | HTML / HTMX `#report-body` | Отчёт за окно (`window=30\|60\|90`, по умолч. `30`) и единый порог потерь. В режиме с контрольной группой: сравнение всей рабочей и контрольной групп по уникальным клиентам (доли продлений среди клиентов с исходом и по всей группе, сумма продлений ₽, просроченные приостановленные услуги), разбивка рабочей группы («Связались», «Пропущены», «Без контакта»), секция «VIP-клиенты» и таблица «Причины обращений и потерь» (теги причин, число клиентов, ушедших и фактический потерянный месячный MRR `LostMRRMinor`). В демо-режиме на Дне 1 — кнопка «Прокрутить 7 дней (День 8) и рассчитать отчёт» (`POST /demo/advance`), после расчёта — «Сбросить к Дню 1» (`POST /demo/reset`). В режиме без контроля (`control_percent == 0 && control_assigned == 0`): заголовок «Отчёт по продлениям и удержанию», спокойная инфо-плашка без жёлтого алерта, 3 KPI-карточки рабочей группы, таблицы без строки «Контрольная группа» | При `< 20` клиентов с исходами в рабочей или контрольной группе (в режиме с контролем) — жёлтый баннер предупреждения. Если исходов нет — информационное сообщение |
| `GET /admin/users`, `POST /admin/users` | HTML / `303 → /admin/users` | *(RBAC: только `owner`)* Управление индивидуальными аккаунтами команды: список пользователей (`id`, `username`, `display_name`, `role`, `is_active`, `session_version`) и создание нового пользователя (`username`, `display_name`, `role`, `password` ≥ 10 симв.) с записью `user_created` в `audit_log` | `403` для `senior_operator` и `operator`; `422` при слабом пароле / некорректной роли; `409` при дубликате `username` |
| `POST /admin/users/{id}/role`, `POST /admin/users/{id}/toggle` | `303 → /admin/users` | *(RBAC: только `owner`)* Смена роли (`owner` / `senior_operator` / `operator`) или включение/отключение пользователя с инкрементом `session_version` (отзыв активных сессий) и записью `user_updated` / `user_disabled` в `audit_log` | `403` для не-`owner`; `409` при попытке понизить/отключить себя или последнего активного `owner` |
| `GET /admin/audit` | HTML | *(RBAC: только `owner`)* Просмотр последних 200 записей неизменяемого журнала `audit_log` (`login_success`, `login_failed`, `role_denied`, `user_created`, `user_updated`, `user_disabled`, `erase`, `import_*`) без ПДн и заметок | `403` для `senior_operator` и `operator` |

### Матрица RBAC (`owner` / `senior_operator` / `operator`)

| Операция / маршрут | `owner` | `senior_operator` | `operator` |
|---|---|---|---|
| Очередь, карточка клиента, отчёт (`/queue`, `/customers/{id}`, `/report`) | Да | Да | Да |
| Действия по `work`/`vip_work` (`POST /customers/{id}/actions`) | Да | Да | Да |
| Импорт CSV (`GET/POST /import`) и экспорт (`GET /queue/export.csv`) | Да | Да | Нет (`403`) |
| Изменение `control_percent` при импорте | Да | Нет (`403`) | Нет (`403`) |
| Обезличивание клиента по 152-ФЗ (`POST /customers/{id}/erase`) | Да | Нет (`403`) | Нет (`403`) |
| Админка пользователей и аудит-лог (`/admin/users*`, `/admin/audit`) | Да | Нет (`403`) | Нет (`403`) |

### Изолированные per-session демо-песочницы

- В `NORISK_DEMO_MODE=true` менеджер `SandboxManager` (`internal/web/sandbox.go`) при старте готовит эталонные шаблоны SQLite (`ab_70_30` и `all_work`).
- При `POST /demo/start` (или входе через `/login`) для сессии клонируется персональная file-backed SQLite-база (`sandbox_id` хранится строго в серверной сессии).
- Доступ к открытым `*sql.DB` ограничен LRU-пулом (`NORISK_DEMO_SANDBOX_OPEN_POOL=10`), общее число песочниц ограничено (`NORISK_DEMO_MAX_SANDBOXES=40`), неактивные песочницы удаляются по TTL (`NORISK_DEMO_SANDBOX_TTL=20m`) и при `POST /logout`, а при исчерпании квоты включается безопасный read-only fallback.
- Аналитика воронки (`product_events`) и отзывы (`feedback_entries`) остаются в основной БД, а не внутри временных песочниц.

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

## 5. Команды CLI (`norisk <command>`)

### `norisk backtest` (`FR-006`)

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

### `norisk anonymize` (подготовка обезличенных CSV по 152-ФЗ)

```bash
norisk anonymize --in services.csv --clients clients.csv --out anon.csv \
  --salt-file ./anon.salt --init-salt --date-mode shift --quantize-step 100 --k-min 5
```

- Детерминированно хеширует `account_id` и `service_id` через `HMAC-SHA256`, удаляет ПДн-колонки по строгому allowlist, нейтрализует формулы CSV и сканирует выходные ячейки на случайные email/телефоны.
- Флаги:
  - `--in`, `--out` — входной и выходной CSV;
  - `--clients` — опциональный `clients.csv` (раздельная выгрузка BILLmanager 6);
  - `--salt-file` — путь к файлу соли (≥ 16 байт; fallback — `NORISK_ANONYMIZE_SALT`);
  - `--init-salt` — создать файл соли из 32 случайных байт (`0600`), если отсутствует;
  - `--keep-plan-name` — сохранить очищенный `plan_name` вместо `plan_<hash8>`;
  - `--unit rub|minor` — единицы цен во входном файле;
  - `--db-salt-check <db>` — проверить, что соль анонимизации не совпадает с `pii_hash_salt` рабочей БД;
  - `--date-mode exact|shift|week|month` — режим обобщения дат (per-account сдвиг или округление до недели/месяца);
  - `--quantize-step <руб>` — шаг округления `price` и `balance` в рублях (`0` = выключено);
  - `--k-min <k>` — минимальный размер группы k-анонимности и порог слияния редких тарифов в `other_plan` (`0` = выключено);
  - `--strict-k` — завершиться с ошибкой без записи файла, если `k`-анонимность не достигнута.

### `norisk backup` и `norisk restore` (горячие зашифрованные бэкапы + replay 152-ФЗ)

```bash
norisk backup --db ./data/norisk.db --out ./backups/norisk-2026-12-25.nrbk \
  --key-file ./backup.key --init-key --tombstones-out ./backups/tombstones.nrbk --retention-days 14

norisk restore --in ./backups/norisk-2026-12-25.nrbk --db ./data/norisk.db \
  --key-file ./backup.key --tombstones ./backups/tombstones.nrbk --force
```

- `norisk backup`: делает консистентный снимок работающей WAL-БД через `VACUUM INTO`, проверяет `PRAGMA integrity_check`, шифрует AES-256-GCM (`--key-file` или `NORISK_BACKUP_KEY` — 32 байта / 64 hex-символа), опционально сохраняет объединённый зашифрованный реестр tombstones (`--tombstones-out`) и удаляет старые бэкапы (`--retention-days`).
- `norisk restore`: расшифровывает дамп, проверяет целостность, при передаче `--tombstones` повторно применяет все обезличивания 152-ФЗ (`EraseAccount` + очистка WAL) до запуска сервера. Флаг `--force` разрешает перезапись существующей БД.

### `norisk sync-billmanager` (read-only автоимпорт из BILLmanager 6 API)

```bash
norisk sync-billmanager --db ./data/norisk.db --control-percent 30 --min-loss-rub 500
```

- Флаги: `--db`, `--as-of <YYYY-MM-DD|RFC3339>`, `--dry-run`, `--confirm-drop` (разрешить `> 20 %` пропажи активных услуг), `--control-percent` (`0..50`), `--min-loss-rub`.
- Конфигурация из env: `NORISK_BILLMANAGER_URL` (строго `https://`), `NORISK_BILLMANAGER_TOKEN`, `NORISK_BILLMANAGER_ALLOW_PRIVATE_NET` (`false` по умолчанию; `true` для закрытой локальной сети), `NORISK_SYNC_TIMEOUT_SEC` (`60`).
- Блокирует HTTP-редиректы, `userinfo`, query/fragment и SSRF (loopback/link-local/RFC1918/IPv6-ULA); жёстко отключена при `NORISK_DEMO_MODE=true`.

### `norisk digest` (дайджест в Telegram / Webhook строго без ПДн)

```bash
norisk digest --db ./data/norisk.db --top 10 --public-origin https://norisk.example.com
```

- Флаги: `--db`, `--top` (`1..50`, по умолч. `10`), `--dry-run` (печать текста и JSON без отправки), `--force` (отправить повторно для того же `run_id`), `--public-origin`.
- Отправляет только `SafeDigestPayload` (счётчики, суммарные потери в минорных единицах, алерты, суррогатный `account_id` и путь `/customers/{id}` — без ФИО, email, телефона, `external_id`, `plan_name` и заметок).
- Каналы из env: `NORISK_TELEGRAM_BOT_TOKEN` + `NORISK_TELEGRAM_CHAT_ID` и/или `NORISK_NOTIFY_WEBHOOK_URL` (+ `NORISK_NOTIFY_WEBHOOK_SECRET`). Для webhook добавляется HMAC-SHA256 подпись тела в заголовке `X-NoRisk-Signature: sha256=<hex>`. Дедупликация по `app_meta.last_digest_run_id`; отключена при `NORISK_DEMO_MODE=true`.

### `norisk users` (управление учётными записями RBAC)

```bash
norisk users add --db ./data/norisk.db --username alice --display-name "Алиса" --role senior_operator --password-env NEW_USER_PASS
norisk users list --db ./data/norisk.db
norisk users set-role --db ./data/norisk.db --username alice --role owner
norisk users reset-password --db ./data/norisk.db --username alice --password-env NEW_USER_PASS
norisk users disable --db ./data/norisk.db --username alice
norisk users enable --db ./data/norisk.db --username alice
```

- Подкоманды: `add`, `list`, `set-role`, `reset-password`, `disable`, `enable`. Пароль передаётся через `--password` или `--password-env` (минимум 10 символов); все операции записываются в `audit_log`.
