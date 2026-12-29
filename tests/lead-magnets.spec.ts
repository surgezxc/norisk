// spec: specs/norisk-lead-magnets.plan.md
// seed: tests/seed.spec.ts

import fs from 'node:fs';
import path from 'node:path';
import { test, expect } from './fixtures';
import type { Locator, Page, Response } from '@playwright/test';

const REPO_ROOT = path.resolve(__dirname, '..');

function templateCsvPath(fileName: string): string {
  return path.join(REPO_ROOT, 'web', 'static', 'templates', fileName);
}

function encodeWindows1251(text: string): Buffer {
  const bytes: number[] = [];
  for (let i = 0; i < text.length; i++) {
    const code = text.charCodeAt(i);
    if (code < 0x80) {
      bytes.push(code);
    } else if (code >= 0x0410 && code <= 0x042f) {
      bytes.push(0xc0 + (code - 0x0410));
    } else if (code >= 0x0430 && code <= 0x044f) {
      bytes.push(0xe0 + (code - 0x0430));
    } else if (code === 0x0401) {
      bytes.push(0xa8);
    } else if (code === 0x0451) {
      bytes.push(0xb8);
    } else {
      throw new Error(`Unsupported character for Windows-1251 test helper: U+${code.toString(16)}`);
    }
  }
  return Buffer.from(bytes);
}

function assertStrictCspHeader(res: Response | null): void {
  expect(res, 'Expected HTTP response').not.toBeNull();
  const csp = res!.headers()['content-security-policy'] ?? '';
  expect(csp).toContain("default-src 'self'");
  expect(csp).toContain("script-src 'self'");
  expect(csp).toContain("style-src 'self'");
  expect(csp).not.toContain('unsafe-inline');
  expect(csp).not.toContain('unsafe-eval');
}

async function assertDomCspHygiene(page: Page): Promise<void> {
  const hygiene = await page.evaluate(() => {
    const inlineScripts = Array.from(document.querySelectorAll('script')).filter((script) => {
      if (script.hasAttribute('src')) {
        return false;
      }
      const type = (script.getAttribute('type') || '').trim().toLowerCase();
      return type !== 'application/ld+json';
    });
    const inlineStyleEls = Array.from(document.querySelectorAll('[style]'));
    return {
      inlineScriptsCount: inlineScripts.length,
      inlineStyleCount: inlineStyleEls.length,
    };
  });

  expect(hygiene.inlineScriptsCount, 'Expected 0 executable inline <script> tags').toBe(0);
  expect(hygiene.inlineStyleCount, 'Expected 0 inline style attributes').toBe(0);
}

async function assertNoHorizontalOverflow(page: Page): Promise<void> {
  const metrics = await page.evaluate(() => ({
    scrollWidth: document.documentElement.scrollWidth,
    innerWidth: window.innerWidth,
  }));
  expect(
    metrics.scrollWidth,
    `Horizontal overflow on ${page.url()}: scrollWidth=${metrics.scrollWidth} > innerWidth=${metrics.innerWidth}`,
  ).toBeLessThanOrEqual(metrics.innerWidth);
}

async function assertFitsViewportWidth(locator: Locator, maxWidth: number, label: string): Promise<void> {
  await expect(locator, `${label} should be visible`).toBeVisible();
  const box = await locator.boundingBox();
  expect(box, `${label} should have boundingBox`).not.toBeNull();
  expect(box!.x, `${label} left edge (${box!.x}) should be >= 0`).toBeGreaterThanOrEqual(0);
  expect(
    box!.x + box!.width,
    `${label} right edge (${box!.x + box!.width}) should fit within ${maxWidth}px`,
  ).toBeLessThanOrEqual(maxWidth);
}

test.describe('1. Калькулятор потерь #calculator на /', () => {
  test.use({ noriskMode: 'public_demo' });

  test('calculator-live-recalculation-and-zero-network', async ({
    page,
    serverUrl,
    runtimeMonitor,
  }) => {
    // 1. Открыть / и прокрутить до секции #calculator, дождаться завершения первичной загрузки страницы.
    const landingRes = await page.goto('/', { waitUntil: 'load' });
    expect(landingRes?.status()).toBe(200);

    const calculator = page.getByTestId('churn-calculator');
    await calculator.scrollIntoViewIfNeeded();
    await expect(calculator).toBeVisible();

    const clientsInput = page.getByTestId('calc-clients');
    const avgMrrInput = page.getByTestId('calc-avg-mrr');
    const churnPctInput = page.getByTestId('calc-churn-pct');
    const silentShareInput = page.getByTestId('calc-silent-share-pct');

    const monthlyLoss = page.getByTestId('calc-monthly-loss');
    const annualLoss = page.getByTestId('calc-annual-loss');
    const addressableRisk = page.getByTestId('calc-addressable-risk');
    const addressableAnnual = page.getByTestId('calc-addressable-annual');
    const retentionRange = page.getByTestId('calc-retention-range');
    const retentionAnnualRange = page.getByTestId('calc-retention-annual-range');

    await expect(clientsInput).toHaveValue('800');
    await expect(avgMrrInput).toHaveValue('1200');
    await expect(churnPctInput).toHaveValue('4');
    await expect(silentShareInput).toHaveValue('50');

    await expect(monthlyLoss).toHaveText(/38[\s\u00a0]400 ₽\/мес/);
    await expect(annualLoss).toHaveText(/460[\s\u00a0]800 ₽\/год/);
    await expect(addressableRisk).toHaveText(/19[\s\u00a0]200 ₽\/мес/);
    await expect(addressableAnnual).toHaveText(
      /230[\s\u00a0]400 ₽\/год при текущей доле «тихого» оттока/,
    );
    await expect(retentionRange).toHaveText(/1[\s\u00a0]920 ₽ – 4[\s\u00a0]800 ₽\/мес/);
    await expect(retentionAnnualRange).toHaveText(
      /23[\s\u00a0]040 ₽ – 57[\s\u00a0]600 ₽\/год \(10–25% от адресуемого риска\)/,
    );

    const externalBefore = runtimeMonitor.requests.filter(
      (req) => !req.url.startsWith(serverUrl),
    );
    expect(externalBefore).toEqual([]);

    // 2. Зафиксировать число сетевых запросов и последовательно изменить все четыре поля.
    const baselineRequestCount = runtimeMonitor.requests.length;

    await clientsInput.fill('1500');
    await avgMrrInput.fill('2000');
    await churnPctInput.fill('5.5');
    await silentShareInput.fill('40');

    await expect(monthlyLoss).toHaveText(/165[\s\u00a0]000 ₽\/мес/);
    await expect(annualLoss).toHaveText(/1[\s\u00a0]980[\s\u00a0]000 ₽\/год/);
    await expect(addressableRisk).toHaveText(/66[\s\u00a0]000 ₽\/мес/);
    await expect(addressableAnnual).toHaveText(
      /792[\s\u00a0]000 ₽\/год при текущей доле «тихого» оттока/,
    );
    await expect(retentionRange).toHaveText(/6[\s\u00a0]600 ₽ – 16[\s\u00a0]500 ₽\/мес/);
    await expect(retentionAnnualRange).toHaveText(
      /79[\s\u00a0]200 ₽ – 198[\s\u00a0]000 ₽\/год \(10–25% от адресуемого риска\)/,
    );

    expect(
      runtimeMonitor.requests.slice(baselineRequestCount),
      'Calculator recalculation must trigger 0 network requests',
    ).toEqual([]);

    // 3. Ввести дробные и некруглые значения для проверки округления.
    await clientsInput.fill('250');
    await avgMrrInput.fill('990');
    await churnPctInput.fill('3.2');
    await silentShareInput.fill('65');

    await expect(monthlyLoss).toHaveText(/7[\s\u00a0]920 ₽\/мес/);
    await expect(annualLoss).toHaveText(/95[\s\u00a0]040 ₽\/год/);
    await expect(addressableRisk).toHaveText(/5[\s\u00a0]148 ₽\/мес/);
    await expect(addressableAnnual).toHaveText(
      /61[\s\u00a0]776 ₽\/год при текущей доле «тихого» оттока/,
    );
    await expect(retentionRange).toHaveText(/515 ₽ – 1[\s\u00a0]287 ₽\/мес/);
    await expect(retentionAnnualRange).toHaveText(
      /6[\s\u00a0]178 ₽ – 15[\s\u00a0]444 ₽\/год \(10–25% от адресуемого риска\)/,
    );

    expect(runtimeMonitor.requests.slice(baselineRequestCount)).toEqual([]);
    expect(runtimeMonitor.consoleErrors).toEqual([]);
    expect(runtimeMonitor.pageErrors).toEqual([]);
    expect(runtimeMonitor.cspViolations).toEqual([]);

    // 4. Нажать на ссылку «Проверить свой CSV локально» -> переход на /tools/csv-check.
    await page.getByTestId('landing-csv-check-link').click();
    await expect(page).toHaveURL(/\/tools\/csv-check$/);
    await expect(
      page.getByRole('heading', { name: 'Локальный валидатор CSV-выгрузок (совместимость с BILLmanager 6)' }),
    ).toBeVisible();
  });

  test('calculator-boundary-and-invalid-inputs', async ({ page, runtimeMonitor }) => {
    const landingRes = await page.goto('/', { waitUntil: 'load' });
    expect(landingRes?.status()).toBe(200);

    const calculator = page.getByTestId('churn-calculator');
    await calculator.scrollIntoViewIfNeeded();

    const clientsInput = page.getByTestId('calc-clients');
    const avgMrrInput = page.getByTestId('calc-avg-mrr');
    const churnPctInput = page.getByTestId('calc-churn-pct');
    const silentShareInput = page.getByTestId('calc-silent-share-pct');

    const monthlyLoss = page.getByTestId('calc-monthly-loss');
    const annualLoss = page.getByTestId('calc-annual-loss');
    const addressableRisk = page.getByTestId('calc-addressable-risk');
    const addressableAnnual = page.getByTestId('calc-addressable-annual');
    const retentionRange = page.getByTestId('calc-retention-range');
    const retentionAnnualRange = page.getByTestId('calc-retention-annual-range');

    const baselineRequestCount = runtimeMonitor.requests.length;

    // 1. Очистить поле calc-clients (""), затем ввести 0.
    for (const emptyOrZero of ['', '0']) {
      await clientsInput.fill(emptyOrZero);
      await expect(monthlyLoss).toHaveText('0 ₽/мес');
      await expect(annualLoss).toHaveText('0 ₽/год');
      await expect(addressableRisk).toHaveText('0 ₽/мес');
      await expect(addressableAnnual).toHaveText('0 ₽/год при текущей доле «тихого» оттока');
      await expect(retentionRange).toHaveText('0 ₽ – 0 ₽/мес');
      await expect(retentionAnnualRange).toHaveText(
        '0 ₽ – 0 ₽/год (10–25% от адресуемого риска)',
      );
    }

    // 2. Восстановить значения, а calc-silent-share-pct = 0.
    await clientsInput.fill('800');
    await avgMrrInput.fill('1200');
    await churnPctInput.fill('4');
    await silentShareInput.fill('0');

    await expect(monthlyLoss).toHaveText(/38[\s\u00a0]400 ₽\/мес/);
    await expect(annualLoss).toHaveText(/460[\s\u00a0]800 ₽\/год/);
    await expect(addressableRisk).toHaveText('0 ₽/мес');
    await expect(retentionRange).toHaveText('0 ₽ – 0 ₽/мес');

    // 3. Отрицательный ввод (-100 в calc-avg-mrr при calc-clients = 800).
    await avgMrrInput.fill('-100');
    await expect(monthlyLoss).toHaveText('0 ₽/мес');
    await expect(annualLoss).toHaveText('0 ₽/год');
    await expect(addressableRisk).toHaveText('0 ₽/мес');
    await expect(calculator).not.toContainText('-');

    // 4. Сверхбольшие значения и ограничение верхними границами (max).
    await clientsInput.fill('20000000');
    await avgMrrInput.fill('1000');
    await churnPctInput.fill('150');
    await silentShareInput.fill('120');

    await expect(monthlyLoss).toHaveText(/10[\s\u00a0]000[\s\u00a0]000[\s\u00a0]000 ₽\/мес/);
    await expect(annualLoss).toHaveText(/120[\s\u00a0]000[\s\u00a0]000[\s\u00a0]000 ₽\/год/);
    await expect(addressableRisk).toHaveText(
      /10[\s\u00a0]000[\s\u00a0]000[\s\u00a0]000 ₽\/мес/,
    );
    await expect(retentionRange).toHaveText(
      /1[\s\u00a0]000[\s\u00a0]000[\s\u00a0]000 ₽ – 2[\s\u00a0]500[\s\u00a0]000[\s\u00a0]000 ₽\/мес/,
    );

    expect(runtimeMonitor.pageErrors).toEqual([]);
    expect(runtimeMonitor.consoleErrors).toEqual([]);
    expect(runtimeMonitor.cspViolations).toEqual([]);
    expect(runtimeMonitor.requests.slice(baselineRequestCount)).toEqual([]);
  });
});

test.describe('2. Локальный валидатор /tools/csv-check', () => {
  test.use({ noriskMode: 'public_demo' });

  test('csv-check-valid-utf8-templates-and-zero-network', async ({
    page,
    runtimeMonitor,
  }) => {
    const res = await page.goto('/tools/csv-check', { waitUntil: 'load' });
    expect(res?.status()).toBe(200);
    await expect(page.getByTestId('csv-validator-app')).toBeVisible();

    const baselineRequestCount = runtimeMonitor.requests.length;

    // 1. Загрузить эталонный файл billmanager-services-template.csv.
    const servicesPath = templateCsvPath('billmanager-services-template.csv');
    await page.getByTestId('csv-file-input').setInputFiles(servicesPath);

    const resultsWrap = page.locator('#csv-results-wrap');
    const errorsWrap = page.locator('#csv-errors-wrap');
    const statusEl = page.getByTestId('csv-validation-status');
    const summaryEl = page.getByTestId('csv-summary');

    await expect(resultsWrap).toBeVisible();
    await expect(errorsWrap).toBeHidden();
    await expect(page.locator('#csv-check-file-meta')).toContainText(
      'billmanager-services-template.csv (527 Б)',
    );
    await expect(statusEl).toHaveClass(/alert-success/);
    await expect(statusEl).toContainText('Файл готов к импорту в NoRisk');

    await expect(summaryEl).toContainText('Кодировка');
    await expect(summaryEl).toContainText('UTF-8');
    await expect(summaryEl).toContainText('Запятая (,)');
    await expect(summaryEl).toContainText('Строк услуг');
    await expect(summaryEl).toContainText('5');
    await expect(summaryEl).toContainText('Уникальных клиентов');
    await expect(summaryEl).toContainText('Полный скоринг (с балансом или автопродлением)');
    await expect(summaryEl).toContainText(
      'account_id, auto_prolong, created_at, expires_at, payment_term, plan_name, price, service_id, status',
    );

    // 2. Раскрыть <details> и загрузить billmanager-clients-template.csv.
    await page.locator('.csv-clients-summary').click();
    const clientsInput = page.getByTestId('clients-csv-file-input');
    await expect(clientsInput).toBeVisible();
    await clientsInput.setInputFiles(templateCsvPath('billmanager-clients-template.csv'));

    await expect(statusEl).toHaveClass(/alert-success/);
    await expect(statusEl).toContainText('Файл готов к импорту в NoRisk');
    await expect(summaryEl).toContainText('Доп. файл клиентов (clients.csv)');
    await expect(summaryEl).toContainText('Корректен (5 клиентов, UTF-8)');
    await expect(page.locator('#clients-csv-check-meta')).toContainText(
      'billmanager-clients-template.csv',
    );

    // 3. Проверка 0 сетевых запросов и 0 ошибок консоли/страницы/CSP.
    expect(
      runtimeMonitor.requests.slice(baselineRequestCount),
      'CSV validation must not send any network requests',
    ).toEqual([]);
    expect(runtimeMonitor.consoleErrors).toEqual([]);
    expect(runtimeMonitor.pageErrors).toEqual([]);
    expect(runtimeMonitor.cspViolations).toEqual([]);
  });

  test('csv-check-windows1251-semicolon-5col-mode', async ({ page, runtimeMonitor }) => {
    const res = await page.goto('/tools/csv-check', { waitUntil: 'load' });
    expect(res?.status()).toBe(200);

    const baselineRequestCount = runtimeMonitor.requests.length;

    const win1251Csv = [
      'Код клиента;ID услуги;Цена;Дата окончания;Статус',
      'acc_w1;srv_w1;1500,00;05.12.2026;Активна',
      'acc_w2;srv_w2;2400,50;10.12.2026;Приостановлена',
      'acc_w3;srv_w3;900,00;;Ожидает оплаты',
    ].join('\n');

    // 1. Загрузить Windows-1251 файл с разделителем ';' и 5 колонками.
    await page.getByTestId('csv-file-input').setInputFiles({
      name: 'billmanager-win1251.csv',
      mimeType: 'text/csv',
      buffer: encodeWindows1251(win1251Csv),
    });

    const statusEl = page.getByTestId('csv-validation-status');
    const summaryEl = page.getByTestId('csv-summary');
    const errorsWrap = page.locator('#csv-errors-wrap');

    await expect(statusEl).toHaveClass(/alert-success/);
    await expect(statusEl).toContainText('Файл готов к импорту в NoRisk');
    await expect(statusEl).toContainText(
      'Определён 5-колоночный режим «Только сроки и статусы» (без баланса и автопродления).',
    );

    await expect(summaryEl).toContainText('Windows-1251');
    await expect(summaryEl).toContainText('Точка с запятой (;)');
    await expect(summaryEl).toContainText('Строк услуг2');
    await expect(summaryEl).toContainText('Уникальных клиентов2');
    await expect(summaryEl).toContainText('Пропущено промежуточных заказов1');
    await expect(summaryEl).toContainText('Только сроки и статусы (5-колоночный режим)');
    await expect(summaryEl).toContainText('account_id, expires_at, price, service_id, status');

    await expect(errorsWrap).toBeHidden();
    expect(runtimeMonitor.requests.slice(baselineRequestCount)).toEqual([]);

    // 2. Переключить #csv-check-unit с 'rub' на 'minor' -> автоматический перезапуск с ошибкой invalid_number.
    await page.locator('#csv-check-unit').selectOption('minor');

    await expect(statusEl).toHaveClass(/alert-error/);
    await expect(errorsWrap).toBeVisible();
    const firstErrorRow = page.getByTestId('csv-errors-table').locator('tbody tr').first();
    await expect(firstErrorRow).toContainText('price');
    await expect(firstErrorRow).toContainText('invalid_number');
    await expect(firstErrorRow).toContainText('для копеек дробная часть не допускается');

    expect(runtimeMonitor.requests.slice(baselineRequestCount)).toEqual([]);
    expect(runtimeMonitor.consoleErrors).toEqual([]);
    expect(runtimeMonitor.pageErrors).toEqual([]);
    expect(runtimeMonitor.cspViolations).toEqual([]);
  });

  test('csv-check-invalid-csv-pii-redaction-152fz', async ({ page, runtimeMonitor }) => {
    const res = await page.goto('/tools/csv-check', { waitUntil: 'load' });
    expect(res?.status()).toBe(200);

    const baselineRequestCount = runtimeMonitor.requests.length;

    const piiTokens = [
      'secret-user@example.test',
      'conflict-mail@example.test',
      'leak-check@example.test',
      '+79991112233',
      '+79994445566',
      '+79990009988',
      'Иван Секретов',
      'Петр Тестов',
      'Анна Конфликтова',
    ];

    const invalidPiiCsv = [
      'account_id,service_id,price,expires_at,status,email,phone,display_name',
      'acc_bad1,srv_bad1,1000,2026-12-05,unknown_state,secret-user@example.test,+79991112233,Иван Секретов',
      'acc_bad1,srv_bad1,-50,not-a-date,active,conflict-mail@example.test,+79994445566,Петр Тестов',
      'acc_bad1,srv_bad2,500,2026-12-10,active,conflict-mail@example.test,+79994445566,Петр Тестов',
      'acc_bad1,srv_bad3,700,2026-12-15,active,leak-check@example.test,+79990009988,Анна Конфликтова',
    ].join('\n');

    // 1. Загрузить битый CSV с ПДн.
    await page.getByTestId('csv-file-input').setInputFiles({
      name: 'invalid-pii.csv',
      mimeType: 'text/csv',
      buffer: Buffer.from(invalidPiiCsv, 'utf8'),
    });

    const statusEl = page.getByTestId('csv-validation-status');
    const errorsWrap = page.locator('#csv-errors-wrap');
    const errorRows = page.getByTestId('csv-errors-table').locator('tbody tr');

    await expect(statusEl).toHaveClass(/alert-error/);
    await expect(statusEl).toContainText(/Найдены ошибки формата \(\d+\)/);
    await expect(statusEl).toContainText('(данные не покидали браузер)');
    await expect(errorsWrap).toBeVisible();
    await expect(errorRows).toHaveCount(5);

    const expectedErrors = [
      ['2', 'status', 'invalid_status', 'неизвестный статус услуги'],
      ['3', 'service_id', 'duplicate_service_id', 'дубликат идентификатора услуги в файле'],
      ['3', 'price', 'negative_value', 'значение не может быть отрицательным'],
      ['3', 'expires_at', 'invalid_date', 'некорректный формат даты окончания услуги'],
      ['5', 'email', 'account_field_conflict', 'значение email различается в строках одного клиента'],
    ];

    for (let i = 0; i < expectedErrors.length; i++) {
      const cells = errorRows.nth(i).locator('td');
      await expect(cells.nth(0)).toHaveText(expectedErrors[i][0]);
      await expect(cells.nth(1)).toHaveText(expectedErrors[i][1]);
      await expect(cells.nth(2)).toHaveText(expectedErrors[i][2]);
      await expect(cells.nth(3)).toHaveText(expectedErrors[i][3]);
    }

    // 2. Проверить отсутствие сырых ПДн в DOM, HTML и storage, и 0 сетевых запросов.
    const domAndStorageSnapshot = await page.evaluate(() => ({
      innerText: document.body.innerText,
      innerHTML: document.body.innerHTML,
      localStorageKeys: Object.keys(window.localStorage),
      localStorageValues: Object.values(window.localStorage),
      sessionStorageKeys: Object.keys(window.sessionStorage),
      sessionStorageValues: Object.values(window.sessionStorage),
    }));

    const serializedStorage = JSON.stringify({
      lsKeys: domAndStorageSnapshot.localStorageKeys,
      lsValues: domAndStorageSnapshot.localStorageValues,
      ssKeys: domAndStorageSnapshot.sessionStorageKeys,
      ssValues: domAndStorageSnapshot.sessionStorageValues,
    });

    for (const token of piiTokens) {
      expect(
        domAndStorageSnapshot.innerText,
        `PII token "${token}" must not appear in document.body.innerText`,
      ).not.toContain(token);
      expect(
        domAndStorageSnapshot.innerHTML,
        `PII token "${token}" must not appear in document.body.innerHTML`,
      ).not.toContain(token);
      expect(
        serializedStorage,
        `PII token "${token}" must not appear in Web Storage`,
      ).not.toContain(token);
    }

    expect(runtimeMonitor.requests.slice(baselineRequestCount)).toEqual([]);
    expect(runtimeMonitor.consoleErrors).toEqual([]);
    expect(runtimeMonitor.pageErrors).toEqual([]);
    expect(runtimeMonitor.cspViolations).toEqual([]);
  });
});

test.describe('3. Скачивание синтетических CSV-шаблонов', () => {
  test.use({ noriskMode: 'public_demo' });

  test('csv-templates-download-headers-and-format', async ({ page, runtimeMonitor }) => {
    const res = await page.goto('/tools/csv-check', { waitUntil: 'load' });
    expect(res?.status()).toBe(200);

    const servicesLink = page.getByTestId('download-services-template');
    const clientsLink = page.getByTestId('download-clients-template');

    // 1. Проверить атрибуты ссылок и HTTP-заголовки GET-ответов.
    await expect(servicesLink).toHaveAttribute(
      'href',
      '/static/templates/billmanager-services-template.csv',
    );
    await expect(servicesLink).toHaveAttribute(
      'download',
      'billmanager-services-template.csv',
    );

    await expect(clientsLink).toHaveAttribute(
      'href',
      '/static/templates/billmanager-clients-template.csv',
    );
    await expect(clientsLink).toHaveAttribute(
      'download',
      'billmanager-clients-template.csv',
    );

    for (const templateUrl of [
      '/static/templates/billmanager-services-template.csv',
      '/static/templates/billmanager-clients-template.csv',
    ]) {
      const apiRes = await page.request.get(templateUrl);
      expect(apiRes.status()).toBe(200);
      const headers = apiRes.headers();
      expect(headers['content-type']).toMatch(/^text\/csv\b/i);
      expect(headers['content-type']).toContain('charset=utf-8');
      expect(headers['x-content-type-options']).toBe('nosniff');
      expect(headers['content-security-policy']).toBeTruthy();
    }

    // Скачать оба файла через браузерный клик и проверить содержимое.
    const [servicesDownload] = await Promise.all([
      page.waitForEvent('download'),
      servicesLink.click(),
    ]);
    expect(servicesDownload.suggestedFilename()).toBe('billmanager-services-template.csv');
    const downloadedServicesPath = await servicesDownload.path();
    expect(downloadedServicesPath).toBeTruthy();

    const [clientsDownload] = await Promise.all([
      page.waitForEvent('download'),
      clientsLink.click(),
    ]);
    expect(clientsDownload.suggestedFilename()).toBe('billmanager-clients-template.csv');
    const downloadedClientsPath = await clientsDownload.path();
    expect(downloadedClientsPath).toBeTruthy();

    // 2. Проверить формат UTF-8, заголовки и 5 синтетических строк.
    const servicesText = fs.readFileSync(downloadedServicesPath!, 'utf8').trim();
    const servicesLines = servicesText.split(/\r?\n/);
    expect(servicesLines).toHaveLength(6);
    expect(servicesLines[0]).toBe(
      'account_id,service_id,plan_name,price,payment_term,status,created_at,expires_at,auto_prolong',
    );
    for (let i = 1; i <= 5; i++) {
      expect(servicesLines[i]).toContain(`acc_100${i},`);
    }

    const clientsText = fs.readFileSync(downloadedClientsPath!, 'utf8').trim();
    const clientsLines = clientsText.split(/\r?\n/);
    expect(clientsLines).toHaveLength(6);
    expect(clientsLines[0]).toBe('account_id,display_name,email,phone,balance');
    for (let i = 1; i <= 5; i++) {
      expect(clientsLines[i]).toContain(`acc_100${i},`);
      expect(clientsLines[i]).toContain('.example.test');
      expect(clientsLines[i]).toContain(`+7 (900) 000-01-0${i}`);
    }

    // 3. Сквозная проверка: передать скачанные файлы в валидатор /tools/csv-check.
    await page.getByTestId('csv-file-input').setInputFiles(downloadedServicesPath!);
    await page.locator('.csv-clients-summary').click();
    await page.getByTestId('clients-csv-file-input').setInputFiles(downloadedClientsPath!);

    const statusEl = page.getByTestId('csv-validation-status');
    await expect(statusEl).toHaveClass(/alert-success/);
    await expect(statusEl).toContainText('Файл готов к импорту в NoRisk');
    await expect(page.locator('#csv-errors-wrap')).toBeHidden();

    expect(runtimeMonitor.consoleErrors).toEqual([]);
    expect(runtimeMonitor.pageErrors).toEqual([]);
    expect(runtimeMonitor.cspViolations).toEqual([]);
  });
});

test.describe('4. CSP-гигиена, безопасность доступа и мобильная адаптивность', () => {
  test.describe('Мобильный viewport 390x844 и CSP-гигиена (public_demo)', () => {
    test.use({ noriskMode: 'public_demo' });

    test('lead-magnets-csp-hygiene-and-mobile-layout', async ({
      page,
      serverUrl,
      runtimeMonitor,
    }) => {
      await page.setViewportSize({ width: 390, height: 844 });

      // 1. Открыть / на 390x844, проверить CSP-заголовок, DOM и отсутствие внешних запросов.
      const landingRes = await page.goto('/', { waitUntil: 'load' });
      expect(landingRes?.status()).toBe(200);
      assertStrictCspHeader(landingRes);
      await assertDomCspHygiene(page);

      const externalOnLanding = runtimeMonitor.requests.filter(
        (req) => !req.url.startsWith(serverUrl),
      );
      expect(externalOnLanding).toEqual([]);
      expect(runtimeMonitor.consoleErrors).toEqual([]);
      expect(runtimeMonitor.pageErrors).toEqual([]);
      expect(runtimeMonitor.cspViolations).toEqual([]);

      // 2. Прокрутить к #calculator и проверить геометрию на 390x844.
      const calculator = page.getByTestId('churn-calculator');
      await calculator.scrollIntoViewIfNeeded();
      await assertNoHorizontalOverflow(page);

      const calcControls: Array<[Locator, string]> = [
        [page.getByTestId('calc-clients'), 'calc-clients'],
        [page.getByTestId('calc-avg-mrr'), 'calc-avg-mrr'],
        [page.getByTestId('calc-churn-pct'), 'calc-churn-pct'],
        [page.getByTestId('calc-silent-share-pct'), 'calc-silent-share-pct'],
        [page.getByTestId('calc-monthly-loss').locator('..'), 'calc-monthly-loss card'],
        [page.getByTestId('calc-annual-loss').locator('..'), 'calc-annual-loss card'],
        [page.getByTestId('calc-addressable-risk').locator('..'), 'calc-addressable-risk card'],
        [page.getByTestId('calc-retention-range').locator('..'), 'calc-retention-range card'],
        [page.getByTestId('calc-cta-feedback'), 'calc-cta-feedback'],
        [page.getByTestId('landing-csv-check-link'), 'landing-csv-check-link'],
      ];
      for (const [loc, label] of calcControls) {
        await assertFitsViewportWidth(loc, 390, label);
      }

      // 3. Перейти на /tools/csv-check на 390x844, проверить CSP, сводку и таблицу ошибок.
      const csvCheckRes = await page.goto('/tools/csv-check', { waitUntil: 'load' });
      expect(csvCheckRes?.status()).toBe(200);
      assertStrictCspHeader(csvCheckRes);
      await assertDomCspHygiene(page);
      await assertNoHorizontalOverflow(page);

      const externalAll = runtimeMonitor.requests.filter(
        (req) => !req.url.startsWith(serverUrl),
      );
      expect(externalAll).toEqual([]);

      await page
        .getByTestId('csv-file-input')
        .setInputFiles(templateCsvPath('billmanager-services-template.csv'));
      await expect(page.getByTestId('csv-summary')).toBeVisible();
      await assertNoHorizontalOverflow(page);

      const invalidCsv = [
        'account_id,service_id,price,expires_at,status',
        'acc_1,srv_1,-10,bad-date,unknown_state',
      ].join('\n');
      await page.getByTestId('csv-file-input').setInputFiles({
        name: 'mobile-invalid.csv',
        mimeType: 'text/csv',
        buffer: Buffer.from(invalidCsv, 'utf8'),
      });
      await expect(page.locator('#csv-errors-wrap')).toBeVisible();
      await expect(page.getByTestId('csv-errors-table')).toBeVisible();
      await assertNoHorizontalOverflow(page);

      expect(runtimeMonitor.consoleErrors).toEqual([]);
      expect(runtimeMonitor.pageErrors).toEqual([]);
      expect(runtimeMonitor.cspViolations).toEqual([]);
    });
  });

  test.describe('Закрытый контур (standard, NORISK_PUBLIC_LANDING=false)', () => {
    test.use({ noriskMode: 'standard' });

    test('tools-csv-check-private-mode-returns-404', async ({ page }) => {
      const apiRes = await page.request.get('/tools/csv-check');
      expect(apiRes.status()).toBe(404);

      const navRes = await page.goto('/tools/csv-check');
      expect(navRes?.status()).toBe(404);
    });
  });
});
