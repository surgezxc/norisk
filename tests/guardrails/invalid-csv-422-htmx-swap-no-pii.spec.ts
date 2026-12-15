// spec: specs/norisk-mvp.plan.md
// seed: tests/seed.spec.ts

import { test, expect, loginAsOperator, importCsvSnapshot } from '../fixtures';

test.describe('Негативные и защитные сценарии (обычный режим)', () => {
  test('invalid-csv-422-htmx-swap-no-pii', async ({ page }) => {
    // Предусловие: обычный режим, чистая БД, оператор авторизован на /import.
    await loginAsOperator(page);
    await expect(page).toHaveURL(/\/import$/);

    // 1. Выбрать файл docs/fixtures/snapshot_invalid.csv, указать дату среза 2026-12-01 и нажать «Загрузить и рассчитать».
    const importRes = await importCsvSnapshot(page, 'snapshot_invalid.csv', '2026-12-01');
    expect(importRes.status()).toBe(422);

    const importResult = page.locator('#import-result');
    const alertBox = importResult.getByRole('alert');
    await expect(alertBox).toBeVisible();
    await expect(alertBox).toContainText(
      'Снимок отклонён из-за ошибок валидации (данные в базе не изменены)',
    );

    const errorItems = alertBox.getByRole('listitem');
    await expect(errorItems).toHaveCount(4);
    await expect(errorItems.nth(0)).toContainText('Строка 2, поле price');
    await expect(errorItems.nth(0)).toContainText('отрицательным');
    await expect(errorItems.nth(1)).toContainText('Строка 3, поле service_id');
    await expect(errorItems.nth(1)).toContainText('дубликат');
    await expect(errorItems.nth(2)).toContainText('Строка 3, поле expires_at');
    await expect(errorItems.nth(2)).toContainText('формат даты');
    await expect(errorItems.nth(3)).toContainText('Строка 3, поле status');
    await expect(errorItems.nth(3)).toContainText('неизвестный статус услуги');

    // Строго 0 вхождений ПДн из snapshot_invalid.csv в тексте и HTML всей страницы (152-ФЗ).
    const { bodyText, docHtml } = await page.evaluate(() => ({
      bodyText: document.body.innerText,
      docHtml: document.documentElement.innerHTML,
    }));
    for (const pii of ['secret-pii@example.test', 'other-pii@example.test']) {
      expect(bodyText, `Page bodyText must not leak PII: ${pii}`).not.toContain(pii);
      expect(docHtml, `Page HTML must not leak PII: ${pii}`).not.toContain(pii);
    }

    const historyRow = page
      .getByRole('region', { name: 'История последних прогонов импорта' })
      .locator('tbody tr')
      .first();
    await expect(historyRow).toContainText('Отклонён');
    const cells = historyRow.locator('td');
    await expect(cells.nth(4)).toHaveText('0');
    await expect(cells.nth(5)).toHaveText('0');
    await expect(cells.nth(6)).toHaveText('0');

    // 2. Перейти на /queue — очередь пуста, частичные данные не записаны.
    await page.goto('/queue');
    await expect(page.locator('#queue-table tbody tr')).toHaveCount(0);
    await expect(page.locator('main')).not.toContainText('secret-pii@example.test');
    await expect(page.locator('main')).not.toContainText('other-pii@example.test');
  });
});
