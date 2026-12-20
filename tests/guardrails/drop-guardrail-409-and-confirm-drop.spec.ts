// spec: specs/norisk-mvp.plan.md
// seed: tests/seed.spec.ts

import { test, expect, loginAsOperator, importCsvSnapshot } from '../fixtures';

test.describe('Негативные и защитные сценарии (обычный режим)', () => {
  test('drop-guardrail-409-and-confirm-drop', async ({ page }) => {
    // Предусловие: обычный режим, чистая БД, оператор авторизован на /import.
    await loginAsOperator(page);
    await expect(page).toHaveURL(/\/import$/);

    // 1. Загрузить базовый снимок docs/fixtures/snapshot_drop_base.csv (10 активных услуг) с датой среза 2026-12-01.
    const baseRes = await importCsvSnapshot(page, 'snapshot_drop_base.csv', '2026-12-01');
    expect(baseRes.status()).toBe(200);

    const importResult = page.locator('#import-result');
    await expect(importResult).toContainText('Клиентов: 10 (оценено: 10, без оценки: 0)');
    await expect(importResult).toContainText('События за период: продлено — 0, ушло — 0');

    // 2. Загрузить снимок docs/fixtures/snapshot_drop_30pct.csv (пропало 3 из 10 -> 30.0% > 20%) с датой среза 2026-12-08.
    const dropRes = await importCsvSnapshot(page, 'snapshot_drop_30pct.csv', '2026-12-08');
    expect(dropRes.status()).toBe(409);

    const alertBox = importResult.getByRole('alert');
    await expect(alertBox).toBeVisible();
    await expect(alertBox).toContainText(
      'Предохранитель импорта: пропало более 20% активных услуг (30.0%)',
    );
    await expect(alertBox).toContainText(
      'Из 10 ранее активных/приостановленных услуг в новом снимке отсутствует 3 (30.0%). Автоматическая фиксация уходов заблокирована, база не изменена',
    );

    const pendingTokenInput = importResult.locator('input[name="pending_token"]');
    await expect(pendingTokenInput).toHaveCount(1);
    const pendingToken = await pendingTokenInput.inputValue();
    expect(pendingToken.trim().length).toBeGreaterThan(0);

    const confirmDropInput = importResult.locator('input[name="confirm_drop"]');
    await expect(confirmDropInput).toHaveValue('true');

    const confirmBtn = importResult.getByRole('button', {
      name: 'Подтвердить пропажу и завершить импорт',
    });
    await expect(confirmBtn).toBeVisible();

    const historyFirstRow = page
      .getByRole('region', { name: 'История последних прогонов импорта' })
      .locator('tbody tr')
      .first();
    await expect(historyFirstRow).toContainText('Ждёт подтверждения');
    await expect(historyFirstRow).toContainText('Пропало активных услуг: 3 из 10');

    // 3. Нажать кнопку «Подтвердить пропажу и завершить импорт».
    const confirmResPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/import' && res.request().method() === 'POST',
    );
    await confirmBtn.click();
    const confirmRes = await confirmResPromise;
    expect(confirmRes.status()).toBe(200);

    await expect(importResult).toContainText('08.12.2026');
    await expect(importResult).toContainText('Клиентов: 7 (оценено: 7, без оценки: 0)');
    await expect(importResult).toContainText('События за период: продлено — 0, ушло — 3');
  });
});
