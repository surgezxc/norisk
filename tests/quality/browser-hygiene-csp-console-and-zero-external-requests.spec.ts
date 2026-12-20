// spec: specs/norisk-mvp.plan.md
// seed: tests/seed.spec.ts

import { test, expect, loginAsOperator, importCsvSnapshot } from '../fixtures';

test.describe('Чистота браузера (152-ФЗ / CSP / консоль) и адаптивность интерфейса', () => {
  test('browser-hygiene-csp-console-and-zero-external-requests', async ({
    page,
    runtimeMonitor,
  }) => {
    // 1. Пройти полный happy-path через все экраны приложения.
    await loginAsOperator(page);
    await expect(page).toHaveURL(/\/import$/);

    const snap1Res = await importCsvSnapshot(page, 'snapshot_1.csv', '2026-12-01');
    expect(snap1Res.status()).toBe(200);

    await page.locator('#import-result').getByRole('link', { name: 'Перейти в очередь →' }).click();
    await expect(page).toHaveURL(/\/queue/);

    const tabsNav = page.getByRole('navigation', { name: 'Вкладки очереди' });
    await tabsNav.getByRole('link', { name: 'Контрольная группа (только чтение) 1' }).click();
    await expect(page).toHaveURL(/tab=control/);

    await tabsNav.getByRole('link', { name: 'Без оценки 1' }).click();
    await expect(page).toHaveURL(/tab=no_score/);

    await tabsNav.getByRole('link', { name: 'Рабочая очередь 2' }).click();
    await expect(page).toHaveURL(/tab=work/);

    // Карточка acc_101 (work): копирование черновика и contacted.
    await page.getByRole('link', { name: 'ООО Альфа', exact: true }).click();
    await expect(page).toHaveURL(/\/customers\/\d+/);

    const contactedPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await page
      .getByRole('button', { name: 'Скопировать черновик и отметить контакт' })
      .click();
    expect((await contactedPromise).status()).toBe(200);
    await expect(page.locator('#action-panel')).toContainText('Статус: Связались');

    // Карточка acc_102 (control): только просмотр.
    await page.goto('/queue?tab=control');
    await page.getByRole('link', { name: 'Просмотр ИП Бета' }).click();
    await expect(page).toHaveURL(/\/customers\/\d+/);
    await expect(
      page.getByRole('heading', { name: 'Контрольная группа — только просмотр' }),
    ).toBeVisible();

    // Импорт snapshot_2.csv и переход в /report с переключением 30 / 60 / 90 дней.
    const snap2Res = await importCsvSnapshot(page, 'snapshot_2.csv', '2026-12-08');
    expect(snap2Res.status()).toBe(200);

    await page.locator('#import-result').getByRole('link', { name: 'Открыть отчёт →' }).click();
    await expect(page).toHaveURL(/\/report$/);

    await page.getByRole('link', { name: '60 дней' }).click();
    await expect(page).toHaveURL(/window=60/);

    await page.getByRole('link', { name: '90 дней' }).click();
    await expect(page).toHaveURL(/window=90/);

    await page.getByRole('link', { name: '30 дней' }).click();
    await expect(page).toHaveURL(/window=30/);

    // Проверки чистоты браузера и 152-ФЗ сетевой изоляции.
    expect(runtimeMonitor.pageErrors, 'Expected strictly 0 unhandled pageerror events').toEqual([]);
    expect(runtimeMonitor.consoleErrors, 'Expected strictly 0 console.error entries').toEqual([]);
    expect(runtimeMonitor.cspViolations, 'Expected strictly 0 CSP violations').toEqual([]);

    expect(runtimeMonitor.requests.length).toBeGreaterThan(0);

    const externalRequests = runtimeMonitor.requests.filter((req) => {
      const parsed = new URL(req.url);
      return parsed.hostname !== '127.0.0.1' && parsed.hostname !== 'localhost';
    });
    expect(externalRequests, 'Expected strictly 0 external network requests').toEqual([]);

    const requestedPaths = new Set(runtimeMonitor.requests.map((req) => new URL(req.url).pathname));
    expect(requestedPaths.has('/static/app.css')).toBe(true);
    expect(requestedPaths.has('/static/htmx.min.js')).toBe(true);
    expect(requestedPaths.has('/static/app.js')).toBe(true);
  });
});
