# Самопроверка безопасности — NoRisk (MVP, история P1)

- **Дата проверки:** 2026-12-25 (после Волн 1–3)
- **Охват:** Go HTTP/HTMX-сервер и CLI (`backtest`, `stats`, `anonymize`, `backup`, `restore`, `sync-billmanager`, `digest`, `users` в `cmd/norisk`, `internal/`), шаблоны и статика (`web/`), демо-фикстуры (`web/demo/`, `docs/fixtures/`), конфиги (`Dockerfile`, `docker-compose.yml`, `deploy/Caddyfile.example`, `.gitignore`, `.github/workflows/ci.yml`), история git (`git log --all`), Playwright E2E.
- **Итог аудита:** **ПРОЙДЕНО** — критических и высоких уязвимостей (`Critical` / `High`) не найдено.
- **Команды проверки:**
  - `npm test` (все Go-тесты с `-race`, `go vet` и Playwright E2E-тесты в Chromium, включая XSS-проверку)
  - `go run golang.org/x/vuln/cmd/govulncheck@v1.1.4 ./...` — `No vulnerabilities found.` (также добавлен в `.github/workflows/ci.yml`)
  - `npm audit --audit-level=moderate` — `0 vulnerabilities`
  - `git log --all --stat -- .env '*.env' '*secret*' '*key*'` — секретов в истории git нет
- **CLI-поверхность `norisk backtest` (`cmd/norisk/main.go`, `internal/backtest/backtest.go`):** работает локально в изолированной in-memory SQLite без записи ПДн на диск, не открывает HTTP-порт, не требует `NORISK_ADMIN_PASSWORD`, отклоняет лишние позиционные аргументы без вывода сырых значений и не включает сырые ПДн в ошибки валидации (подтверждено тестами `TestRunInvalidCSVDoesNotLeakPII` и `TestRunBacktestUnexpectedPositionalArgs`).

---

## 1. Ключи и секреты

- **Где хранятся пароли и секреты:**
  - Секреты аутентификации, шифрования и интеграций (`NORISK_ADMIN_PASSWORD`, `NORISK_BACKUP_KEY`, `NORISK_ANONYMIZE_SALT`, `NORISK_BILLMANAGER_TOKEN`, `NORISK_TELEGRAM_BOT_TOKEN`, `NORISK_NOTIFY_WEBHOOK_SECRET`) передаются только через env или файлы ключей `0600` (`internal/config/config.go`, `cmd/norisk/main.go`). В коде, шаблонах и `docker-compose.yml` захардкоженных паролей по умолчанию нет (`${NORISK_ADMIN_PASSWORD:-}`).
  - Индивидуальные аккаунты в таблице `users` хранят пароли в формате PBKDF2-HMAC-SHA256 (`600 000` итераций, 16-байтная случайная соль, проверка через `subtle.ConstantTimeCompare`, минимальная длина пароля 10 символов; `internal/storage/auth_audit.go`). При смене роли, сбросе пароля или отключении пользователя инкрементируется `session_version`, немедленно отзывая активные сессии.
  - При `NORISK_DEMO_MODE=false` (боевой режим по умолчанию) сервер **отказывается запускаться**, если `NORISK_ADMIN_PASSWORD` пуст (используется также как fallback-учётка `owner`, если таблица `users` пуста).
  - Проверка fallback-пароля `NORISK_ADMIN_PASSWORD` на `POST /login` выполняется в постоянном времени через SHA-256 + `crypto/subtle.ConstantTimeCompare` (`internal/web/server.go`).
  - Внутренние токены (`session.ID`, `session.CSRFToken`, `pending_token`, соль `pii_hash_salt` в `app_meta`, псевдонимы обезличенных клиентов `erased:<hex>`) генерируются криптостойким `crypto/rand`.
- **`.env` и история git:**
  - Файлы `.env`, `*.db`, `*.db-wal`, `*.db-shm`, `/norisk`, `node_modules/`, `.agents/` внесены в `.gitignore`.
  - По всей истории `git log --all` проверено отсутствие `.env`, `*.db`, `*.key`, `*.pem`, API-ключей, токенов и реальных паролей — **не найдено**.
  - Все email в `web/demo/snapshot_1.csv`, `web/demo/snapshot_2.csv`, `web/demo/template.csv` и `docs/fixtures/*.csv` используют только синтетические домены RFC 2606 (`*.example.test`, `@example.invalid`). Реальных ПДн в репозитории нет.
- **Видимость в браузере и логах:**
  - В `web/static/app.js`, `web/templates/*.html` и HTTP-ответах пароли и секреты **не передаются**. В DOM передаётся только сессионный CSRF-токен (`layout.html`).
  - Сессионная cookie `norisk_session`: `HttpOnly: true`, `SameSite: Lax`, `Path: "/"`, `Secure: true` при `NORISK_COOKIE_SECURE=true` / `r.TLS != nil` / `X-Forwarded-Proto: https` (строго от `NORISK_TRUSTED_PROXIES`), TTL `12h` (pre-auth — `15m`), обязательная ротация ID при входе (защита от Session Fixation).
  - В структурированных логах (`slog`) не пишутся пароли, введённое `operator_name` при ошибке входа и сырые ячейки CSV (проверено тестами `TestLoginRateLimit429_AuditLogNoSecret_AndFailDelay` и `TestImportValidation422AndZeroPIILeak`).

---

## 2. Вредный ввод (`<script>` / XSS; вместо Prompt injection)

В MVP **нет ИИ/LLM-функции** (`docs/spec.md` §6): скоринг и шаблон черновика обращения строятся на прозрачных детерминированных правилах без внешних API. Поэтому проверены все пользовательские поля ввода на `<script>` и HTML/атрибут-инъекции.

**Защитные механизмы:**
- Все страницы и фрагменты рендерятся строго через Go `html/template` с контекстным автоэкранированием.
- В кодовой базе **0** использований `template.HTML`, `template.URL`, `template.CSS`, `template.HTMLAttr`, `template.JSStr`, `innerHTML`, `insertAdjacentHTML`, `document.write`, `eval`, `new Function`, `hx-on*`, `javascript:`. Единственное использование `template.JS` — вывод структурированного JSON-LD `<script type="application/ld+json">` на публичных страницах (`buildLandingJSONLD`, `buildLegalJSONLD`), который сериализуется строго через `encoding/json.Marshal` (экранирует `<`, `>`, `&` в `\u003c`, `\u003e`, `\u0026`) без ослабления CSP (`script-src 'self'`).
- Настройки внешней ссылки биллинга `NORISK_BILLING_ACCOUNT_URL` проходят строгую валидацию в `internal/config/config.go` (`http`/`https`, непустой `Host`, обязательный плейсхолдер `{account_id}`, запрет `User`/userinfo и подстановки в authority — схема и хост неизменны при разных `account_id`), а при рендере `buildBillingAccountURL` экранирует `{account_id}` отдельно через `url.PathEscape` (плюс `.` → `%2E`, `..` → `%2E%2E`) для пути и `url.QueryEscape` для query/fragment.
- В `web/static/app.js` вывод текста в DOM идёт только через `.textContent` / `.value`.
- На всех ответах выставляются заголовки:
  - `Content-Security-Policy: default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; form-action 'self'; frame-ancestors 'none'; base-uri 'self'`
  - `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: same-origin`, `Cache-Control: no-store` (для динамических страниц)
  - `Strict-Transport-Security: max-age=31536000; includeSubDomains` и `301` с `www.<apex>` → `<origin>` теперь выставляются самим Go-сервером в `securityHeadersMiddleware`.
- В `<meta name="htmx-config">` (`web/templates/layout.html`) явно заданы `"allowEval":false,"allowScriptTags":false`.

**Результаты проверок (Go `TestXSSRegression_EscapedAcrossLoginActionsAndCSV` + Playwright `tests/guardrails/xss-injection-escaped-in-browser.spec.ts`):**

| Поле / поверхность | Что ввели | Что получили | Статус |
|---|---|---|---|
| `operator_name` на `POST /login` (неверный пароль, `401`) | `"><img src=x onerror=alert(1)>` | В HTML возвращается экранированное `&#34;&gt;&lt;img...`, сырого тега нет | Защищено |
| `operator_name` после входа (шапка `GET /queue` и история действий) | `<script>alert(1)</script>` (в браузере: `<script>window.__xss=1</script>`) | Отображается как буквальный текст (`&lt;script&gt;...`), `window.__xss === undefined`, `0` диалогов и нарушений CSP | Защищено |
| CSV: `display_name`, `plan_name`, `email` (`POST /import` → `/queue`, `/customers/{id}`, `<textarea id="draft-text">`) | `<script>alert(1)</script>`, `</textarea><script>alert(1)</script>`, `"><img src=x onerror=alert(1)>` | Все значения экранируются в ячейках, заголовках, `aria-label` и внутри `<textarea>` (закрытие `</textarea>` невозможно) | Защищено |
| `note` в `POST /customers/{id}/actions` (HTMX `#action-panel` и reload) | `<script>alert(1)</script> "><img src=x onerror=alert(1)>` | Сохраняется параметризованным SQL и выводится как текст (`&lt;script&gt;...`), `window.__xss === undefined`, `0` диалогов | Защищено |
| URL-параметры `/queue?tab=...&status=...&min_loss=...` и `/report?window=...&min_loss=...` | `<script>alert(1)</script>`, `"><img src=x onerror=alert(1)>` | Серверный allowlist / парсинг чисел сбрасывает значения к безопасным дефолтам, пейлоад в HTML отсутствует | Защищено |

**CSV Formula Injection (`=CMD|...`):** для выгрузки `GET /queue/export.csv` реализована обязательная нейтрализация опасных ячеек через `sanitizeCSVFormulaCell` (`internal/web/handlers_queue.go`): любая непустая строковая ячейка, начинающаяся (с учётом ведущих пробельных символов) с `=`, `+`, `-`, `@`, `\t` или `\r`, экранируется префиксом одинарной кавычки `'`; ответ отдаётся с `Cache-Control: no-store` и UTF-8 BOM. Защита покрыта регрессионным тестом в `internal/web/wave2_3_test.go` и E2E-проверкой. Статичный шаблон `GET /demo/template.csv` содержит только встроенные синтетические строки.

---

## 3. Авторизация, проверка прав и подмена ID (IDOR)

### Как пользователь входит в систему
- **Боевой режим (`NORISK_DEMO_MODE=false`):** `POST /login` требует pre-auth cookie, валидный CSRF-токен, совпадение `Origin`/`Referer`, непустое `operator_name` (≤ 64 симв.) и пароль `NORISK_ADMIN_PASSWORD` (constant-time SHA-256). Действует rate-limit (`10` неудач за `5 мин` → `429 Too Many Requests` + `Retry-After`) и задержка `250ms` на каждую неудачу. После успеха выполняется ротация ID сессии. Демо-маршруты `/demo/load`, `/demo/advance`, `/demo/reset` и `/demo/start` жёстко возвращают `403`. Для `GET /login` без валидной cookie действует per-IP лимит `60` запросов за `5 мин` (`429` + `Retry-After` без создания pre-auth сессии).
- **Демо-режим (`NORISK_DEMO_MODE=true`):** вход в 1 клик без пароля на синтетических данных (CSRF + `Origin` + ротация сессии сохраняются; на демо `POST /login` действует лимит `20` попыток за `5 мин` с IP до ротации сессии). `POST /import` заблокирован с `403 Forbidden` **до чтения и буферизации тела запроса**, чтобы исключить загрузку чужих ПДн (152-ФЗ).
- **Защита от CSV DoS (`POST /import`):** в парсере заданы жёсткие лимиты `MaxCSVSizeBytes = 20 MiB` на файл, `MaxCSVColumns = 256`, `MaxTotalCSVRecords = 150 000` (включая пропущенные промежуточные статусы), `MaxCSVRows = 100 000` валидных строк данных; `maxMultipartMemoryBytes = 41 MiB` удерживает двойную загрузку `services.csv + clients.csv` строго в RAM без создания временных файлов на диске (152-ФЗ); семафор `importSem` ограничивает сервер до `2` одновременных импортов (при переполнении — `429 Too Many Requests` + `Retry-After: 5`).
- **Публичный лендинг и защита от злоупотреблений (`NORISK_PUBLIC_LANDING=true`):**
  - Извлечение IP для rate-limit и проверка HTTPS в `isSecureRequest` учитывают `NORISK_TRUSTED_PROXIES` (список CIDR; по умолчанию пуст — заголовки `X-Forwarded-For`, `X-Real-IP` и `X-Forwarded-Proto` игнорируются, используется `r.RemoteAddr`; при совпадении `r.RemoteAddr` с доверенной сетью для IP берётся последний недоверенный адрес из `X-Forwarded-For` либо `X-Real-IP`, а для `Secure` — правое значение `X-Forwarded-Proto`). Для Docker bridge (`ports: 127.0.0.1:8080:8080`) за Caddy на хосте указывается `127.0.0.1/32,172.16.0.0/12` (так как контейнер видит подключения от шлюза моста `172.17.0.1`/`172.18.0.1`; при запуске бинарника напрямую на хосте достаточно `127.0.0.1/32`, а в Docker при желании можно сузить до точного IP шлюза из `docker network inspect`). IP используется только в оперативной памяти и не сохраняется на диск или в логи.
  - Лимиты публичных эндпоинтов и аналитики: `GET /landing` (и неавторизованный `GET /`) — `30` запросов за `5 мин` по IP (при превышении не создаётся pre-auth сессия и не пишется `landing_view` в `product_events`); `POST /demo/start` — `10` запросов за `5 мин` по IP; `POST /feedback` — `5` отправок за `10 мин` по сессии, `10` запросов за `10 мин` по IP и глобальный потолок `100` записей в `1 час` на инстанс; в публичном демо (`NORISK_DEMO_MODE=true && NORISK_PUBLIC_LANDING=true`) действия `POST /customers/{id}/actions` ограничены `60` за `5 мин` по IP, `60` за `5 мин` по сессии и `500` в `1 час` глобально.
  - Защита `product_events` и автоочистка сроков хранения (retention): для записи событий воронки действует глобальный burst-лимит `1000` записей в `1 час`, фильтр известных ботов/краулеров (`isKnownBotUserAgent`: Googlebot, Yandex, GPTBot, curl и др.) и потолок хранения `100 000` записей; при старте сервера и далее раз в сутки удаляются записи `feedback_entries` старше `1` года и `product_events` старше `90` дней (плюс лишние сверх `100 000`), а при удалении `feedback_entries` сразу выполняется `PRAGMA wal_checkpoint(TRUNCATE)` для очистки WAL от удалённых контактных сообщений.
  - Защита демо-состояния и изоляция песочниц: при `POST /demo/start` для каждой сессии создаётся изолированная file-backed SQLite-песочница из эталонного шаблона (`ab_70_30` / `all_work`) в `SandboxManager` (`internal/web/sandbox.go`) с жёсткими квотами (`NORISK_DEMO_MAX_SANDBOXES=40`, `NORISK_DEMO_SANDBOX_TTL=20m`, LRU-пул `NORISK_DEMO_SANDBOX_OPEN_POOL=10`, read-only fallback при перегрузке). `sandbox_id` хранится только в серверной сессии и никогда не принимается из URL/query. Дополнительно по умолчанию включён `NORISK_DEMO_DESTRUCTIVE_COOLDOWN=60s` (`429` + `Retry-After`) для смены `queue_mode` в `POST /demo/start`, перезагрузки в `POST /demo/load`, `POST /demo/reset` и `POST /customers/{id}/erase` в публичном демо.
  - Предупреждение при небезопасных cookie: старт с `NORISK_DEMO_MODE=true && NORISK_PUBLIC_LANDING=true && NORISK_COOKIE_SECURE=false` пишет `WARN` в лог (`docker-compose.yml` по умолчанию задаёт `NORISK_COOKIE_SECURE=true`).

### Где проверяются права
Все проверки выполняются **строго на сервере** (middleware + сервисный слой `internal/cohort`, `internal/ingest`, `internal/billmanager`, `internal/notify`, `internal/backup`), а не только скрытием кнопок в интерфейсе:

| Механизм | Ответ при нарушении | Где реализовано |
|---|---|---|
| Проверка сессии (`requireAuth`) | `303 -> /login` (GET) / `401` (HTMX и мутации) | `internal/web/middleware.go` |
| Серверный RBAC (`owner` / `senior_operator` / `operator`) и аудит | `403 Forbidden` + запись `role_denied` в `audit_log` | `internal/web/middleware.go`, `server.go`, `handlers_import.go`, `handlers_admin.go` |
| Проверка CSRF (`Origin`/`Referer` + токен) | `403 Forbidden` | `internal/web/middleware.go` |
| Ограничение частоты запросов | `429 Too Many Requests` + `Retry-After` (+ `250ms` delay на `/login`) | `internal/web/ratelimit.go`, `server.go`, `handlers_public.go` |
| Запрет произвольного CSV в демо-режиме | `403 Forbidden` (до чтения тела) | `internal/web/middleware.go`, `handlers_import.go` |
| Запрет действий по `control` / без активного назначения / `erased` | `409 Conflict` | `internal/cohort/service.go`, `handlers_queue.go` |
| SSRF/TLS-политика для исходящих запросов (`sync-billmanager`, `digest`) | Блокировка loopback/link-local/RFC1918 (если не разрешена локальная сеть), редиректов и не-HTTPS URL | `internal/billmanager/billmanager.go`, `internal/notify/notify.go` |

### Может ли пользователь А получить данные пользователя Б, подменив `id`?
- **Модель доступа:** NoRisk работает как **single-tenant** система в контуре одного хостинг-провайдера (или выделенный сервер в РФ) с ролевой моделью RBAC (`owner`, `senior_operator`, `operator`), индивидуальными аккаунтами и неизменяемым журналом `audit_log` (SQLite-триггеры `BEFORE UPDATE` / `BEFORE DELETE`, без ПДн и `action_logs.note`). `operator` не имеет доступа к `/import`, `/queue/export.csv`, `POST /customers/{id}/erase`, `/admin/users` и `/admin/audit`, а `senior_operator` — к смене `control_percent`, `erase` и `/admin/*`. В публичном демо каждая сессия изолирована в собственной SQLite-песочнице (`SandboxManager`).
- **Резервное копирование и анонимизация (152-ФЗ):** `norisk backup` делает консистентный дамп через `VACUUM INTO`, проверяет `PRAGMA integrity_check`, шифрует его AES-256-GCM и поддерживает вынесенный зашифрованный файл tombstones; `norisk restore --tombstones` повторно применяет все обезличивания (`EraseAccount`) до запуска сервера. `norisk anonymize` удаляет ПДн по allowlist колонок, хеширует ID через HMAC-SHA256 (с проверкой `--db-salt-check`), поддерживает обобщение дат, квантование сумм и k-анонимизацию (`--k-min`, `--strict-k`).
- **Проверенные сценарии подмены ID в запросах:**
  1. `POST /customers/{id}/actions` с `id` клиента из `control` / `no_score` / `low_risk` / `erased` → **`409 Conflict`** (на сервере, действие не пишется).
  2. `GET /customers/{id}` с `id` обезличенного (`erased_at IS NOT NULL`) или несуществующего клиента → **`404 Not Found`** без раскрытия ПДн.
  3. `POST /import` с `confirm_drop=true` и чужим `pending_token` из другой сессии → **`403 Forbidden`** (`subtle.ConstantTimeCompare` по `SessionID` в `internal/ingest/pending.go`; токен владельца не сбрасывается).
  4. `POST /customers/{id}/erase` без точного `confirm=УДАЛИТЬ` → **`400 Bad Request`**. При подтверждении в одной `BEGIN IMMEDIATE` транзакции стираются ПДн (`external_id`, `display_name`, `email`, `phone`, `services.external_id`, `services.plan_name`, `action_logs.note`), удаляется запись в `account_cohorts`, сохраняется только salted SHA-256 tombstone в `erased_external_ids` (защита от «воскрешения» при повторном импорте), немедленно очищаются буферы в RAM через `PendingStore.PurgeExternalID(origExternalID)`, а также включены `PRAGMA secure_delete = ON` и `PRAGMA wal_checkpoint(TRUNCATE)`.

---

## 4. Найденные проблемы и план закрытия

### Исправлено в рамках этой проверки
1. **Добавлены регрессионные XSS-тесты (Go + Playwright):** `TestXSSRegression_EscapedAcrossLoginActionsAndCSV` в `internal/web/security_regression_test.go` и `tests/guardrails/xss-injection-escaped-in-browser.spec.ts`.
2. **Усилена конфигурация HTMX (`web/templates/layout.html`):** явно добавлены `"allowEval":false,"allowScriptTags":false` и swap для `400`, `409`, `422`, `429` в `htmx-config` (defense-in-depth поверх строгого CSP).
3. **Нормализация `tab` и `filter_status` в `POST /customers/{id}/actions` (`internal/web/handlers_queue.go`):** приведена к тому же серверному allowlist, что и в `GET /queue`.
4. **Доверие `X-Forwarded-Proto` строго от `NORISK_TRUSTED_PROXIES` (`internal/web/middleware.go`):** `isSecureRequest` проверяет `X-Forwarded-Proto: https` только если `r.RemoteAddr` входит в `NORISK_TRUSTED_PROXIES` (при пустом списке заголовок игнорируется).
5. **Закрыты DoS/лимиты и защита экспорта/JSON-LD (Волны 1–3):** добавлены лимиты `GET /login` (`60/5m`), демо `POST /login` (`20/5m`), демо `POST /customers/{id}/actions` (`60/5m` IP/сессия, `500/1h` глобально), burst cap + фильтр ботов + потолок `100 000` для `product_events`, `PRAGMA wal_checkpoint(TRUNCATE)` при очистке `feedback_entries`, лимиты CSV (`MaxCSVColumns = 256`, `MaxTotalCSVRecords = 150 000`, `41 MiB` RAM для dual-CSV, семафор `importSem` на 2 одновременных импорта), валидация `NORISK_BILLING_ACCOUNT_URL`, нейтрализация CSV Formula Injection в `GET /queue/export.csv` и строгая сериализация JSON-LD через `encoding/json.Marshal`.
6. **Реализованы контуры безопасности Волн 1–3:**
   - Индивидуальный RBAC (`owner` / `senior_operator` / `operator`, PBKDF2-HMAC-SHA256 `600 000` итераций, отзыв сессий через `session_version`, CLI `norisk users`, админка `/admin/users` и append-only `audit_log` на `/admin/audit`);
   - Изолированные per-session демо-песочницы (`SandboxManager`, LRU-пул, TTL, read-only fallback) и дефолт `NORISK_DEMO_DESTRUCTIVE_COOLDOWN=60s`;
   - Горячие зашифрованные бэкапы `VACUUM INTO` + AES-256-GCM + replay 152-ФЗ при `norisk restore`;
   - `norisk anonymize` v2 (обобщение дат, квантование, k-анонимизация, `--db-salt-check`, пост-скан ПДн);
   - SSRF/TLS-политика для `sync-billmanager` и `digest` без ПДн (`SafeDigestPayload`, подпись `X-NoRisk-Signature: sha256=<hex>`);
   - `govulncheck` (`golang.org/x/vuln/cmd/govulncheck@v1.1.4 ./...`) встроен в `.github/workflows/ci.yml` и проверен локально (`No vulnerabilities found.`).

### Предзапускные действия на живом сервере (до открытия боевого/публичного стенда)
| Пункт | Уровень | Текущая мера защиты | Действие при деплое |
|---|---|---|---|
| Реальные реквизиты оператора `NORISK_OPERATOR_*` | Info | В публичном репозитории заданы синтетические плейсхолдеры; при старте с пропусками пишется `WARN` | Задать реальные ФИО/статус/ИНН/email в `.env` на сервере и проверить `/privacy`, `/terms`, `/contacts-requisites` |
| `NORISK_COOKIE_SECURE=true` и `NORISK_TRUSTED_ORIGINS` на живом HTTPS-домене | Medium | В `docker-compose.yml` и `.env.example` по умолчанию задано `true`; при `false` в публичном демо пишется `WARN` | Проверить `NORISK_COOKIE_SECURE=true`, реальный домен в `NORISK_TRUSTED_ORIGINS` и сильные пароли пользователей RBAC / VPN-allowlist на прокси |
| Ручная проверка мобильной вёрстки `390×844` на живом домене | Info | Автотесты Playwright (`390×844`) пройдены локально | Проверить ключевые экраны (`/`, `/tools/csv-check`, `/queue`, `/report`) вручную на живом стенде |
| Тест восстановления бэкапа (`norisk restore`) на сервере | Medium | Логика `VACUUM INTO` + AES-256-GCM + replay 152-ФЗ покрыта `internal/backup/backup_test.go` | Прогнать `norisk backup` и тестовый `norisk restore --tombstones` во временную БД на живом томе |
