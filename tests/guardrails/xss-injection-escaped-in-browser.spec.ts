// spec: SECURITY.md
// seed: tests/seed.spec.ts

import { test, expect, loginAsOperator, importCsvSnapshot } from '../fixtures';

test.describe('Негативные и защитные сценарии (обычный режим)', () => {
  test('xss-injection-escaped-in-browser', async ({ page }) => {
    const dialogs: string[] = [];
    page.on('dialog', async (dialog) => {
      dialogs.push(dialog.message());
      await dialog.dismiss();
    });

    const operatorPayload = '<script>window.__xss=1</script>';
    const notePayload = '<script>window.__xss=2</script>"><img src=x onerror="window.__xss=3">';

    // 1. Вход с вредным текстом в имени оператора.
    await loginAsOperator(page, operatorPayload);
    const importRes = await importCsvSnapshot(page, 'snapshot_1.csv', '2026-12-01');
    expect(importRes.status()).toBe(200);

    await page.goto('/queue');
    await expect(page.locator('header')).toContainText(operatorPayload);
    expect(await page.evaluate(() => (window as unknown as Record<string, unknown>).__xss)).toBeUndefined();

    // 2. Открыть первого клиента в рабочей очереди (ООО Альфа) и сохранить заметку с <script> и <img>.
    const alphaQueueRow = page.locator('tbody tr', { hasText: 'acc_101' });
    await alphaQueueRow.getByRole('link', { name: 'ООО Альфа', exact: true }).click();
    await expect(page).toHaveURL(/\/customers\/\d+/);

    const actionPanel = page.locator('#action-panel');
    const noteInput = actionPanel.getByRole('textbox', { name: 'Заметка к контакту (опционально)' });
    await noteInput.fill(notePayload);

    const actionResPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await actionPanel.getByRole('button', { name: 'Отметить contacted с заметкой' }).click();
    const actionRes = await actionResPromise;
    expect(actionRes.status()).toBe(200);

    await expect(actionPanel).toContainText(notePayload);
    expect(await page.evaluate(() => (window as unknown as Record<string, unknown>).__xss)).toBeUndefined();

    // 3. Перезагрузка страницы: пейлоады отображаются как текст, скрипты не выполняются.
    await page.reload();
    await expect(page.locator('header')).toContainText(operatorPayload);
    await expect(page.locator('#action-panel .ant-timeline-note').first()).toHaveText(notePayload);
    expect(await page.evaluate(() => (window as unknown as Record<string, unknown>).__xss)).toBeUndefined();
    expect(dialogs).toEqual([]);
  });
});
