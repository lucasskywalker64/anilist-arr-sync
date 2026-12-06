// @vitest-environment jsdom
import { afterEach, expect, it, vi } from 'vitest';
import SystemView from './SystemView.svelte';

let component: SystemView | undefined;
afterEach(() => {
  component?.$destroy();
  document.body.replaceChildren();
  vi.unstubAllGlobals();
});

it('displays API backup byte counts with IEC units and creation dates in the user locale', async () => {
  const cases = [
    [0, '0 B'],
    [1023, '1023 B'],
    [1024, '1 KiB'],
    [467968, '457 KiB'],
    [1048576, '1 MiB'],
    [1073741824, '1 GiB'],
    [1264, '1.23 KiB'],
    [11264, '11 KiB'],
    [1229, '1.2 KiB'],
  ] as const;
  const createdAt = '2026-11-10T14:30:00Z';
  const backups = cases.map(([size_bytes], index) => ({
    filename: `backup-${index}.zip`, size_bytes, created_at: createdAt,
  }));
  vi.stubGlobal('fetch', vi.fn().mockImplementation(async () => new Response(JSON.stringify(backups), {
    headers: { 'content-type': 'application/json' },
  })));

  component = new SystemView({ target: document.body, props: { subTab: 'backup' } });
  await vi.waitFor(() => expect(document.querySelectorAll('tbody tr')).toHaveLength(cases.length));

  const rows = [...document.querySelectorAll('tbody tr')];
  for (const [index, [, expectedSize]] of cases.entries()) {
    const cells = rows[index].querySelectorAll('td');
    expect(cells[0].textContent).toBe(backups[index].filename);
    expect(cells[1].textContent).toBe(expectedSize);
    expect(cells[2].textContent).toBe(new Date(createdAt).toLocaleString());
  }
});

it('explains update ownership for Docker and hides installation', async () => {
  vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(JSON.stringify({
    currentVersion: 'v1.0.0', latestVersion: 'v1.1.0', updateAvailable: true,
    canUpdate: false, updateOwner: 'Docker', reason: 'Updates are managed by container image replacement.',
  }), { headers: { 'content-type': 'application/json' } })));
  component = new SystemView({ target: document.body, props: { subTab: 'updates' } });
  await vi.waitFor(() => expect(document.body.textContent).toContain('Updates are managed by container image replacement.'));
  expect(document.body.textContent).not.toContain('Install Latest Update');
});

it('renders Events with Level, Time, Component, Message columns, filter, details modal, and clear confirmation', async () => {
  const eventTime = '2026-12-05T17:00:00Z';
  let cleared = false;
  const fetchMock = vi.fn().mockImplementation(async (input: string | URL | Request, init?: RequestInit) => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
    if (init?.method === 'DELETE' && url.includes('/api/v1/logs/events')) {
      cleared = true;
      return new Response(JSON.stringify({ status: 'cleared' }), {
        headers: { 'content-type': 'application/json' },
      });
    }
    if (url.includes('/api/v1/logs/events')) {
      const records = cleared
        ? []
        : [
            {
              id: 7,
              time: eventTime,
              level: 'Error',
              component: 'orchestrator',
              message: 'sync failed',
              error: 'dial tcp timeout',
              fields: { syncId: 42, trigger: 'MANUAL_WEB' },
            },
          ];
      return new Response(
        JSON.stringify({
          page: 1,
          pageSize: 50,
          totalRecords: records.length,
          records,
        }),
        { headers: { 'content-type': 'application/json' } },
      );
    }
    return new Response('{}', { headers: { 'content-type': 'application/json' } });
  });
  vi.stubGlobal('fetch', fetchMock);

  component = new SystemView({ target: document.body, props: { subTab: 'events' } });
  await vi.waitFor(() => expect(document.querySelectorAll('tbody tr')).toHaveLength(1));

  // Verify exact column order: Level, Time, Component, Message, Details
  const headers = [...document.querySelectorAll('thead th')].map((th) => th.textContent?.trim());
  expect(headers).toEqual(['Level', 'Time', 'Component', 'Message', 'Details']);

  const cells = document.querySelectorAll('tbody tr td');
  expect(cells[1].textContent?.trim()).toBe(new Date(eventTime).toLocaleString());
  expect(cells[2].textContent?.trim()).toBe('orchestrator');
  expect(cells[3].textContent?.trim()).toBe('sync failed');

  // Open detail modal on row click
  (document.querySelector('tbody tr') as HTMLElement).click();
  await vi.waitFor(() => expect(document.body.textContent).toContain('dial tcp timeout'));
  expect(document.body.textContent).toContain('"syncId": 42');

  // Level filter triggers query with level param
  const select = document.querySelector<HTMLSelectElement>('#events-level-filter')!;
  select.value = 'error';
  select.dispatchEvent(new Event('change', { bubbles: true }));
  await vi.waitFor(() =>
    expect(fetchMock).toHaveBeenCalledWith(expect.stringContaining('level=error'), expect.any(Object)),
  );

  // Clear button opens confirmation modal and sends DELETE
  const clearBtn = [...document.querySelectorAll('button')].find((b) => b.textContent?.includes('Clear'))!;
  clearBtn.click();
  await vi.waitFor(() => expect(document.body.textContent).toContain('Clear Events'));
  const confirmClearBtn = [...document.querySelectorAll('button')].find((b) => b.textContent?.trim() === 'Clear Events')!;
  confirmClearBtn.click();
  await vi.waitFor(() => expect(document.body.textContent).toContain('No Events'));
});

it('renders Log Files with direct inline links and formatted sizes', async () => {
  const modified = '2026-12-05T17:15:00Z';
  vi.stubGlobal(
    'fetch',
    vi.fn().mockResolvedValue(
      new Response(
        JSON.stringify([
          {
            filename: 'anilist-arr-sync.log',
            sizeBytes: 2048,
            lastModified: modified,
            url: '/arr/logfile/anilist-arr-sync.log',
          },
        ]),
        { headers: { 'content-type': 'application/json' } },
      ),
    ),
  );

  component = new SystemView({ target: document.body, props: { subTab: 'logs' } });
  await vi.waitFor(() => expect(document.querySelectorAll('tbody tr')).toHaveLength(1));

  const row = document.querySelector('tbody tr')!;
  const link = row.querySelector<HTMLAnchorElement>('a.logFileLink')!;
  expect(link.textContent?.trim()).toBe('anilist-arr-sync.log');
  expect(link.getAttribute('href')).toBe('/arr/logfile/anilist-arr-sync.log');
  expect(link.getAttribute('target')).toBe('_blank');
  expect(row.querySelectorAll('td')[1].textContent?.trim()).toBe('2 KiB');
  expect(row.querySelectorAll('td')[2].textContent?.trim()).toBe(new Date(modified).toLocaleString());
});

it('recovers to the last valid Events page when retention shrinks total records and preserves page on fetch failure', async () => {
  const t0 = '2026-12-05T17:00:00Z';
  let total = 75;
  let failNextPage2 = true;
  const fetchMock = vi.fn().mockImplementation(async (input: string | URL | Request) => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
    const parsed = new URL(url, 'http://localhost');
    const page = Number(parsed.searchParams.get('page') || '1');
    if (page === 2 && failNextPage2) {
      failNextPage2 = false;
      return new Response(JSON.stringify({ error: 'temporary db error' }), {
        status: 500,
        headers: { 'content-type': 'application/json' },
      });
    }
    const maxPage = Math.max(1, Math.ceil(total / 50));
    const records =
      page <= maxPage
        ? [{ id: page, time: t0, level: 'Info', component: 'runtime', message: `page-${page}-row` }]
        : [];
    return new Response(JSON.stringify({ page, pageSize: 50, totalRecords: total, records }), {
      headers: { 'content-type': 'application/json' },
    });
  });
  vi.stubGlobal('fetch', fetchMock);

  component = new SystemView({ target: document.body, props: { subTab: 'events' } });
  await vi.waitFor(() => expect(document.body.textContent).toContain('page-1-row'));

  // Clicking Next when page 2 fails must keep displayed page at 1 so retrying Next requests page 2 (not 3).
  const nextBtn = () => [...document.querySelectorAll('button')].find((b) => b.textContent?.includes('Next'))!;
  nextBtn().click();
  await vi.waitFor(() => expect(document.body.textContent).toContain('temporary db error'));
  expect(document.body.textContent).toContain('Page 1 of 2');
  expect(document.body.textContent).toContain('page-1-row');

  nextBtn().click();
  await vi.waitFor(() => expect(document.body.textContent).toContain('page-2-row'));
  expect(document.body.textContent).toContain('Page 2 of 2');

  // Shrink total records below 1 page and click Refresh -> must automatically recover to page 1.
  total = 10;
  const refreshBtn = [...document.querySelectorAll('button')].find((b) => b.textContent?.includes('Refresh'))!;
  refreshBtn.click();
  await vi.waitFor(() => expect(document.body.textContent).toContain('page-1-row'));
  expect(document.body.textContent).toContain('Page 1 of 1 (10 total)');
});
