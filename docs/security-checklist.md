# Чек-лист безопасности — NoRisk

Сводный чек-лист готовности продукта по 11 разделам безопасности и 152-ФЗ (дополнение к техническому отчёту [`SECURITY.md`](../SECURITY.md)).

Обозначения статусов:
- `ок` — реализовано в коде/конфигах и подтверждено проверкой или тестом в репозитории;
- `в работе` — запланировано или требует выполнения при живом деплое / на следующем этапе;
- `не применимо` — отсутствует в архитектуре MVP (`docs/spec.md`).

---

## 1. Секреты

| Проверка | Статус | Доказательство / комментарий |
|---|---|---|
| Пароли и секреты не захардкожены в коде, шаблонах и конфигах | `ок` | `NORISK_ADMIN_PASSWORD`, `NORISK_BACKUP_KEY`, `NORISK_ANONYMIZE_SALT`, `NORISK_BILLMANAGER_TOKEN`, `NORISK_TELEGRAM_BOT_TOKEN`, `NORISK_NOTIFY_WEBHOOK_SECRET` читаются только из env/файлов (`internal/config/config.go`, `cmd/norisk/main.go`); при `NORISK_DEMO_MODE=false` пустой `NORISK_ADMIN_PASSWORD` блокирует старт сервера. |
| `.env` и локальные БД исключены из git, есть шаблон `.env.example` | `ок` | `.gitignore` исключает `.env`, `*.db`, `*.db-wal`, `*.db-shm`, `/norisk`, `node_modules/`; шаблон с синтетическими значениями добавлен в `.env.example`. |
| История git и публичный репозиторий не содержат реальных ПДн и ключей | `ок` | В фикстурах `web/demo/*.csv` и `docs/fixtures/*.csv` используются только синтетические домены RFC 2606 (`*.example.test`, `@example.invalid`); в `SECURITY.md` зафиксирована проверка `git log --all`. |
| Секреты, введённые пароли и сырые ПДн не пишутся в логи | `ок` | Проверено тестами `TestLoginRateLimit429_AuditLogNoSecret_AndFailDelay`, `TestImportValidation422AndZeroPIILeak`, `TestPublicLandingFlowDemoStartFeedbackResetAndReferrer`, `TestRunInvalidCSVDoesNotLeakPII`. |

---

## 2. Вход и сессии

| Проверка | Статус | Доказательство / комментарий |
|---|---|---|
| Индивидуальные учётные записи операторов и ротация ID сессии при входе | `ок` | Таблица `users` с PBKDF2-HMAC-SHA256 (`600 000` итераций, 16-байтная соль), проверка пароля в постоянном времени (`subtle.ConstantTimeCompare`), отзыв сессий через `session_version` и fallback-владелец по `NORISK_ADMIN_PASSWORD` при пустой таблице `users` (`internal/storage/auth_audit.go`, `internal/web/server.go`). |
| Безопасные флаги cookie (`HttpOnly`, `SameSite=Lax`, `Secure`) | `ок` | `setSessionCookie` (`internal/web/middleware.go`): `HttpOnly: true`, `SameSite: Lax`, TTL `12h` (`15m` pre-auth), `Secure: true` при `NORISK_COOKIE_SECURE=true` или HTTPS; `TestXForwardedProtoUsesLastValueAndCacheControlHeaders`. |
| Защита `/login`, `/landing`, `/demo/start`, `/feedback` от перебора и спама | `ок` | `loginLimiter` (`10` неудач / `5 мин` + задержка `250ms` + `429`), `landingIPLimiter` (`30` / `5 мин`), `demoStartIPLimiter` (`10` / `5 мин`), `feedbackIPLimiter` + `feedbackLimiter` + `feedbackGlobalLimiter` + honeypot `website` (`internal/web/server.go`, `handlers_public.go`). |
| Боевая эксплуатация: обязательный `NORISK_COOKIE_SECURE=true` за HTTPS и отказ от слабого пароля | `в работе (после деплоя)` | При `NORISK_DEMO_MODE=true && NORISK_PUBLIC_LANDING=true && NORISK_COOKIE_SECURE=false` сервер пишет `WARN`; финальная проверка флага на живом домене выполняется при деплое. |

---

## 3. Доступ к данным

| Проверка | Статус | Доказательство / комментарий |
|---|---|---|
| Серверная проверка авторизации и матрица RBAC (`owner` / `senior_operator` / `operator`) | `ок` | Middleware `requireAuth`, `requireRoles`, `requireAdminOwner` (`internal/web/middleware.go`, `server.go`, `handlers_import.go`): `303 -> /login` (GET), `401` (HTMX/мутации), `403` при нехватке прав с записью `role_denied` в `audit_log`; проверено `TestControlCohortIsolation409AndUnauth401`, `TestRBACMatrixRevocationRateLimitAndAuditZeroPII`. |
| Серверная защита CSRF (`Origin`/`Referer` + токен сессии) на всех мутациях | `ок` | `requireCSRF` (`internal/web/middleware.go`) и проверки в `handleLoginPost`, `handleDemoStartPost`, `handleFeedbackPost`; проверено `TestPublicLandingFlowDemoStartFeedbackResetAndReferrer`. |
| Запрет произвольных CSV в демо-режиме до чтения тела запроса | `ок` | В `requireCSRF` (`internal/web/middleware.go`) и `handlers_import.go` `POST /import` в демо возвращает `403` без буферизации multipart-тела; проверено `TestMultipartGuards_415OnNonImport_403DemoNoRead_And422Over21MiB`. |
| Запрет действий по контрольной группе `control` и обезличенным клиентам (`409` / `404`) | `ок` | Серверные проверки в `internal/cohort/service.go` и `handlers_queue.go`; проверено `TestControlCohortIsolation409AndUnauth401`, `TestActionPanelPreservedOn400_ProgressiveEnhancement_AndErased409`, `TestErase152FZFlowAndReportPreservation`. |
| Изолированные per-session демо-песочницы и защита от исчерпания ресурсов | `ок` | `SandboxManager` (`internal/web/sandbox.go`) клонирует эталонные шаблоны (`ab_70_30`, `all_work`) после `POST /demo/start`; `sandbox_id` хранится только в серверной сессии; действуют квоты `NORISK_DEMO_MAX_SANDBOXES=40`, `NORISK_DEMO_SANDBOX_TTL=20m`, LRU-пул `NORISK_DEMO_SANDBOX_OPEN_POOL=10`, read-only fallback и дефолт `NORISK_DEMO_DESTRUCTIVE_COOLDOWN=60s` (`rbac_sandbox_test.go`). |
| Ограничение доступа к боевому инстансу по VPN / IP-allowlist | `в работе (после деплоя)` | В MVP используется модель single-tenant с общим паролем команды; ограничение доступа на уровне обратного прокси (`deploy/Caddyfile.example`) настраивается на сервере заказчика. |

---

## 4. Ввод и вывод

| Проверка | Статус | Доказательство / комментарий |
|---|---|---|
| Защита от XSS: автоэкранирование шаблонов и безопасный DOM | `ок` | Строгое `html/template` без `template.HTML` и без `innerHTML` в `web/static/app.js`; проверено Go-тестом `TestXSSRegression_EscapedAcrossLoginActionsAndCSV` и E2E `tests/guardrails/xss-injection-escaped-in-browser.spec.ts`. |
| Строгие заголовки безопасности (`CSP`, `X-Frame-Options`, `nosniff`, `Cache-Control`) | `ок` | `securityHeadersMiddleware` (`internal/web/middleware.go`): `default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; form-action 'self'; frame-ancestors 'none'; base-uri 'self'`, `X-Frame-Options: DENY`, `Cache-Control: no-store`; в `layout.html` задано `"allowEval":false,"allowScriptTags":false`. |
| Ограничение размера тел запросов и валидация CSV без утечки ПДн | `ок` | Лимит `64 KiB` на обычные POST-формы и `21 MiB` (в RAM без временных файлов) на `POST /import` (`internal/web/middleware.go`); ошибки валидации не содержат сырых значений ПДн (`TestImportValidation422AndZeroPIILeak`, `tests/guardrails/invalid-csv-422-htmx-swap-no-pii.spec.ts`). |
| Параметризованные SQL-запросы | `ок` | Все запросы к SQLite (`internal/storage`, `internal/ingest`, `internal/cohort`, `internal/report`, `internal/web`) используют placeholders `?` без строковой конкатенации пользовательского ввода. |

---

## 5. Деньги и функции

| Проверка | Статус | Доказательство / комментарий |
|---|---|---|
| Денежные суммы только в целых минорных единицах (`*_minor`), без `float` | `ок` | Схема БД (`docs/schema.sql`, колонки `price_minor`, `balance_minor`, `expected_loss_minor`, `amount_minor` типа `INTEGER`) и пакет `internal/domain`; переполнение `NORISK_MIN_LOSS_RUB`/`NORISK_VIP_LOSS_RUB` ограничено `MaxLossRub` (`internal/config/config.go`). |
| Детерминированный расчёт скоринга, потерь и стратификации когорт | `ок` | `internal/domain` + `internal/ingest`; нехватка обязательных полей даёт явный статус `no_score` (`risk_score IS NULL`), пропуски необязательных полей — `NULL`. |
| Предохранитель массового исчезновения услуг (`> 20 %`) с привязкой `pending_token` к сессии | `ок` | `internal/ingest/pending.go` (`subtle.ConstantTimeCompare` по `SessionID`), блокировка `409 awaiting_confirm`; проверено `TestImportDropGuardrail409ConfirmAndSessionIsolation` и `tests/guardrails/drop-guardrail-409-and-confirm-drop.spec.ts`. |
| Платные тарифы / приём платежей в продукте | `не применимо` | В MVP отсутствует онлайн-оплата и биллинговые транзакции (`docs/spec.md`); коммерческое подключение ведётся офлайн по договору. |

---

## 6. ИИ-функция

| Проверка | Статус | Доказательство / комментарий |
|---|---|---|
| Защита от prompt injection, утечки системных промптов и квоты LLM API | `не применимо` | В MVP нет ИИ/LLM-компонентов (`docs/spec.md`): скоринг и шаблонный черновик обращения работают на детерминированных правилах без внешних API-ключей. |

---

## 7. Зависимости

| Проверка | Статус | Доказательство / комментарий |
|---|---|---|
| Минимальные прямые зависимости и локальная статика (без CDN) | `ок` | В `go.mod` только 2 прямые зависимости (`modernc.org/sqlite`, `golang.org/x/text`); `htmx.min.js`, `app.js`, `app.css`, `favicon.svg`, `og-cover.png` встроены локально через `web/embed.go`. |
| Аудит JS-инструментов разработки (`npm audit`) | `ок` | В `SECURITY.md` зафиксировано `npm audit --audit-level=moderate` — `0 vulnerabilities` (в рантайм-контейнер Node.js и devDependencies не попадают). |
| Автоматическая проверка уязвимостей Go-зависимостей (`govulncheck ./...`) | `ок` | Шаг `Govulncheck` (`go run golang.org/x/vuln/cmd/govulncheck@v1.1.4 ./...`) встроен в `.github/workflows/ci.yml`; локальный запуск вернул `No vulnerabilities found.`. |

---

## 8. Агент и разработка

| Проверка | Статус | Доказательство / комментарий |
|---|---|---|
| Правила безопасности для ИИ-агентов закреплены в `AGENTS.md` | `ок` | Раздел `## Безопасность` в `AGENTS.md` (секреты/diff, серверные проверки доступа, запрет ослабления защиты/тестов, аудит зависимостей, запрет прод-операций без подтверждения). |
| Покрытие безопасности автотестами (Go + Playwright E2E) | `ок` | `internal/web/security_regression_test.go`, `internal/web/public_landing_test.go`, `internal/web/rbac_sandbox_test.go`, `internal/backup/backup_test.go`, `internal/billmanager/billmanager_test.go`, `internal/notify/notify_test.go`, `internal/anonymize/anonymize_test.go`, `tests/guardrails/*.spec.ts`, `tests/demo/*.spec.ts`, `tests/lead-magnets.spec.ts`. |

---

## 9. Конфигурация и деплой

| Проверка | Статус | Доказательство / комментарий |
|---|---|---|
| Разделение продового и демо-контура через env-конфигурацию и документация деплоя | `ок` | `internal/config/config.go`, `.env.example`, `amvera.yaml`, `Dockerfile` (`USER norisk`), `docs/deploy.md`, шаблон обратного прокси `deploy/Caddyfile.example` (TLS, HSTS, `request_body max_size`). |
| Горячие зашифрованные бэкапы `VACUUM INTO` и replay 152-ФЗ при восстановлении | `ок` | `norisk backup` / `norisk restore` (`internal/backup/backup.go`): консистентный снимок `VACUUM INTO`, шифрование AES-256-GCM (`--key-file` / `NORISK_BACKUP_KEY`), `PRAGMA integrity_check`, отдельный зашифрованный реестр tombstones (`--tombstones-out` / `--tombstones`) и принудительный replay `EraseAccount` до открытия трафика (`internal/backup/backup_test.go`). |
| SSRF/TLS-политика для `sync-billmanager` и `digest` без ПДн | `ок` | `internal/billmanager/billmanager.go` и `internal/notify/notify.go`: принудительный `https://`, запрет редиректов и userinfo, `NewSafeHTTPClient` с проверкой IP в `net.Dialer.Control` (loopback/link-local/RFC1918/IPv6-ULA; `NORISK_BILLMANAGER_ALLOW_PRIVATE_NET=true` для локальной сети), `SafeDigestPayload` без ПДн и подпись `X-NoRisk-Signature: sha256=<hex>`. |
| Доверительный разбор `X-Forwarded-For` / `X-Real-IP` через `NORISK_TRUSTED_PROXIES` | `ок` | `clientIPFromRequest` (`internal/web/ratelimit.go`), проверено `TestClientIPFromRequestTrustedProxies`. |
| Живой прод-чеклист: настройка реального HTTPS-домена, `NORISK_TRUSTED_ORIGINS` и `NORISK_COOKIE_SECURE=true` | `в работе (после деплоя)` | `NORISK_DEMO_DESTRUCTIVE_COOLDOWN=60s` уже задан по умолчанию в `internal/config/config.go`; фактическая проверка домена, TLS и `NORISK_COOKIE_SECURE=true` на живом сервере выполняется при деплое (`docs/deploy.md`). |
| Проверка резервного копирования и восстановления SQLite-базы на сервере (`norisk restore`) | `в работе (после деплоя)` | Код реализован и покрыт тестами (`internal/backup/backup_test.go`), процедура описана в `docs/deploy.md`; живой прогон `norisk backup` + `norisk restore --tombstones` на серверном томе выполняется после деплоя. |
| Ручная проверка вёрстки и сценариев на реальном мобильном экране `390×844` после деплоя | `в работе (после деплоя)` | Автотесты Playwright (`390×844`) пройдены локально; финальная визуальная проверка на живом домене выполняется после выкладки. |

---

## 10. Данные и закон (152-ФЗ, 168-ФЗ)

| Проверка | Статус | Доказательство / комментарий |
|---|---|---|
| Правовые страницы `/privacy`, `/terms`, `/contacts-requisites` и реквизиты оператора через env | `ок` | `web/templates/privacy.html`, `terms.html`, `contacts_requisites.html`, `handlers_public.go`; проверено `TestPublicLegalPagesAndFeedbackConsent`, `TestPublicLegalPagesUpdatedPrivacyAndRequisites`, `TestPublicLegalPagesEmptyAndInvalidOperatorDetails`. |
| Раздельное согласие на обработку ПДн в форме `#feedback` | `ок` | Обязательный чекбокс `privacy_consent` в `web/templates/landing.html` относится только к `/privacy`; ссылка на `/terms` вынесена отдельной подписью под кнопкой отправки. |
| Обезличивание ПДн клиента по запросу (152-ФЗ) с сохранением целостности отчёта | `ок` | `POST /customers/{id}/erase` + `erased_external_ids` tombstone + `PRAGMA secure_delete = ON` (`docs/schema.sql`); проверено `TestErase152FZFlowAndReportPreservation` и `tests/guardrails/pii-erase-152fz-preserves-report-aggregates.spec.ts`. |
| Автоматическое удаление устаревших записей (retention) | `ок` | `cleanupRetention` удаляет `feedback_entries` старше 1 года и `product_events` старше 90 дней при старте и раз в 24 часа (`TestRetentionCleanupStartupAndTicker`). |
| Append-only журнал аудита (`audit_log`) без ПДн | `ок` | Таблица `audit_log` защищена триггерами SQLite `BEFORE UPDATE`/`BEFORE DELETE` (`RAISE(ABORT, ...)`), фиксирует `login_*`, `role_denied`, `user_*`, `erase`, `import_*` без ФИО/email/телефонов/`note`; просмотр на `GET /admin/audit` (`owner`). |
| Обезличивание CSV до выхода из контура (`norisk anonymize` v2) | `ок` | `internal/anonymize/anonymize.go`: HMAC-SHA256 с отдельной солью (`--salt-file` / `NORISK_ANONYMIZE_SALT`, проверка `--db-salt-check`), allowlist колонок без ПДн, `--date-mode`, `--quantize-step`, `--k-min`, `--strict-k`, пост-скан email/телефонов и нейтрализация CSV-формул. |
| Проверка текстов лендинга и OG-тегов по 168-ФЗ | `ок` | Из видимых заголовков/слогана на лендинге и в OG-тегах убраны лишние англицизмы (`B2B`, `on-prem`); оставлены только общепринятые техтермины (`BILLmanager`, `CSV`, `Linux`, `API`). |
| Подстановка реальных реквизитов оператора (`NORISK_OPERATOR_*`) на живом стенде | `в работе (после деплоя)` | В публичном репо заданы только синтетические примеры (`.env.example`); реальные ФИО/ИНН/email задаются в локальном `.env` на сервере и проверяются отсутствием `WARN` в логе старта. |

---

## 11. Инциденты

| Проверка | Статус | Доказательство / комментарий |
|---|---|---|
| Возможность оперативного отключения публичной регистрации/демо или сброса | `ок` | Публичный лендинг и демо отключаются флагами `NORISK_PUBLIC_LANDING=false` / `NORISK_DEMO_MODE=false`; в публичном демо включён дефолтный cooldown `NORISK_DEMO_DESTRUCTIVE_COOLDOWN=60s`, изолированные песочницы с TTL и rate-limiters. |
| План реагирования и ротации при утечке или спам-атаке | `в работе (после деплоя)` | Действия при сбоях, OOM, `permission denied`, `429` и ведение `docs/incidents/YYYY-MM-DD.md` описаны в `docs/deploy.md` §6; боевая репетиция восстановления из бэкапа и разбора алертов запланирована после деплоя. |
