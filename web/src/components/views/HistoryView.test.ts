// @vitest-environment jsdom
import { afterEach, expect, it, vi } from 'vitest';
import HistoryView from './HistoryView.svelte';

let component: HistoryView | undefined;
afterEach(() => {
  component?.$destroy();
  document.body.replaceChildren();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

it('renders item-level activity history columns, filters, debounced search, pagination, details modal, and sync auto-refresh', async () => {
  const occurredAt = '2026-12-05T18:30:00Z';
  const fetchMock = vi.fn().mockImplementation(async (input: string | URL | Request) => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
    const parsed = new URL(url, 'http://localhost');
    const page = Number(parsed.searchParams.get('page') || '1');
    const eventType = parsed.searchParams.get('eventType') || '';
    const target = parsed.searchParams.get('target') || '';
    const search = parsed.searchParams.get('search') || '';

    if (eventType === 'DELETED' && target === 'RADARR') {
      return new Response(
        JSON.stringify({
          page: 1,
          pageSize: 50,
          totalRecords: 1,
          records: [
            {
              id: 2,
              occurredAt,
              eventType: 'DELETED',
              triggerType: 'USER',
              anilistId: 21519,
              titleRomaji: 'Kimi no Na wa.',
              titleEnglish: 'Your Name.',
              mediaType: 'MOVIE',
              targetService: 'RADARR',
              tmdbId: 372058,
              servarrId: 11,
              reason: 'Deleted movie file in Radarr (COMPLETED, staged action)',
              details: { filesDeleted: 1, stagedActionId: 9, stagedActionType: 'DELETE_FILE' },
            },
          ],
        }),
        { headers: { 'content-type': 'application/json' } },
      );
    }

    if (search === '154587') {
      return new Response(
        JSON.stringify({
          page: 1,
          pageSize: 50,
          totalRecords: 1,
          records: [
            {
              id: 1,
              occurredAt,
              eventType: 'ADDED',
              triggerType: 'SCHEDULED',
              syncRunId: 42,
              anilistId: 154587,
              titleRomaji: 'Sousou no Frieren',
              titleEnglish: "Frieren: Beyond Journey's End",
              mediaType: 'SERIES',
              targetService: 'SONARR',
              tvdbId: 424536,
              servarrId: 33,
              reason: 'Added series to Sonarr (CURRENT)',
              details: { season: 1, qualityProfileId: 6 },
            },
          ],
        }),
        { headers: { 'content-type': 'application/json' } },
      );
    }

    return new Response(
      JSON.stringify({
        page,
        pageSize: 50,
        totalRecords: 75,
        records: [
          {
            id: page === 2 ? 50 : 1,
            occurredAt,
            eventType: 'ADDED',
            triggerType: 'SCHEDULED',
            syncRunId: 42,
            anilistId: 154587,
            titleRomaji: page === 2 ? 'Page Two Anime' : 'Sousou no Frieren',
            titleEnglish: page === 2 ? '' : "Frieren: Beyond Journey's End",
            mediaType: 'SERIES',
            targetService: 'SONARR',
            tvdbId: 424536,
            servarrId: 33,
            reason: 'Added series to Sonarr (CURRENT)',
            details: { season: 1, qualityProfileId: 6 },
          },
        ],
      }),
      { headers: { 'content-type': 'application/json' } },
    );
  });
  vi.stubGlobal('fetch', fetchMock);

  component = new HistoryView({ target: document.body, props: { completedSyncRunId: 1 } });
  await vi.waitFor(() => expect(document.querySelectorAll('tbody tr')).toHaveLength(1));

  // Verify table columns and row content.
  const headers = [...document.querySelectorAll('thead th')].map((th) => th.textContent?.trim());
  expect(headers).toEqual(['Event', 'Title', 'Target', 'Trigger', 'Date']);

  const firstRow = document.querySelector('tbody tr') as HTMLTableRowElement;
  expect(firstRow.textContent).toContain('Added');
  expect(firstRow.textContent).toContain('Sousou no Frieren');
  expect(firstRow.textContent).toContain("Frieren: Beyond Journey's End");
  expect(firstRow.textContent).toContain('Sonarr');
  expect(firstRow.textContent).toContain('Scheduled');
  expect(firstRow.textContent).toContain(new Date(occurredAt).toLocaleString());

  // Click row -> Details modal opens with AniList link, Sync Run ID, Reason, and JSON details.
  firstRow.click();
  await vi.waitFor(() => expect(document.body.textContent).toContain('Activity Details'));
  const anilistLink = document.querySelector('a[href="https://anilist.co/anime/154587"]');
  expect(anilistLink).not.toBeNull();
  expect(document.body.textContent).toContain('#42');
  expect(document.body.textContent).toContain('Added series to Sonarr (CURRENT)');
  expect(document.body.textContent).toContain('"qualityProfileId": 6');

  // Close modal.
  const closeBtn = [...document.querySelectorAll('button')].find((b) => b.textContent?.trim() === 'Close');
  closeBtn?.click();

  // Pagination Next -> page 2.
  const nextBtn = [...document.querySelectorAll('button')].find((b) => b.textContent?.includes('Next'));
  nextBtn?.click();
  await vi.waitFor(() => expect(document.body.textContent).toContain('Page Two Anime'));

  // Event + Target filters reset to page 1.
  const eventSelect = document.querySelector('#history-event-filter') as HTMLSelectElement;
  const targetSelect = document.querySelector('#history-target-filter') as HTMLSelectElement;
  eventSelect.value = 'DELETED';
  eventSelect.dispatchEvent(new Event('change'));
  targetSelect.value = 'RADARR';
  targetSelect.dispatchEvent(new Event('change'));
  await vi.waitFor(() => expect(document.body.textContent).toContain('Kimi no Na wa.'));
  expect(document.body.textContent).toContain('Deleted');

  // Reset filters, then test debounced search.
  eventSelect.value = '';
  eventSelect.dispatchEvent(new Event('change'));
  targetSelect.value = '';
  targetSelect.dispatchEvent(new Event('change'));
  const searchInput = document.querySelector('#history-search-input') as HTMLInputElement;
  searchInput.value = '154587';
  searchInput.dispatchEvent(new Event('input'));
  await vi.waitFor(() =>
    expect(fetchMock.mock.calls.some(([u]) => String(u).includes('search=154587'))).toBe(true),
  );

  // Updating completedSyncRunId triggers a reload.
  const callsBeforeSync = fetchMock.mock.calls.length;
  component.$set({ completedSyncRunId: 2 });
  await vi.waitFor(() => expect(fetchMock.mock.calls.length).toBeGreaterThan(callsBeforeSync));
});

it('supports keyboard-focusable title button and keeps page/filter state consistent on fetch failure', async () => {
  const occurredAt = '2026-12-05T18:30:00Z';
  const fetchMock = vi.fn().mockImplementation(async (input: string | URL | Request) => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
    const parsed = new URL(url, 'http://localhost');
    const page = Number(parsed.searchParams.get('page') || '1');
    const eventType = parsed.searchParams.get('eventType') || '';

    if (page === 2 || eventType === 'DELETED') {
      return new Response(JSON.stringify({ error: 'backend unavailable' }), {
        status: 500,
        headers: { 'content-type': 'application/json' },
      });
    }

    return new Response(
      JSON.stringify({
        page: 1,
        pageSize: 50,
        totalRecords: 75,
        records: [
          {
            id: 1,
            occurredAt,
            eventType: 'ADDED',
            triggerType: 'SCHEDULED',
            anilistId: 154587,
            titleRomaji: 'Sousou no Frieren',
            targetService: 'SONARR',
            reason: 'Added series to Sonarr (CURRENT)',
          },
        ],
      }),
      { headers: { 'content-type': 'application/json' } },
    );
  });
  vi.stubGlobal('fetch', fetchMock);

  component = new HistoryView({ target: document.body });
  await vi.waitFor(() => expect(document.querySelectorAll('tbody tr')).toHaveLength(1));

  // Focusable button inside the row opens Activity Details modal.
  const titleBtn = document.querySelector('tbody tr button.titleButton') as HTMLButtonElement | null;
  expect(titleBtn).not.toBeNull();
  titleBtn?.click();
  await vi.waitFor(() => expect(document.body.textContent).toContain('Activity Details'));
  const closeBtn = [...document.querySelectorAll('button')].find((b) => b.textContent?.trim() === 'Close');
  closeBtn?.click();

  // Failing page-2 navigation retains page-1 rows AND keeps footer at Page 1 of 2.
  const nextBtn = [...document.querySelectorAll('button')].find((b) => b.textContent?.includes('Next'));
  nextBtn?.click();
  await vi.waitFor(() => expect(document.body.textContent).toContain('backend unavailable'));
  expect(document.body.textContent).toContain('Page 1 of 2 (75 total)');
  expect(document.body.textContent).toContain('Sousou no Frieren');

  // Failing filter change clears stale rows from the previous filter.
  const eventSelect = document.querySelector('#history-event-filter') as HTMLSelectElement;
  eventSelect.value = 'DELETED';
  eventSelect.dispatchEvent(new Event('change'));
  await vi.waitFor(() => expect(document.querySelectorAll('tbody tr')).toHaveLength(0));
  expect(document.body.textContent).toContain('backend unavailable');
});
