// spec: specs/norisk-v2-audit-improvements.plan.md
// seed: tests/seed.spec.ts

import { test, expect } from '../fixtures';
import type { Page } from '@playwright/test';

async function assertLandingSeoAndJsonLd(page: Page, serverUrl: string): Promise<void> {
  const canonical = page.locator('head link[rel="canonical"]');
  await expect(canonical).toHaveAttribute('href', `${serverUrl}/`);

  await expect(page.locator('head meta[name="twitter:card"]')).toHaveAttribute(
    'content',
    'summary_large_image',
  );
  await expect(page.locator('head meta[property="og:title"]')).toHaveAttribute('content', /.+/);
  await expect(page.locator('head meta[property="og:description"]')).toHaveAttribute(
    'content',
    /.+/,
  );
  await expect(page.locator('head meta[property="og:url"]')).toHaveAttribute('content', /.+/);

  const jsonLdScripts = page.locator('script[type="application/ld+json"]');
  await expect(jsonLdScripts).toHaveCount(1);

  const rawJsonLd = await jsonLdScripts.first().textContent();
  expect(rawJsonLd).toBeTruthy();

  const parsed = JSON.parse(rawJsonLd!) as {
    '@graph'?: Array<{ '@type'?: string | string[] }>;
  };
  expect(Array.isArray(parsed['@graph'])).toBe(true);

  const types = new Set<string>();
  for (const node of parsed['@graph'] ?? []) {
    if (typeof node['@type'] === 'string') {
      types.add(node['@type']);
    } else if (Array.isArray(node['@type'])) {
      for (const t of node['@type']) {
        types.add(t);
      }
    }
  }

  for (const requiredType of ['Organization', 'WebSite', 'SoftwareApplication', 'FAQPage']) {
    expect(types.has(requiredType), `JSON-LD @graph must contain @type=${requiredType}`).toBe(true);
  }
}

test.describe('Публичный лендинг, SEO & GEO и CSP-гигиена', () => {
  test.describe('Режим public_demo с NORISK_TRUSTED_ORIGINS', () => {
    test.use({ noriskMode: 'public_demo', noriskTrustServerOrigin: true });

    test('public-landing-seo-jsonld-and-csp-hygiene', async ({
      page,
      serverUrl,
      runtimeMonitor,
    }) => {
      // 1. Открыть корневой URL / (неавторизованный пользователь).
      const rootRes = await page.goto('/');
      expect(rootRes?.status()).toBe(200);
      expect(new URL(page.url()).pathname).toBe('/');
      await assertLandingSeoAndJsonLd(page, serverUrl);

      // 2. Открыть /landing -> canonical всё равно указывает на корень /.
      const landingRes = await page.goto('/landing');
      expect(landingRes?.status()).toBe(200);
      expect(new URL(page.url()).pathname).toBe('/landing');
      await assertLandingSeoAndJsonLd(page, serverUrl);

      // 3. Строго 0 ошибок консоли, 0 pageerror и 0 нарушений CSP.
      expect(runtimeMonitor.pageErrors).toEqual([]);
      expect(runtimeMonitor.consoleErrors).toEqual([]);
      expect(runtimeMonitor.cspViolations).toEqual([]);
    });

    test('landing-comparison-table-responsive-1440-and-390', async ({
      page,
      runtimeMonitor,
    }) => {
      // 1. Desktop 1440x900.
      await page.setViewportSize({ width: 1440, height: 900 });
      const res = await page.goto('/');
      expect(res?.status()).toBe(200);

      const comparisonSection = page.locator('#comparison');
      await comparisonSection.scrollIntoViewIfNeeded();
      await expect(comparisonSection).toBeVisible();
      await expect(
        comparisonSection.getByRole('heading', {
          name: /NoRisk и встроенный BI BILLmanager 6/,
        }),
      ).toBeVisible();
      await expect(comparisonSection.getByTestId('billmanager-comparison')).toBeVisible();

      const desktopMetrics = await page.evaluate(() => ({
        scrollWidth: document.documentElement.scrollWidth,
        innerWidth: window.innerWidth,
      }));
      expect(desktopMetrics.scrollWidth).toBeLessThanOrEqual(desktopMetrics.innerWidth);

      // 2. Mobile 390x844.
      await page.setViewportSize({ width: 390, height: 844 });
      await comparisonSection.scrollIntoViewIfNeeded();
      await expect(comparisonSection).toBeVisible();
      await expect(comparisonSection.getByTestId('billmanager-comparison')).toBeVisible();

      const mobileMetrics = await page.evaluate(() => ({
        scrollWidth: document.documentElement.scrollWidth,
        innerWidth: window.innerWidth,
      }));
      expect(mobileMetrics.scrollWidth).toBeLessThanOrEqual(mobileMetrics.innerWidth);

      expect(runtimeMonitor.consoleErrors).toEqual([]);
      expect(runtimeMonitor.cspViolations).toEqual([]);
    });

    test('seo-geo-endpoints-llms-sitemap-and-noindex', async ({ page, serverUrl }) => {
      // 1. GET /llms.txt -> 200 OK, text/plain; charset=utf-8, без GitHub.
      const llmsRes = await page.request.get('/llms.txt');
      expect(llmsRes.status()).toBe(200);
      expect(llmsRes.headers()['content-type']).toContain('text/plain; charset=utf-8');
      const llmsBody = await llmsRes.text();
      expect(llmsBody.trim().length).toBeGreaterThan(50);
      expect(llmsBody).toContain('NoRisk');
      expect(llmsBody).toContain('BILLmanager');
      expect(llmsBody.toLowerCase()).not.toContain('github');

      // 2. GET /sitemap.xml -> 200 OK, application/xml, содержит корень и не содержит /landing.
      const sitemapRes = await page.request.get('/sitemap.xml');
      expect(sitemapRes.status()).toBe(200);
      expect(sitemapRes.headers()['content-type']).toContain('application/xml');
      const sitemapBody = await sitemapRes.text();
      expect(sitemapBody).toContain('<urlset');
      expect(sitemapBody).toContain(`<loc>${serverUrl}/</loc>`);
      expect(sitemapBody).toContain(`<loc>${serverUrl}/privacy</loc>`);
      expect(sitemapBody).toContain(`<loc>${serverUrl}/terms</loc>`);
      expect(sitemapBody).toContain(`<loc>${serverUrl}/contacts-requisites</loc>`);
      expect(sitemapBody).not.toContain('/landing');

      // 3. GET /login в public_demo режиме -> X-Robots-Tag: noindex, nofollow.
      const loginRes = await page.request.get('/login');
      expect(loginRes.status()).toBe(200);
      expect(loginRes.headers()['x-robots-tag']).toContain('noindex, nofollow');
    });
  });

  test('login-noindex-header-in-standard-mode', async ({ page }) => {
    const loginRes = await page.request.get('/login');
    expect(loginRes.status()).toBe(200);
    expect(loginRes.headers()['x-robots-tag']).toContain('noindex, nofollow');
  });
});
