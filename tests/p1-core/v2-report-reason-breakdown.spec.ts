// spec: specs/norisk-v2-audit-improvements.plan.md
// seed: tests/seed.spec.ts

import { test, expect, loginAsOperator } from '../fixtures';

async function importInlineCsv(
  page: import('@playwright/test').Page,
  fileName: string,
  csvContent: string,
  asOf: string,
): Promise<void> {
  await page.goto('/import');
  await page.locator('#csv-file').setInputFiles({
    name: fileName,
    mimeType: 'text/csv',
    buffer: Buffer.from(csvContent, 'utf8'),
  });
  await page.getByLabel('Дата среза (опционально)').fill(asOf);
  const resPromise = page.waitForResponse(
    (res) => new URL(res.url()).pathname === '/import' && res.request().method() === 'POST',
  );
  await page.getByTestId('csv-upload-submit').click();
  expect((await resPromise).status()).toBe(200);
}

test.describe('Отчёт /report: таблица «Причины обращений и потерь» и учёт undone', () => {
  test.describe('Демо-режим (public_demo)', () => {
    test.use({ noriskMode: 'public_demo' });

    test('report-reason-breakdown-demo-cycle-and-undone', async ({ page, runtimeMonitor }) => {
      // 1. Открыть / и запустить демо в 1 клик.
      await page.goto('/');
      const demoStartPromise = page.waitForResponse(
        (res) => new URL(res.url()).pathname === '/demo/start' && res.request().method() === 'POST',
      );
      await page.getByTestId('demo-start-btn').click();
      expect((await demoStartPromise).status()).toBe(303);
      await expect(page).toHaveURL(/\/queue$/);

      // 2. В карточке первого клиента выбрать reason_tag=competitor, отметить контакт и сразу отменить (undone).
      await page.getByTestId('customer-link-demo_001').click();
      await expect(page).toHaveURL(/\/customers\/\d+/);

      const actionPanel = page.locator('#action-panel');
      await actionPanel.getByTestId('action-reason-tag').selectOption('competitor');

      const contactPromise = page.waitForResponse(
        (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
      );
      await actionPanel.getByTestId('mark-contacted-btn').click();
      expect((await contactPromise).status()).toBe(200);
      await expect(actionPanel.getByTestId('current-action-status')).toHaveText('Связались');

      const undoPromise = page.waitForResponse(
        (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
      );
      await actionPanel.getByTestId('mark-undone-btn').click();
      expect((await undoPromise).status()).toBe(200);
      await expect(actionPanel.getByTestId('current-action-status')).toHaveText('Не отработан');
      await expect(
        actionPanel.getByTestId('action-history').getByRole('listitem').first(),
      ).toContainText('Отменено');

      // 3. Перейти в /report и нажать «Прокрутить 7 дней (День 8) и рассчитать отчёт».
      await page.getByRole('navigation', { name: 'Разделы' }).getByRole('link', { name: 'Отчёт' }).click();
      await expect(page).toHaveURL(/\/report$/);

      const advancePromise = page.waitForResponse(
        (res) => new URL(res.url()).pathname === '/demo/advance' && res.request().method() === 'POST',
      );
      await page.getByTestId('demo-advance-btn').click();
      expect((await advancePromise).status()).toBe(303);
      await expect(page).toHaveURL(/\/report$/);

      const reasonSection = page.getByTestId('reason-breakdown-section');
      await expect(reasonSection).toBeVisible();
      await expect(reasonSection).toContainText('Причины обращений и потерь');

      const reasonTable = page.getByTestId('reason-breakdown-table');
      await expect(reasonTable).toBeVisible();
      const rowCount = await reasonTable.locator('tbody tr').count();
      expect(rowCount).toBeGreaterThanOrEqual(3);

      // Отменённый тег у demo_001 не добавляет лишнего клиента к причине «Переход к конкуренту».
      const competitorRow = reasonTable.locator('tbody tr', { hasText: 'Переход к конкуренту' });
      await expect(competitorRow).toHaveCount(1);
      await expect(competitorRow.locator('td').first()).toHaveText('1');

      expect(runtimeMonitor.consoleErrors).toEqual([]);
    });
  });

  test('report-reason-breakdown-monthly-lost-mrr-and-undone-cleanup', async ({
    page,
    runtimeMonitor,
  }) => {
    await loginAsOperator(page);

    // 1. Снимок 1 (2026-12-01): acc_yr (годовой 12000 -> 1000 ₽/мес) и acc_mo (месячный 2500 ₽/мес).
    const snap1 = [
      'account_id,service_id,display_name,email,plan_name,price,payment_term,expires_at,status,balance,auto_prolong',
      'acc_yr,srv_yr,"ООО Годовой",yr@example.test,"VDS Year",12000.00,year,2026-12-03,active,0,0',
      'acc_mo,srv_mo,"ИП Месячный",mo@example.test,"VPS Month",2500.00,month,2026-12-03,active,0,0',
    ].join('\n');
    await importInlineCsv(page, 'mrr_snap1.csv', snap1, '2026-12-01');

    // 2. Карточка acc_yr: reason_tag=price -> Отметить контакт.
    await page.goto('/queue');
    await page.getByTestId('customer-link-acc_yr').click();
    await expect(page).toHaveURL(/\/customers\/\d+/);
    await page.getByTestId('action-reason-tag').selectOption('price');
    const yrPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await page.getByTestId('mark-contacted-btn').click();
    expect((await yrPromise).status()).toBe(200);

    // 3. Карточка acc_mo: reason_tag=payment_failed -> Отметить контакт -> Отменить отметку (undone).
    await page.goto('/queue');
    await page.getByTestId('customer-link-acc_mo').click();
    await expect(page).toHaveURL(/\/customers\/\d+/);
    await page.getByTestId('action-reason-tag').selectOption('payment_failed');
    const moPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await page.getByTestId('mark-contacted-btn').click();
    expect((await moPromise).status()).toBe(200);

    const moUndoPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await page.getByTestId('mark-undone-btn').click();
    expect((await moUndoPromise).status()).toBe(200);

    // 4. Снимок 2 (2026-12-08): acc_yr ушёл (deleted), acc_mo продлился.
    const snap2 = [
      'account_id,service_id,display_name,email,plan_name,price,payment_term,expires_at,status,balance,auto_prolong',
      'acc_yr,srv_yr,"ООО Годовой",yr@example.test,"VDS Year",12000.00,year,2026-12-03,deleted,0,0',
      'acc_mo,srv_mo,"ИП Месячный",mo@example.test,"VPS Month",2500.00,month,2027-01-03,active,0,0',
    ].join('\n');
    await importInlineCsv(page, 'mrr_snap2.csv', snap2, '2026-12-08');

    await page.goto('/report?window=30&min_loss=0');
    const reasonTable = page.getByTestId('reason-breakdown-table');
    await expect(reasonTable).toBeVisible();

    const priceRow = reasonTable.locator('tbody tr', { hasText: 'Цена / дорого' });
    await expect(priceRow).toHaveCount(1);
    await expect(priceRow.locator('th, td')).toHaveText(['Цена / дорого', '1', '1', '1 000,00 ₽']);

    await expect(reasonTable).not.toContainText('Ошибка оплаты / карты');

    expect(runtimeMonitor.consoleErrors).toEqual([]);
  });
});
