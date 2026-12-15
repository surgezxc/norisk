// spec: specs/norisk-mvp.plan.md
// seed: tests/seed.spec.ts

import { test, expect, loginAsOperator, importCsvSnapshot } from '../fixtures';
import type { Locator, Page } from '@playwright/test';

async function assertNoHorizontalOverflow(page: Page, expectedMaxWidth: number): Promise<void> {
  const metrics = await page.evaluate(() => ({
    scrollWidth: document.documentElement.scrollWidth,
    innerWidth: window.innerWidth,
  }));
  expect(
    metrics.scrollWidth,
    `Horizontal overflow on ${page.url()}: scrollWidth=${metrics.scrollWidth} > innerWidth=${metrics.innerWidth}`,
  ).toBeLessThanOrEqual(metrics.innerWidth);
  expect(metrics.innerWidth).toBeLessThanOrEqual(expectedMaxWidth);
}

async function assertFitsHorizontallyInViewport(locator: Locator, viewportWidth: number): Promise<void> {
  await expect(locator).toBeVisible();
  const box = await locator.boundingBox();
  expect(box, 'Expected visible element to have boundingBox').not.toBeNull();
  expect(box!.x).toBeGreaterThanOrEqual(-1);
  expect(box!.x + box!.width).toBeLessThanOrEqual(viewportWidth + 1);
}

test.describe('Чистота браузера (152-ФЗ / CSP / консоль) и адаптивность интерфейса', () => {
  test('responsive-layout-mobile-390-and-desktop-1440', async ({
    page,
    browser,
    serverUrl,
    runtimeMonitor,
  }) => {
    // Предусловие: загружены snapshot_1.csv, выполнены действия (acc_101 contacted, acc_105 skipped) и загружен snapshot_2.csv.
    await loginAsOperator(page);
    expect((await importCsvSnapshot(page, 'snapshot_1.csv', '2026-12-01')).status()).toBe(200);

    await page.goto('/queue');
    await page.getByRole('link', { name: 'ООО Альфа', exact: true }).click();
    await expect(page).toHaveURL(/\/customers\/\d+/);
    const workCustomerPath = new URL(page.url()).pathname;

    const contactedPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await page
      .getByRole('button', { name: 'Скопировать черновик и отметить contacted' })
      .click();
    expect((await contactedPromise).status()).toBe(200);

    await page.goto('/queue');
    const skipPromise = page.waitForResponse(
      (res) => /\/customers\/\d+\/actions$/.test(new URL(res.url()).pathname) && res.request().method() === 'POST',
    );
    await page.getByRole('button', { name: 'Пропустить Эпсилон' }).click();
    expect((await skipPromise).status()).toBe(200);

    expect((await importCsvSnapshot(page, 'snapshot_2.csv', '2026-12-08')).status()).toBe(200);

    const viewports = [
      { label: 'mobile', width: 390, height: 844 },
      { label: 'desktop', width: 1440, height: 900 },
    ] as const;

    // 1 и 2. Проверить все 5 экранов (/login, /import, /queue, /customers/{id}, /report) на 390×844 и 1440×900.
    for (const vp of viewports) {
      // Экран 1: /login в отдельном неавторизованном контексте.
      const anonContext = await browser.newContext({
        baseURL: serverUrl,
        viewport: { width: vp.width, height: vp.height },
      });
      try {
        await runtimeMonitor.attachToContext(anonContext);
        const anonPage = await anonContext.newPage();
        await anonPage.goto('/login');
        await assertNoHorizontalOverflow(anonPage, vp.width);
        await assertFitsHorizontallyInViewport(
          anonPage.getByRole('heading', { name: 'Вход в рабочую панель', level: 1 }),
          vp.width,
        );
        await assertFitsHorizontallyInViewport(
          anonPage.getByRole('button', { name: 'Войти в панель' }),
          vp.width,
        );
      } finally {
        await anonContext.close();
      }

      await page.setViewportSize({ width: vp.width, height: vp.height });

      // Экран 2: /import
      await page.goto('/import');
      await assertNoHorizontalOverflow(page, vp.width);
      await assertFitsHorizontallyInViewport(
        page.getByRole('heading', { name: 'Импорт снимка', level: 1 }),
        vp.width,
      );
      await assertFitsHorizontallyInViewport(
        page.getByRole('navigation', { name: 'Разделы' }),
        vp.width,
      );
      await assertFitsHorizontallyInViewport(
        page.getByRole('button', { name: 'Загрузить и рассчитать' }),
        vp.width,
      );

      // Экран 3: /queue
      await page.goto('/queue');
      await assertNoHorizontalOverflow(page, vp.width);
      await assertFitsHorizontallyInViewport(
        page.getByRole('heading', { name: 'Очередь приоритетов', level: 1 }),
        vp.width,
      );
      await assertFitsHorizontallyInViewport(
        page.getByRole('navigation', { name: 'Разделы' }),
        vp.width,
      );
      await assertFitsHorizontallyInViewport(
        page.getByRole('button', { name: 'Применить' }),
        vp.width,
      );

      // Экран 4: /customers/{id} (клиент work)
      await page.goto(workCustomerPath);
      await assertNoHorizontalOverflow(page, vp.width);
      await assertFitsHorizontallyInViewport(
        page.getByRole('heading', { name: 'ООО Альфа', level: 1 }),
        vp.width,
      );
      await assertFitsHorizontallyInViewport(
        page.getByRole('navigation', { name: 'Разделы' }),
        vp.width,
      );
      await assertFitsHorizontallyInViewport(
        page.getByRole('button', { name: 'Скопировать черновик и отметить contacted' }),
        vp.width,
      );

      if (vp.label === 'desktop') {
        const servicesBox = await page
          .getByRole('region', { name: 'Таблица услуг клиента' })
          .boundingBox();
        const panelBox = await page
          .getByRole('complementary', { name: 'Рабочая панель оператора' })
          .boundingBox();
        expect(servicesBox).not.toBeNull();
        expect(panelBox).not.toBeNull();
        const horizontalOverlap =
          servicesBox!.x < panelBox!.x + panelBox!.width &&
          servicesBox!.x + servicesBox!.width > panelBox!.x;
        const verticalOverlap =
          servicesBox!.y < panelBox!.y + panelBox!.height &&
          servicesBox!.y + servicesBox!.height > panelBox!.y;
        expect(
          horizontalOverlap && verticalOverlap,
          'Desktop customer services table and operator panel must not overlap',
        ).toBe(false);
      }

      // Экран 5: /report
      await page.goto('/report');
      await assertNoHorizontalOverflow(page, vp.width);
      await assertFitsHorizontallyInViewport(
        page.getByRole('heading', {
          name: 'Отчёт: рабочая vs контрольная группа (ITT)',
          level: 1,
        }),
        vp.width,
      );
      await assertFitsHorizontallyInViewport(
        page.getByRole('navigation', { name: 'Разделы' }),
        vp.width,
      );
      await assertFitsHorizontallyInViewport(
        page.getByRole('button', { name: 'Применить' }),
        vp.width,
      );
    }
  });
});
