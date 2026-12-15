import { test, expect } from './fixtures';

test('seed environment renders login page', async ({ page }) => {
  await page.goto('/login');
  await expect(page.getByRole('heading', { name: 'Вход в рабочую панель' })).toBeVisible();
});
