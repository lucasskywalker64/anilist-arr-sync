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
  expect(headers).toEqual(['Event', 'Title', 'Details', 'Target', 'Trigger', 'Date']);

  const firstRow = document.querySelector('tbody tr') as HTMLTableRowElement;
  expect(firstRow.textContent).toContain('Added');
  expect(firstRow.textContent).toContain('Sousou no Frieren');
  expect(firstRow.textContent).toContain("Frieren: Beyond Journey's End");
  expect(firstRow.textContent).toContain('Series · Season 1');
  expect(firstRow.textContent).toContain('Sonarr');
  expect(firstRow.textContent).toContain('Scheduled');
  expect(firstRow.textContent).toContain(new Date(occurredAt).toLocaleString());

  // Click row -> Details modal opens with Summary, AniList link, Sync Run ID, Reason, and JSON details.
  firstRow.click();
  await vi.waitFor(() => expect(document.body.textContent).toContain('Activity Details'));
  const modalTerms = [...document.querySelectorAll('dl dt')].map((dt) => dt.textContent?.trim());
  expect(modalTerms).toContain('Summary');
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

it('renders concise Details summaries across all event types, Season 0, range collapsing, and untruncated modal Summary', async () => {
  const occurredAt = '2026-12-05T18:30:00Z';
  const rows = [
    {
      id: 1,
      occurredAt,
      eventType: 'DELETED',
      triggerType: 'SCHEDULED',
      titleRomaji: 'Single Ep Delete',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Deleted 1 watched episode file in season 1',
      details: { season: 1, episodes: [5], filesDeleted: 1, rule: 'DELETE_WATCHED', anilistStatus: 'CURRENT' },
      wantCell: 'Episode file · S01E05 (watched)',
    },
    {
      id: 2,
      occurredAt,
      eventType: 'DELETED',
      triggerType: 'SCHEDULED',
      titleRomaji: 'Multi-Ep Single File',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Deleted 1 watched episode file in season 1',
      details: { season: 1, episodes: [1, 2], filesDeleted: 1, rule: 'DELETE_WATCHED' },
      wantCell: 'Episode file · S01E01-E02 (watched)',
    },
    {
      id: 3,
      occurredAt,
      eventType: 'DELETED',
      triggerType: 'SCHEDULED',
      titleRomaji: 'Completed Season Delete',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Deleted 12 episode file(s) in season 1',
      details: { season: 1, episodes: [1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12], filesDeleted: 12, rule: 'DELETE_COMPLETED' },
      wantCell: 'Episode files · S01E01-E12 (completed)',
    },
    {
      id: 4,
      occurredAt,
      eventType: 'DELETED',
      triggerType: 'SCHEDULED',
      titleRomaji: 'Specials Delete',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Deleted 2 episode file(s) in season 0',
      details: { season: 0, episodes: [1, 2], filesDeleted: 2, rule: 'DELETE_DROPPED' },
      wantCell: 'Episode files · S00E01-E02 (dropped)',
    },
    {
      id: 5,
      occurredAt,
      eventType: 'DELETED',
      triggerType: 'SCHEDULED',
      titleRomaji: 'Long Running Episode',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Deleted 1 watched episode file in season 21',
      details: { season: 21, episodes: [1105], filesDeleted: 1, rule: 'DELETE_WATCHED' },
      wantCell: 'Episode file · S21E1105 (watched)',
    },
    {
      id: 6,
      occurredAt,
      eventType: 'DELETED',
      triggerType: 'SCHEDULED',
      titleRomaji: 'Legacy Missing Episodes',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Deleted 3 episode file(s) in season 1',
      details: { season: 1, filesDeleted: 3, anilistStatus: 'COMPLETED' },
      wantCell: '3 episode files · Season 1 (completed)',
    },
    {
      id: 7,
      occurredAt,
      eventType: 'DELETED',
      triggerType: 'SCHEDULED',
      titleRomaji: 'Legacy Missing Count Specials',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Deleted episode files',
      details: { season: 0 },
      wantCell: 'Episode files · Specials',
    },
    {
      id: 8,
      occurredAt,
      eventType: 'DELETED',
      triggerType: 'USER',
      titleRomaji: 'Radarr Completed Movie',
      mediaType: 'MOVIE',
      targetService: 'RADARR',
      reason: 'Deleted movie file in Radarr (COMPLETED)',
      details: { filesDeleted: 1, rule: 'DELETE_COMPLETED' },
      wantCell: 'Movie file (completed)',
    },
    {
      id: 9,
      occurredAt,
      eventType: 'DELETED',
      triggerType: 'USER',
      titleRomaji: 'Radarr Legacy Movie',
      mediaType: 'MOVIE',
      targetService: 'RADARR',
      reason: 'Deleted movie file in Radarr (COMPLETED, staged action)',
      details: { filesDeleted: 1, stagedActionId: 9, stagedActionType: 'DELETE_FILE' },
      wantCell: 'Movie file',
    },
    {
      id: 10,
      occurredAt,
      eventType: 'UNMONITORED',
      triggerType: 'SCHEDULED',
      titleRomaji: 'Unmonitor Watched Eps',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Unmonitored 3 watched episode(s) in season 1',
      details: { season: 1, episodes: [1, 2, 3], rule: 'UNMONITOR_WATCHED' },
      wantCell: 'S01E01-E03 (watched)',
    },
    {
      id: 11,
      occurredAt,
      eventType: 'UNMONITORED',
      triggerType: 'SCHEDULED',
      titleRomaji: 'Unmonitor Specials Dropped',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Unmonitored season 0 in Sonarr (DROPPED)',
      details: { season: 0, rule: 'UNMONITOR_DROPPED' },
      wantCell: 'Specials (dropped)',
    },
    {
      id: 12,
      occurredAt,
      eventType: 'UNMONITORED',
      triggerType: 'SCHEDULED',
      titleRomaji: 'Unmonitor Radarr Movie',
      mediaType: 'MOVIE',
      targetService: 'RADARR',
      reason: 'Unmonitored movie in Radarr (DROPPED)',
      details: { anilistStatus: 'DROPPED' },
      wantCell: 'Movie (dropped)',
    },
    {
      id: 13,
      occurredAt,
      eventType: 'MONITORED',
      triggerType: 'SCHEDULED',
      titleRomaji: 'Fragmented Monitor',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Monitored 7 episode(s) in season 1 (CURRENT)',
      details: { season: 1, episodes: [11, 5, 1, 3, 7, 8, 10, 5], anilistStatus: 'CURRENT' },
      wantCell: 'S01E01, E03, E05, +4 more',
      wantTitle: 'S01E01, E03, E05, E07-E08, E10-E11',
    },
    {
      id: 14,
      occurredAt,
      eventType: 'MONITORED',
      triggerType: 'SCHEDULED',
      titleRomaji: 'Monitor Specials',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Monitored season 0 in Sonarr',
      details: { season: 0, anilistStatus: 'PLANNING' },
      wantCell: 'Specials',
    },
    {
      id: 15,
      occurredAt,
      eventType: 'ADDED',
      triggerType: 'SCHEDULED',
      titleRomaji: 'Added Specials',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Added series to Sonarr (PLANNING)',
      details: { season: 0, anilistStatus: 'PLANNING' },
      wantCell: 'Series · Specials',
    },
    {
      id: 16,
      occurredAt,
      eventType: 'ADDED',
      triggerType: 'SCHEDULED',
      titleRomaji: 'Added Movie',
      mediaType: 'MOVIE',
      targetService: 'RADARR',
      reason: 'Added movie to Radarr (CURRENT)',
      details: { anilistStatus: 'CURRENT', qualityProfileId: 4 },
      wantCell: 'Movie',
    },
    {
      id: 17,
      occurredAt,
      eventType: 'ADDED',
      triggerType: 'SCHEDULED',
      titleRomaji: 'Added Legacy Series',
      targetService: 'SONARR',
      reason: 'Added series to Sonarr',
      wantCell: 'Series',
    },
    {
      id: 18,
      occurredAt,
      eventType: 'STAGED_REJECTED',
      triggerType: 'USER',
      titleRomaji: 'Rejected Delete Ep',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Rejected staged delete episode file action',
      details: { stagedActionId: 1, stagedActionType: 'DELETE_EPISODE_FILE', season: 1, episodes: [5], rule: 'DELETE_WATCHED' },
      wantCell: 'Delete episode file · S01E05 (watched)',
    },
    {
      id: 19,
      occurredAt,
      eventType: 'STAGED_REJECTED',
      triggerType: 'USER',
      titleRomaji: 'Rejected Delete Specials',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Rejected staged delete file action',
      details: { stagedActionId: 2, stagedActionType: 'DELETE_FILE', season: 0, episodes: [1, 2], rule: 'DELETE_DROPPED' },
      wantCell: 'Delete episode files · S00E01-E02 (dropped)',
    },
    {
      id: 20,
      occurredAt,
      eventType: 'STAGED_REJECTED',
      triggerType: 'USER',
      titleRomaji: 'Rejected Delete Movie',
      mediaType: 'MOVIE',
      targetService: 'RADARR',
      reason: 'Rejected staged delete file action',
      details: { stagedActionId: 3, stagedActionType: 'DELETE_FILE', rule: 'DELETE_COMPLETED' },
      wantCell: 'Delete movie file (completed)',
    },
    {
      id: 21,
      occurredAt,
      eventType: 'STAGED_REJECTED',
      triggerType: 'USER',
      titleRomaji: 'Rejected Split Cour Monitor',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Rejected staged monitor season action',
      details: { stagedActionId: 4, stagedActionType: 'MONITOR_SEASON', season: 1, episodes: [13, 14] },
      wantCell: 'Monitor episodes · S01E13-E14',
    },
    {
      id: 22,
      occurredAt,
      eventType: 'STAGED_REJECTED',
      triggerType: 'USER',
      titleRomaji: 'Rejected Unmonitor Season',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Rejected staged unmonitor season action',
      details: { stagedActionId: 5, stagedActionType: 'UNMONITOR_SEASON', season: 2, rule: 'UNMONITOR_COMPLETED' },
      wantCell: 'Unmonitor season · Season 2 (completed)',
    },
    {
      id: 23,
      occurredAt,
      eventType: 'STAGED_REJECTED',
      triggerType: 'USER',
      titleRomaji: 'Rejected Add Movie',
      mediaType: 'MOVIE',
      targetService: 'RADARR',
      reason: 'Rejected staged add movie action',
      details: { stagedActionId: 6, stagedActionType: 'ADD_MOVIE' },
      wantCell: 'Add movie',
    },
    {
      id: 24,
      occurredAt,
      eventType: 'QUEUED_FOR_REVIEW',
      triggerType: 'SCHEDULED',
      titleRomaji: 'Missing Override Eps',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Queued for review (MISSING_OVERRIDE_EPISODES)',
      details: { queueReason: 'MISSING_OVERRIDE_EPISODES', season: 1, episodes: [13, 14] },
      wantCell: 'Missing override episodes · S01E13-E14',
    },
    {
      id: 25,
      occurredAt,
      eventType: 'QUEUED_FOR_REVIEW',
      triggerType: 'SCHEDULED',
      titleRomaji: 'Special Needs Mapping',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Queued for review (SPECIAL_WITHOUT_MAPPING)',
      details: { queueReason: 'SPECIAL_WITHOUT_MAPPING' },
      wantCell: 'Special without mapping',
    },
    {
      id: 26,
      occurredAt,
      eventType: 'REVIEW_RESOLVED',
      triggerType: 'USER',
      titleRomaji: 'Resolved Mixed Specials',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Resolved review item #10 (SERIES)',
      details: { seasons: '0,1', titleOverride: 'Hidden In Cell' },
      wantCell: 'Specials, Season 1',
    },
    {
      id: 27,
      occurredAt,
      eventType: 'REVIEW_RESOLVED',
      triggerType: 'USER',
      titleRomaji: 'Resolved Multi Season',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Resolved review item #11 (SERIES)',
      details: { seasons: '1,2' },
      wantCell: 'Seasons 1, 2',
    },
    {
      id: 28,
      occurredAt,
      eventType: 'OVERRIDE_SAVED',
      triggerType: 'USER',
      titleRomaji: 'Updated Specials Override',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Updated mapping override (SERIES)',
      details: { mediaType: 'SERIES', updated: true, seasons: '0', episodes: [1, 2], titleOverride: 'Alt Title' },
      wantCell: 'Updated · S00E01-E02',
    },
    {
      id: 29,
      occurredAt,
      eventType: 'OVERRIDE_SAVED',
      triggerType: 'USER',
      titleRomaji: 'Created Movie Override',
      mediaType: 'MOVIE',
      targetService: 'RADARR',
      reason: 'Created mapping override (MOVIE)',
      details: { mediaType: 'MOVIE', updated: false },
      wantCell: 'Created · Movie',
    },
    {
      id: 30,
      occurredAt,
      eventType: 'OVERRIDE_DELETED',
      triggerType: 'USER',
      titleRomaji: 'Deleted Override',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Deleted mapping override (SERIES)',
      details: { mediaType: 'SERIES', seasons: '2' },
      wantCell: 'Season 2',
    },
    {
      id: 31,
      occurredAt,
      eventType: 'IGNORED',
      triggerType: 'USER',
      titleRomaji: 'Ignored Recap',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Recap special not needed',
      details: { ignoreReason: 'Recap special not needed' },
      wantCell: 'Recap special not needed',
    },
    {
      id: 32,
      occurredAt,
      eventType: 'UNIGNORED',
      triggerType: 'USER',
      titleRomaji: 'Unignored Show',
      mediaType: 'SERIES',
      targetService: 'NONE',
      reason: 'Removed from blocklist',
      details: { ignoreReason: 'Old reason should stay modal only' },
      wantCell: 'Removed from blocklist',
    },
    {
      id: 33,
      occurredAt,
      eventType: 'DELETED',
      triggerType: 'SCHEDULED',
      titleRomaji: 'Delete Plural Fallback Single',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Deleted episode file',
      details: { season: 1, episodes: [5], rule: 'DELETE_WATCHED' },
      wantCell: 'Episode file · S01E05 (watched)',
    },
    {
      id: 34,
      occurredAt,
      eventType: 'DELETED',
      triggerType: 'SCHEDULED',
      titleRomaji: 'Delete Plural Fallback Multi',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Deleted episode files',
      details: { season: 1, episodes: [5, 6], rule: 'DELETE_WATCHED' },
      wantCell: 'Episode files · S01E05-E06 (watched)',
    },
    {
      id: 35,
      occurredAt,
      eventType: 'DELETED',
      triggerType: 'SCHEDULED',
      titleRomaji: 'Delete Missing Episodes Singular',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Deleted 1 episode file in season 1',
      details: { season: 1, filesDeleted: 1, rule: 'DELETE_COMPLETED' },
      wantCell: '1 episode file · Season 1 (completed)',
    },
    {
      id: 36,
      occurredAt,
      eventType: 'IGNORED',
      triggerType: 'USER',
      titleRomaji: 'Ignored Reason Fallback',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Ignored from review queue',
      details: {},
      wantCell: 'Ignored from review queue',
    },
    {
      id: 37,
      occurredAt,
      eventType: 'OVERRIDE_DELETED',
      triggerType: 'USER',
      titleRomaji: 'Override Details MediaType Fallback',
      targetService: 'NONE',
      reason: 'Deleted mapping override (MOVIE)',
      details: { mediaType: 'MOVIE' },
      wantCell: 'Movie',
    },
    {
      id: 38,
      occurredAt,
      eventType: 'STAGED_REJECTED',
      triggerType: 'USER',
      titleRomaji: 'Rejected Add Series',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Rejected staged add series action',
      details: { stagedActionId: 7, stagedActionType: 'ADD_SERIES', season: 1 },
      wantCell: 'Add series · Season 1',
    },
    {
      id: 39,
      occurredAt,
      eventType: 'STAGED_REJECTED',
      triggerType: 'USER',
      titleRomaji: 'Rejected Unmonitor Single Ep',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Rejected staged unmonitor episode action',
      details: { stagedActionId: 8, stagedActionType: 'UNMONITOR_EPISODE', season: 1, episodes: [4], rule: 'UNMONITOR_WATCHED' },
      wantCell: 'Unmonitor episode · S01E04 (watched)',
    },
    {
      id: 40,
      occurredAt,
      eventType: 'STAGED_REJECTED',
      triggerType: 'USER',
      titleRomaji: 'Rejected Unmonitor Movie',
      mediaType: 'MOVIE',
      targetService: 'RADARR',
      reason: 'Rejected staged unmonitor movie action',
      details: { stagedActionId: 9, stagedActionType: 'UNMONITOR_MOVIE', rule: 'UNMONITOR_DROPPED' },
      wantCell: 'Unmonitor movie (dropped)',
    },
    {
      id: 41,
      occurredAt,
      eventType: 'STAGED_REJECTED',
      triggerType: 'USER',
      titleRomaji: 'Rejected Unmonitor Split Cour',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Rejected staged unmonitor season action',
      details: { stagedActionId: 10, stagedActionType: 'UNMONITOR_SEASON', season: 1, episodes: [13, 14], rule: 'UNMONITOR_COMPLETED' },
      wantCell: 'Unmonitor episodes · S01E13-E14 (completed)',
    },
    {
      id: 42,
      occurredAt,
      eventType: 'STAGED_REJECTED',
      triggerType: 'USER',
      titleRomaji: 'Rejected Monitor Whole Season',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Rejected staged monitor season action',
      details: { stagedActionId: 11, stagedActionType: 'MONITOR_SEASON', season: 2 },
      wantCell: 'Monitor season · Season 2',
    },
    {
      id: 43,
      occurredAt,
      eventType: 'MONITORED',
      triggerType: 'SCHEDULED',
      titleRomaji: 'Empty Summary Row',
      targetService: 'NONE',
      reason: '',
      details: {},
      wantCell: '-',
      wantTitle: null,
    },
    {
      id: 44,
      occurredAt,
      eventType: 'OVERRIDE_SAVED',
      triggerType: 'USER',
      titleRomaji: 'Mixed Unreadable Seasons Token',
      mediaType: 'SERIES',
      targetService: 'SONARR',
      reason: 'Created mapping override (SERIES)',
      details: { mediaType: 'SERIES', updated: false, seasons: '+1,2' },
      wantCell: 'Created · Seasons +1,2',
    },
  ];

  const fetchMock = vi.fn().mockResolvedValue(
    new Response(
      JSON.stringify({
        page: 1,
        pageSize: 50,
        totalRecords: rows.length,
        records: rows.map(({ wantCell: _wc, wantTitle: _wt, ...rec }) => rec),
      }),
      { headers: { 'content-type': 'application/json' } },
    ),
  );
  vi.stubGlobal('fetch', fetchMock);

  component = new HistoryView({ target: document.body });
  await vi.waitFor(() => expect(document.querySelectorAll('tbody tr')).toHaveLength(rows.length));

  const trs = [...document.querySelectorAll('tbody tr')] as HTMLTableRowElement[];
  rows.forEach((row, idx) => {
    const detailsCell = trs[idx].querySelector('td.detailsCell') as HTMLTableCellElement | null;
    expect(detailsCell, `row ${row.id} (${row.titleRomaji}) missing td.detailsCell`).not.toBeNull();
    expect(detailsCell?.textContent?.trim(), `row ${row.id} (${row.titleRomaji})`).toBe(row.wantCell);
    const expectedTitle = row.wantTitle === undefined ? row.wantCell : row.wantTitle;
    expect(detailsCell?.getAttribute('title'), `row ${row.id} tooltip`).toBe(expectedTitle);
  });

  // Click fragmented row (#13) -> modal Summary displays full untruncated episode list.
  const fragmentedRowIndex = rows.findIndex((r) => r.id === 13);
  trs[fragmentedRowIndex].click();
  await vi.waitFor(() => expect(document.body.textContent).toContain('Activity Details'));

  const dts = [...document.querySelectorAll('dl dt')];
  const summaryDt = dts.find((dt) => dt.textContent?.trim() === 'Summary');
  expect(summaryDt).toBeDefined();
  expect(summaryDt?.nextElementSibling?.textContent?.trim()).toBe('S01E01, E03, E05, E07-E08, E10-E11');

  // Close modal, open empty-summary row (#43) -> modal omits Summary row.
  const closeBtn = [...document.querySelectorAll('button')].find((b) => b.textContent?.trim() === 'Close');
  closeBtn?.click();
  const emptyRowIndex = rows.findIndex((r) => r.id === 43);
  trs[emptyRowIndex].click();
  await vi.waitFor(() => expect(document.body.textContent).toContain('Empty Summary Row'));
  const emptyModalTerms = [...document.querySelectorAll('dl dt')].map((dt) => dt.textContent?.trim());
  expect(emptyModalTerms).not.toContain('Summary');
});
