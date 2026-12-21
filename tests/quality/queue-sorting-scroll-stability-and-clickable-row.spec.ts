// spec: docs/spec.md
// seed: tests/seed.spec.ts

import { test, expect } from '../fixtures';
import type { Page } from '@playwright/test';

async function scrollToY(page: Page, targetY: number): Promise<void> {
  await page.evaluate((y) => {
    window.scrollTo({ top: y, left: 0, behavior: 'instant' as ScrollBehavior });
  }, targetY);
  await expect
    .poll(async () => page.evaluate(() => Math.round(window.scrollY)))
    .toBe(targetY);
}

async function getScrollMetrics(page: Page): Promise<{ scrollY: number; maxScroll: number }> {
  return page.evaluate(() => ({
    scrollY: Math.round(window.scrollY),
    maxScroll: Math.max(0, document.documentElement.scrollHeight - window.innerHeight),
  }));
}

test.describe('Стабильность скролла при сортировке/фильтрации /queue и кликабельность строки', () => {
  test.use({ noriskMode: 'public_demo' });

  test('queue-sorting-scroll-stability-and-clickable-row', async ({ page }) => {
    // 1. Запустить авто-сидированное демо (170 клиентов) и открыть /queue на 900×844.
    await page.setViewportSize({ width: 900, height: 844 });
    await page.goto('/');

    const startPromise = page.waitForResponse(
      (res) => new URL(res.url()).pathname === '/demo/start' && res.request().method() === 'POST',
    );
    await page.getByRole('button', { name: 'Открыть живое демо в 1 клик' }).click();
    expect((await startPromise).status()).toBe(303);
    await expect(page).toHaveURL(/\/queue$/);

    // Длинная таблица на 50 строк (1-я страница из 52 на Дне 1); страница заметно длиннее окна.
    const rows = page.locator('#queue-table tbody tr');
    await expect(rows).toHaveCount(50);
    const initialMetrics = await getScrollMetrics(page);
    expect(initialMetrics.maxScroll).toBeGreaterThan(1500);

    // 2. Прокрутить к scrollY=350 и проверять, что клики по заголовкам сортировки, select и фильтрам не сбрасывают скролл вниз.
    await scrollToY(page, 350);

    // Клик по заголовку «Риск» -> risk_desc.
    const riskSortRes = page.waitForResponse(
      (res) =>
        new URL(res.url()).pathname === '/queue' &&
        new URL(res.url()).searchParams.get('sort') === 'risk_desc',
    );
    await page.getByTestId('sort-col-risk').click();
    expect((await riskSortRes).status()).toBe(200);
    await expect(page).toHaveURL(/sort=risk_desc/);
    await expect(
      page.locator('#queue-table th', { has: page.getByTestId('sort-col-risk') }),
    ).toHaveAttribute('aria-sort', 'descending');
    await expect(page.locator('#queue-table')).not.toHaveClass(/htmx-settling/);

    const afterRisk = await getScrollMetrics(page);
    expect(afterRisk.scrollY, `scrollY jumped after risk sort (maxScroll=${afterRisk.maxScroll})`).toBeGreaterThanOrEqual(280);
    expect(afterRisk.scrollY, `scrollY jumped after risk sort (maxScroll=${afterRisk.maxScroll})`).toBeLessThanOrEqual(400);

    // Клик по заголовку «Ожидаемые потери» -> loss_desc.
    const lossSortRes = page.waitForResponse(
      (res) =>
        new URL(res.url()).pathname === '/queue' &&
        new URL(res.url()).searchParams.get('sort') === 'loss_desc',
    );
    await page.getByTestId('sort-col-loss').click();
    expect((await lossSortRes).status()).toBe(200);
    await expect(page).toHaveURL(/sort=loss_desc/);
    await expect(
      page.locator('#queue-table th', { has: page.getByTestId('sort-col-loss') }),
    ).toHaveAttribute('aria-sort', 'descending');
    await expect(page.locator('#queue-table')).not.toHaveClass(/htmx-settling/);

    const afterLoss = await getScrollMetrics(page);
    expect(afterLoss.scrollY, `scrollY jumped after loss sort (maxScroll=${afterLoss.maxScroll})`).toBeGreaterThanOrEqual(280);
    expect(afterLoss.scrollY, `scrollY jumped after loss sort (maxScroll=${afterLoss.maxScroll})`).toBeLessThanOrEqual(400);

    // Двойной клик по «Статусу» -> status_asc -> status_desc, выбор в #queue-sort и возврат на loss_desc.
    const statusAscRes = page.waitForResponse(
      (res) =>
        new URL(res.url()).pathname === '/queue' &&
        new URL(res.url()).searchParams.get('sort') === 'status_asc',
    );
    await page.getByTestId('sort-col-status').click();
    expect((await statusAscRes).status()).toBe(200);
    await expect(page).toHaveURL(/sort=status_asc/);
    await expect(
      page.locator('#queue-table th', { has: page.getByTestId('sort-col-status') }),
    ).toHaveAttribute('aria-sort', 'ascending');
    await expect(page.locator('#queue-table')).not.toHaveClass(/htmx-settling/);

    const afterStatusAsc = await getScrollMetrics(page);
    expect(afterStatusAsc.scrollY, `scrollY jumped after status_asc sort (maxScroll=${afterStatusAsc.maxScroll})`).toBeGreaterThanOrEqual(280);
    expect(afterStatusAsc.scrollY, `scrollY jumped after status_asc sort (maxScroll=${afterStatusAsc.maxScroll})`).toBeLessThanOrEqual(400);

    const statusDescRes = page.waitForResponse(
      (res) =>
        new URL(res.url()).pathname === '/queue' &&
        new URL(res.url()).searchParams.get('sort') === 'status_desc',
    );
    await page.getByTestId('sort-col-status').click();
    expect((await statusDescRes).status()).toBe(200);
    await expect(page).toHaveURL(/sort=status_desc/);
    await expect(
      page.locator('#queue-table th', { has: page.getByTestId('sort-col-status') }),
    ).toHaveAttribute('aria-sort', 'descending');
    await expect(page.locator('#queue-table')).not.toHaveClass(/htmx-settling/);
    await expect(page.locator('#queue-sort')).toHaveValue('status_desc');

    const afterStatusDesc = await getScrollMetrics(page);
    expect(afterStatusDesc.scrollY, `scrollY jumped after status_desc sort (maxScroll=${afterStatusDesc.maxScroll})`).toBeGreaterThanOrEqual(280);
    expect(afterStatusDesc.scrollY, `scrollY jumped after status_desc sort (maxScroll=${afterStatusDesc.maxScroll})`).toBeLessThanOrEqual(400);

    const selectLossRes = page.waitForResponse(
      (res) =>
        new URL(res.url()).pathname === '/queue' &&
        new URL(res.url()).searchParams.get('sort') === 'loss_desc',
    );
    await page.locator('#queue-sort').selectOption('loss_desc');
    expect((await selectLossRes).status()).toBe(200);
    await expect(page).toHaveURL(/sort=loss_desc/);
    await expect(page.locator('#queue-table')).not.toHaveClass(/htmx-settling/);
    await expect(page.locator('#queue-sort')).toHaveValue('loss_desc');

    const afterSelectLoss = await getScrollMetrics(page);
    expect(afterSelectLoss.scrollY, `scrollY jumped after #queue-sort select (maxScroll=${afterSelectLoss.maxScroll})`).toBeGreaterThanOrEqual(280);
    expect(afterSelectLoss.scrollY, `scrollY jumped after #queue-sort select (maxScroll=${afterSelectLoss.maxScroll})`).toBeLessThanOrEqual(400);

    // Клик по сегменту статусов «Не отработаны».
    const pendingRes = page.waitForResponse(
      (res) =>
        new URL(res.url()).pathname === '/queue' &&
        new URL(res.url()).searchParams.get('status') === 'pending',
    );
    await page
      .getByRole('group', { name: 'Фильтр по статусу' })
      .getByRole('link', { name: 'Не отработаны' })
      .click();
    expect((await pendingRes).status()).toBe(200);
    await expect(page).toHaveURL(/status=pending/);
    await expect(
      page
        .getByRole('group', { name: 'Фильтр по статусу' })
        .getByRole('link', { name: 'Не отработаны' }),
    ).toHaveAttribute('aria-current', 'true');
    await expect(page.locator('#queue-table')).not.toHaveClass(/htmx-settling/);

    const afterPending = await getScrollMetrics(page);
    expect(afterPending.scrollY, `scrollY jumped after status segment click (maxScroll=${afterPending.maxScroll})`).toBeGreaterThanOrEqual(280);
    expect(afterPending.scrollY, `scrollY jumped after status segment click (maxScroll=${afterPending.maxScroll})`).toBeLessThanOrEqual(400);

    // 3. На мобильном viewport 390×844 при scrollY=500 фокусировка и смена #queue-sort сохраняет scrollY около 500.
    await page.setViewportSize({ width: 390, height: 844 });
    await page.goto('/queue');
    await expect(rows).toHaveCount(50);

    await scrollToY(page, 500);
    const mobileSortSelect = page.locator('#queue-sort');
    await mobileSortSelect.focus();
    const mobileSortRes = page.waitForResponse(
      (res) =>
        new URL(res.url()).pathname === '/queue' &&
        new URL(res.url()).searchParams.get('sort') === 'risk_desc',
    );
    await mobileSortSelect.selectOption('risk_desc');
    expect((await mobileSortRes).status()).toBe(200);
    await expect(page).toHaveURL(/sort=risk_desc/);
    await expect(page.locator('#queue-table')).not.toHaveClass(/htmx-settling/);
    await expect(page.locator('#queue-sort')).toHaveValue('risk_desc');

    const afterMobileSort = await getScrollMetrics(page);
    expect(afterMobileSort.scrollY, `scrollY jumped on 390x844 #queue-sort (maxScroll=${afterMobileSort.maxScroll})`).toBeGreaterThanOrEqual(420);
    expect(afterMobileSort.scrollY, `scrollY jumped on 390x844 #queue-sort (maxScroll=${afterMobileSort.maxScroll})`).toBeLessThanOrEqual(580);

    // 4. Кликабельная вся строка и быстрая кнопка «Пропустить».
    await page.setViewportSize({ width: 900, height: 844 });
    await page.goto('/queue');
    await expect(rows).toHaveCount(50);

    // Кнопка «Пропустить» обновляет статус строки в «Пропущен» без ухода со страницы /queue.
    const firstRow = rows.nth(0);
    const firstRowTestId = await firstRow.getAttribute('data-testid');
    expect(firstRowTestId).toBeTruthy();

    const skipRes = page.waitForResponse(
      (res) =>
        /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) &&
        res.request().method() === 'POST',
    );
    await firstRow.getByRole('button', { name: /^Пропустить / }).click();
    expect((await skipRes).status()).toBe(200);
    await expect(page).toHaveURL(/\/queue$/);
    await expect(page.getByTestId(firstRowTestId!)).toContainText('Пропущен');

    // Клик по ячейке причины риска открывает карточку клиента /customers/...
    const secondRow = rows.nth(1);
    const expectedHref = await secondRow.getAttribute('data-href');
    expect(expectedHref).toMatch(/^\/customers\/\d+/);
    const customerName = (await secondRow.locator('.cell-primary').innerText()).trim();
    expect(customerName.length).toBeGreaterThan(0);

    await secondRow.locator('td.cell-reason').click();
    await expect(page).toHaveURL(/\/customers\/\d+/);
    await expect(page.getByRole('heading', { name: customerName, level: 1 })).toBeVisible();
  });
});
