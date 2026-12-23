// spec: specs/norisk-mvp.plan.md
// seed: tests/seed.spec.ts

import { test, expect, loginAsOperator, importCsvSnapshot } from '../fixtures';

test.describe('Главный сквозной сценарий P1 (обычный режим, snapshot_1.csv → snapshot_2.csv)', () => {
  test('p1-snapshot-2-diff-and-report-metrics', async ({ page }) => {
    // Предусловие: загружен snapshot_1.csv (2026-12-01), acc_101 -> contacted, acc_105 -> skipped, acc_102 -> control (без контакта).
    await loginAsOperator(page);
    const snap1Res = await importCsvSnapshot(page, 'snapshot_1.csv', '2026-12-01');
    expect(snap1Res.status()).toBe(200);

    await page.goto('/queue');
    await page.getByRole('link', { name: 'ООО Альфа', exact: true }).click();
    const contactedResPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await page
      .getByRole('button', { name: 'Отметить контакт' })
      .click();
    expect((await contactedResPromise).status()).toBe(200);

    await page.goto('/queue');
    const skipResPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await page.getByRole('button', { name: 'Пропустить ИП Бета' }).click();
    expect((await skipResPromise).status()).toBe(200);
    await expect(page.locator('tbody tr', { hasText: 'acc_102' })).toContainText('Пропущен');

    // 1. Открыть /import, выбрать snapshot_2.csv, указать дату среза 2026-12-08 и нажать «Загрузить и рассчитать».
    const snap2Res = await importCsvSnapshot(page, 'snapshot_2.csv', '2026-12-08');
    expect(snap2Res.status()).toBe(200);

    const importResult = page.locator('#import-result');
    await expect(importResult).toContainText('08.12.2026');
    await expect(importResult).toContainText('Клиентов: 5 (оценено: 3, без оценки: 2)');
    await expect(importResult).toContainText('Новые назначения: рабочая группа — 1, контрольная группа — 0');
    await expect(importResult).toContainText('События за период: продлено — 2, ушло — 2');

    // 2. Нажать «Открыть отчёт →» для перехода на /report (window=30, min_loss=0).
    await importResult.getByRole('link', { name: 'Открыть отчёт →' }).click();
    await expect(page).toHaveURL(/\/report$/);

    const reportBody = page.locator('#report-body');
    await expect(reportBody).toContainText('Окно: 08.11.2026 — 08.12.2026 (30 дн.)');
    await expect(reportBody).toContainText('Порог потерь: 0 ₽');

    const warningBanner = reportBody.getByRole('status');
    await expect(warningBanner).toContainText('Внимание: предварительный результат');
    await expect(warningBanner).toContainText(
      'Недостаточно данных для статистического вывода: менее 20 клиентов с исходами в рабочей или контрольной группе',
    );

    await expect(reportBody).toContainText('Разница продлений среди клиентов с исходом');
    await expect(reportBody).toContainText('Разница продлений по всей группе');
    await expect(reportBody.getByText('+50.0 п.п.')).toHaveCount(1);
    await expect(reportBody.getByText('+33.3 п.п.')).toHaveCount(1);

    const mainTable = page.getByRole('region', { name: 'Сравнение рабочей и контрольной групп' });
    const workRow = mainTable.locator('tbody tr', { hasText: 'Рабочая группа' });
    await expect(workRow.locator('td')).toHaveText([
      '3',
      '2',
      '1',
      '1',
      '0',
      '50.0%',
      '33.3%',
      '5 000,00 ₽',
      '0 (0 усл.)',
    ]);

    const controlRow = mainTable.locator('tbody tr', { hasText: 'Контрольная группа' });
    await expect(controlRow.locator('td')).toHaveText([
      '1',
      '1',
      '0',
      '0',
      '1',
      '0.0%',
      '0.0%',
      '4 000,00 ₽',
      '0 (0 усл.)',
    ]);

    const breakdownTable = page.getByRole('region', {
      name: 'Разбивка рабочей группы по статусу контакта',
    });
    const contactedRow = breakdownTable.locator('tbody tr', { hasText: 'Связались' });
    await expect(contactedRow.locator('td')).toHaveText([
      '1',
      '1',
      '1',
      '0',
      '0',
      '100.0%',
      '100.0%',
      '5 000,00 ₽',
      '0 (0 усл.)',
    ]);

    const skippedRow = breakdownTable.locator('tbody tr', { hasText: 'Пропущены' });
    await expect(skippedRow.locator('td')).toHaveText([
      '1',
      '1',
      '0',
      '1',
      '0',
      '0.0%',
      '0.0%',
      '0,00 ₽',
      '0 (0 усл.)',
    ]);

    const noneRow = breakdownTable.locator('tbody tr', { hasText: 'Без контакта' });
    await expect(noneRow.locator('td')).toHaveText([
      '1',
      '0',
      '0',
      '0',
      '0',
      '—',
      '0.0%',
      '0,00 ₽',
      '0 (0 усл.)',
    ]);

    // 3. Переключить период отчёта на «60 дней», а затем на «90 дней».
    await page.getByRole('link', { name: '60 дней' }).click();
    await expect(page).toHaveURL(/\/report\?window=60&min_loss=0/);
    await expect(reportBody).toContainText('(60 дн.)');
    await expect(workRow.locator('td').nth(7)).toHaveText('5 000,00 ₽');

    await page.getByRole('link', { name: '90 дней' }).click();
    await expect(page).toHaveURL(/\/report\?window=90&min_loss=0/);
    await expect(reportBody).toContainText('Окно: 09.09.2026 — 08.12.2026 (90 дн.)');
    await expect(workRow.locator('td').nth(7)).toHaveText('5 000,00 ₽');
    await expect(controlRow.locator('td').nth(4)).toHaveText('1');

    // 4. Ввести в фильтр «Мин. потери (₽)» значение 1800 и нажать «Применить».
    await page.getByRole('spinbutton', { name: 'Мин. потери (₽)' }).fill('1800');
    await page.getByRole('button', { name: 'Применить' }).click();

    await expect(page).toHaveURL(/min_loss=1800/);
    await expect(reportBody).toContainText(/Порог потерь:\s*1\s?800 ₽/);

    await expect(
      mainTable.locator('tbody tr', { hasText: 'Рабочая группа' }).locator('td'),
    ).toHaveText(['1', '1', '1', '0', '0', '100.0%', '100.0%', '5 000,00 ₽', '0 (0 усл.)']);

    await expect(
      mainTable.locator('tbody tr', { hasText: 'Контрольная группа' }).locator('td'),
    ).toHaveText(['1', '1', '0', '0', '1', '0.0%', '0.0%', '4 000,00 ₽', '0 (0 усл.)']);

    await expect(
      breakdownTable.locator('tbody tr', { hasText: 'Связались' }).locator('td'),
    ).toHaveText(['1', '1', '1', '0', '0', '100.0%', '100.0%', '5 000,00 ₽', '0 (0 усл.)']);

    await expect(
      breakdownTable.locator('tbody tr', { hasText: 'Пропущены' }).locator('td'),
    ).toHaveText(['0', '0', '0', '0', '0', '—', '—', '0,00 ₽', '0 (0 усл.)']);
  });
});
