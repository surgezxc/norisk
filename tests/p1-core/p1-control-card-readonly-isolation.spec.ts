// spec: specs/norisk-mvp.plan.md
// seed: tests/seed.spec.ts

import { test, expect, loginAsOperator, importCsvSnapshot } from '../fixtures';

test.describe('Главный сквозной сценарий P1 (обычный режим, snapshot_1.csv → snapshot_2.csv)', () => {
  test('p1-control-card-readonly-isolation', async ({ page }) => {
    // Предусловие: авторизация и загрузка snapshot_1.csv (2026-12-01).
    await loginAsOperator(page);
    const importRes = await importCsvSnapshot(page, 'snapshot_1.csv', '2026-12-01');
    expect(importRes.status()).toBe(200);

    // 1. Открыть /queue?tab=control и перейти по ссылке «Просмотр» в карточку Эпсилон (acc_105).
    await page.goto('/queue?tab=control');
    await page.getByRole('link', { name: 'Просмотр Эпсилон' }).click();
    await expect(page).toHaveURL(/\/customers\/\d+/);

    await expect(page.locator('main')).toContainText('Контрольная группа');
    await expect(page.getByRole('heading', { name: 'Эпсилон', level: 1 })).toBeVisible();
    await expect(page.locator('main')).toContainText('ID: acc_105');
    await expect(page.locator('main')).toContainText('Email: epsilon@example.test');
    await expect(page.locator('main')).toContainText('Баланс: 0,00 ₽');
    await expect(page.locator('main')).toContainText('82 / 100');
    await expect(page.locator('main')).toContainText('1 850,76 ₽');

    const serviceRow = page
      .getByRole('region', { name: 'Таблица услуг клиента' })
      .locator('tbody tr')
      .first();
    await expect(serviceRow).toContainText('VPS Cluster');
    await expect(serviceRow).toContainText('srv_1005a');
    await expect(serviceRow).toContainText('Активна');
    await expect(serviceRow).toContainText('4 000,00 ₽');
    await expect(serviceRow).toContainText('03.12.2026');
    await expect(serviceRow).toContainText('Выкл');

    const operatorPanel = page.getByRole('complementary', { name: 'Рабочая панель оператора' });
    await expect(
      operatorPanel.getByRole('heading', { name: 'Контрольная группа — только просмотр' }),
    ).toBeVisible();
    await expect(operatorPanel).toContainText('31.12.2026');

    await expect(page.locator('#draft-text')).toHaveCount(0);
    await expect(page.locator('#action-panel')).toHaveCount(0);
    await expect(
      page.getByRole('button', { name: 'Отметить контакт' }),
    ).toHaveCount(0);
    await expect(page.getByRole('button', { name: 'Пропустить' })).toHaveCount(0);
    await expect(page.getByRole('button', { name: 'Отменить отметку' })).toHaveCount(0);
    await expect(
      page.getByRole('textbox', { name: 'Заметка к контакту (опционально)' }),
    ).toHaveCount(0);
  });
});
