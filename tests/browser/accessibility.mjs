import { expect } from '@playwright/test';
import AxeBuilder from '@axe-core/playwright';

// Severity is an estimate of impact. Every applicable A or AA rule counts.
export async function expectAccessible(page, selector) {
  let scan = new AxeBuilder({ page }).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa']);
  if (selector) scan = scan.include(selector);
  const { violations } = await scan.analyze();
  const failures = violations.map(({ id, nodes }) => ({
    id, nodes: nodes.map(({ target, failureSummary }) => ({ target, failureSummary })),
  }));
  expect(failures).toEqual([]);
}
