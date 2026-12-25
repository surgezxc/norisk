// spec: specs/norisk-v2-audit-improvements.plan.md
// seed: tests/seed.spec.ts

import { test, expect, loginAsOperator } from '../fixtures';

const CP1251_SPECIAL = new Map<number, number>([
  [0x0401, 0xa8], // Ё
  [0x0451, 0xb8], // ё
  [0x00ab, 0xab], // «
  [0x00bb, 0xbb], // »
  [0x2014, 0x97], // —
  [0x2116, 0xb9], // №
]);

function encodeWindows1251(text: string): Buffer {
  const bytes: number[] = [];
  for (const ch of text) {
    const code = ch.codePointAt(0)!;
    if (code <= 0x7f) {
      bytes.push(code);
    } else if (code >= 0x0410 && code <= 0x044f) {
      bytes.push(code - 0x0350);
    } else {
      const mapped = CP1251_SPECIAL.get(code);
      if (mapped === undefined) {
        throw new Error(`Unsupported char for Windows-1251 encoder: ${ch} (U+${code.toString(16)})`);
      }
      bytes.push(mapped);
    }
  }
  return Buffer.from(bytes);
}

function parseRubles(text: string): number {
  const cleaned = text.replace(/\u00a0/g, ' ').replace(/[^\d,.-]/g, '').replace(',', '.');
  return Number.parseFloat(cleaned);
}

test.describe('Dual-CSV импорт BILLmanager 6 и режим «Только сроки и статусы»', () => {
  test('dual-csv-billmanager-import-and-intermediate-statuses', async ({ page, runtimeMonitor }) => {
    await loginAsOperator(page);
    await page.goto('/import');

    const servicesCsv = [
      'account_id,service_id,price,expires_at,status,plan_name,payment_term,auto_prolong',
      'acc_bm1,srv_bm1,12000.00,2026-12-03,active,Dedicated Year,1 год,0',
      'acc_bm2,srv_bm2,3000.00,,ожидает оплаты,VPS Pending,1 месяц,0',
    ].join('\n');

    const clientsCsv = [
      'id;Название;phone;email;balance',
      'acc_bm1;"ООО «БиллХост»";+7 900 123-45-67;bm1@example.test;0',
    ].join('\n');

    // 1. Загрузить services.csv (UTF-8, ,) и clients.csv (Windows-1251, ;) со строкой «ожидает оплаты» без expires_at.
    const splitDetails = page.getByTestId('split-csv-details');
    await splitDetails.locator('summary').click();
    await expect(page.locator('#clients-csv-file')).toBeVisible();

    await page.locator('#csv-file').setInputFiles({
      name: 'services.csv',
      mimeType: 'text/csv',
      buffer: Buffer.from(servicesCsv, 'utf8'),
    });
    await page.locator('#clients-csv-file').setInputFiles({
      name: 'clients.csv',
      mimeType: 'text/csv',
      buffer: encodeWindows1251(clientsCsv),
    });
    await page.getByLabel('Дата среза (опционально)').fill('2026-12-01');

    const importPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/import' && res.request().method() === 'POST',
    );
    await page.getByTestId('csv-upload-submit').click();
    const importRes = await importPromise;
    expect(importRes.status()).toBe(200);

    const importResult = page.locator('#import-result');
    await expect(importResult).toContainText('Снимок #1 успешно загружен');
    await expect(importResult).toContainText('Клиентов: 1 (оценено: 1, без оценки: 0)');
    await expect(importResult).toContainText('Пропущено промежуточных строк (заказы/обработка): 1');

    // 2. Перейти на /queue и открыть карточку клиента acc_bm1.
    await page.getByTestId('import-go-queue').click();
    await expect(page).toHaveURL(/\/queue$/);
    await expect(page.locator('#queue-table')).not.toContainText('acc_bm2');

    await page.getByTestId('customer-link-acc_bm1').click();
    await expect(page).toHaveURL(/\/customers\/\d+/);

    await expect(page.getByRole('heading', { name: 'ООО «БиллХост»', level: 1 })).toBeVisible();
    const telLink = page.locator('a[href^="tel:"]');
    await expect(telLink).toBeVisible();
    await expect(telLink).toContainText('+7 900 123-45-67');
    await expect(page.locator('a[href="mailto:bm1@example.test"]')).toBeVisible();

    const expectedLossText = await page.getByTestId('customer-expected-loss').innerText();
    const expectedLossRub = parseRubles(expectedLossText);
    expect(expectedLossRub).toBeGreaterThan(0);
    expect(expectedLossRub).toBeLessThan(1000);

    await expect(page.locator('main')).toContainText('Ближайший платёж: 12 000,00 ₽');
    const svcRow = page.getByRole('region', { name: 'Таблица услуг клиента' }).locator('tbody tr').first();
    await expect(svcRow).toContainText('12 000,00 ₽');
    await expect(svcRow).toContainText('Год');

    // 3. Краевой случай: CSV только из промежуточных строк «ожидает оплаты» без expires_at -> 422.
    await page.goto('/import');
    const onlyOrdersCsv = [
      'account_id,service_id,price,expires_at,status',
      'acc_bm2,srv_bm2,3000.00,,ожидает оплаты',
    ].join('\n');

    await page.locator('#csv-file').setInputFiles({
      name: 'only_orders.csv',
      mimeType: 'text/csv',
      buffer: Buffer.from(onlyOrdersCsv, 'utf8'),
    });
    await page.getByLabel('Дата среза (опционально)').fill('2026-12-02');

    const invalidPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/import' && res.request().method() === 'POST',
    );
    await page.getByTestId('csv-upload-submit').click();
    const invalidRes = await invalidPromise;
    expect(invalidRes.status()).toBe(422);

    await expect(page.getByTestId('validation-errors')).toBeVisible();

    await page.goto('/queue');
    await expect(page.getByTestId('queue-row-acc_bm1')).toBeVisible();
    await expect(page.getByTestId('queue-row-acc_bm1')).toContainText('ООО «БиллХост»');

    const unexpectedConsoleErrors = runtimeMonitor.consoleErrors.filter(
      (msg) => !msg.includes('status of 422'),
    );
    expect(unexpectedConsoleErrors).toEqual([]);
  });

  test('limited-data-mode-5-column-csv-banners', async ({ page, runtimeMonitor }) => {
    await loginAsOperator(page);
    await page.goto('/import');

    // 1. Загрузить минимальный 5-колоночный CSV без balance и auto_prolong.
    const limitedCsv = [
      'account_id,service_id,price,expires_at,status',
      'acc_lim1,srv_l1,4000.00,2026-12-03,active',
      'acc_lim2,srv_l2,3000.00,2026-12-06,active',
    ].join('\n');

    await page.locator('#csv-file').setInputFiles({
      name: 'limited.csv',
      mimeType: 'text/csv',
      buffer: Buffer.from(limitedCsv, 'utf8'),
    });
    await page.getByLabel('Дата среза (опционально)').fill('2026-12-01');

    const limPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/import' && res.request().method() === 'POST',
    );
    await page.getByTestId('csv-upload-submit').click();
    expect((await limPromise).status()).toBe(200);

    const limitedNotice = page.getByTestId('import-limited-mode-notice');
    await expect(limitedNotice).toBeVisible();
    await expect(limitedNotice).toContainText('Только сроки и статусы');
    await expect(page.locator('#import-result')).toContainText('оценено: 2, без оценки: 0');

    // 2. Перейти на /queue: проверить баннер и попадание acc_lim1 в work, а acc_lim2 в low_risk.
    await page.getByTestId('import-go-queue').click();
    await expect(page).toHaveURL(/\/queue$/);

    const queueBanner = page.getByTestId('queue-limited-mode-banner');
    await expect(queueBanner).toBeVisible();
    await expect(queueBanner).toContainText('Только сроки и статусы');

    await expect(page.getByTestId('queue-row-acc_lim1')).toBeVisible();
    await expect(page.getByTestId('queue-row-acc_lim2')).toHaveCount(0);

    await page.getByTestId('queue-view-select').selectOption('low_risk');
    await expect(page).toHaveURL(/tab=low_risk/);
    await expect(page.getByTestId('queue-row-acc_lim2')).toBeVisible();

    // 3. Выход из режима при загрузке полного CSV с balance и auto_prolong.
    await page.goto('/import');
    const fullCsv = [
      'account_id,service_id,price,expires_at,status,balance,auto_prolong',
      'acc_lim1,srv_l1,4000.00,2026-12-03,active,0.00,0',
      'acc_lim2,srv_l2,3000.00,2026-12-06,active,5000.00,1',
    ].join('\n');

    await page.locator('#csv-file').setInputFiles({
      name: 'full.csv',
      mimeType: 'text/csv',
      buffer: Buffer.from(fullCsv, 'utf8'),
    });
    await page.getByLabel('Дата среза (опционально)').fill('2026-12-08');

    const fullPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/import' && res.request().method() === 'POST',
    );
    await page.getByTestId('csv-upload-submit').click();
    expect((await fullPromise).status()).toBe(200);

    await expect(page.getByTestId('import-limited-mode-notice')).toHaveCount(0);

    await page.getByTestId('import-go-queue').click();
    await expect(page).toHaveURL(/\/queue$/);
    await expect(page.getByTestId('queue-limited-mode-banner')).toHaveCount(0);

    expect(runtimeMonitor.consoleErrors).toEqual([]);
  });
});
