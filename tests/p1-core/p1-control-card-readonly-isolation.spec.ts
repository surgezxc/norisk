// spec: specs/norisk-mvp.plan.md
// seed: tests/seed.spec.ts

import { test, expect, loginAsOperator, importCsvSnapshot } from '../fixtures';

test.describe('Главный сквозной сценарий P1 (обычный режим, snapshot_1.csv → snapshot_2.csv)', () => {
  test('p1-control-card-readonly-isolation', async ({ page }) => {
    // Предусловие: авторизация и загрузка snapshot_1.csv (2026-12-01).
    await loginAsOperator(page);
    const importRes = await importCsvSnapshot(page, 'snapshot_1.csv', '2026-12-01');
    expect(importRes.status()).toBe(200);

    // 1. Открыть /queue?tab=control и перейти по ссылке «Просмотр» в карточку ИП Бета (acc_102).
    await page.goto('/queue?tab=control');
    await page.getByRole('link', { name: 'Просмотр ИП Бета' }).click();
    await expect(page).toHaveURL(/\/customers\/\d+/);

    await expect(page.locator('main')).toContainText('Контроль (control)');
    await expect(page.getByRole('heading', { name: 'ИП Бета', level: 1 })).toBeVisible();
    await expect(page.locator('main')).toContainText('ID: acc_102');
    await expect(page.locator('main')).toContainText('Email: beta@example.test');
    await expect(page.locator('main')).toContainText('Баланс: 1 000,00 ₽');
    await expect(page.locator('main')).toContainText('70 / 100');
    await expect(page.locator('main')).toContainText('1 050,00 ₽');

    const serviceRow = page
      .getByRole('region', { name: 'Таблица услуг клиента' })
      .locator('tbody tr')
      .first();
    await expect(serviceRow).toContainText('VPS Start');
    await expect(serviceRow).toContainText('srv_1002');
    await expect(serviceRow).toContainText('Приостановлена');
    await expect(serviceRow).toContainText('2 000,00 ₽');
    await expect(serviceRow).toContainText('10.12.2026');
    await expect(serviceRow).toContainText('Вкл');

    const operatorPanel = page.getByRole('complementary', { name: 'Рабочая панель оператора' });
    await expect(
      operatorPanel.getByRole('heading', { name: 'Контрольная группа — только просмотр' }),
    ).toBeVisible();
    await expect(operatorPanel).toContainText('31.12.2026');

    await expect(page.locator('#draft-text')).toHaveCount(0);
    await expect(page.locator('#action-panel')).toHaveCount(0);
    await expect(
      page.getByRole('button', { name: 'Скопировать черновик и отметить contacted' }),
    ).toHaveCount(0);
    await expect(page.getByRole('button', { name: 'Пропустить (skipped)' })).toHaveCount(0);
    await expect(page.getByRole('button', { name: 'Отменить отметку (undone)' })).toHaveCount(0);
    await expect(
      page.getByRole('textbox', { name: 'Заметка к контакту (опционально)' }),
    ).toHaveCount(0);
  });
});
