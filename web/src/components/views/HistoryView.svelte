<script lang="ts">
  import { onMount, onDestroy } from 'svelte';
  import { RefreshCw, ChevronLeft, ChevronRight, ExternalLink, Search } from 'lucide-svelte';
  import PageToolbar from '../layout/PageToolbar.svelte';
  import PageToolbarButton from '../layout/PageToolbarButton.svelte';
  import Table from '../common/Table.svelte';
  import Button from '../common/Button.svelte';
  import Label from '../common/Label.svelte';
  import Modal from '../common/Modal.svelte';
  import Alert from '../common/Alert.svelte';
  import DescriptionList from '../common/DescriptionList.svelte';
  import { api } from '../../lib/api';
  import { formatActivitySummary } from '../../lib/activityDetails';
  import type { ActivityRecord } from '../../lib/types';

  export let completedSyncRunId = 0;

  const pageSize = 50;
  const eventTypeLabels: Record<string, string> = {
    ADDED: 'Added',
    MONITORED: 'Monitored',
    UNMONITORED: 'Unmonitored',
    DELETED: 'Deleted',
    STAGED_REJECTED: 'Staged Rejected',
    QUEUED_FOR_REVIEW: 'Queued for Review',
    REVIEW_RESOLVED: 'Review Resolved',
    IGNORED: 'Ignored',
    UNIGNORED: 'Unignored',
    OVERRIDE_SAVED: 'Override Saved',
    OVERRIDE_DELETED: 'Override Deleted',
  };

  const eventTypeOptions = [
    { value: '', label: 'All Events' },
    ...Object.entries(eventTypeLabels).map(([value, label]) => ({ value, label })),
  ];

  const targetLabels: Record<string, string> = {
    SONARR: 'Sonarr',
    RADARR: 'Radarr',
  };

  const targetOptions = [
    { value: '', label: 'All Targets' },
    ...Object.entries(targetLabels).map(([value, label]) => ({ value, label })),
  ];

  const triggerLabels: Record<string, string> = {
    SCHEDULED: 'Scheduled',
    MANUAL: 'Manual',
    CLI: 'CLI',
    USER: 'User',
  };

  let records: ActivityRecord[] = [];
  let page = 1;
  let totalRecords = 0;
  let eventFilter = '';
  let targetFilter = '';
  let searchQuery = '';
  let loading = false;
  let errorMsg = '';

  let selectedRecord: ActivityRecord | null = null;
  let isDetailModalOpen = false;

  let loadSeq = 0;
  let loadedFilterKey = '';
  let searchDebounceTimer: ReturnType<typeof setTimeout> | null = null;
  let seenSyncRunId = completedSyncRunId;

  $: totalPages = Math.max(1, Math.ceil(totalRecords / pageSize));
  $: if (completedSyncRunId !== seenSyncRunId) {
    seenSyncRunId = completedSyncRunId;
    loadData(page);
  }

  function clearSearchDebounce() {
    if (searchDebounceTimer) {
      clearTimeout(searchDebounceTimer);
      searchDebounceTimer = null;
    }
  }

  function eventLabel(eventType: string): string {
    return eventTypeLabels[eventType] ?? eventType;
  }

  function eventKind(eventType: string): 'success' | 'info' | 'primary' | 'warning' | 'danger' | 'default' {
    switch (eventType) {
      case 'ADDED':
      case 'REVIEW_RESOLVED':
        return 'success';
      case 'MONITORED':
      case 'UNIGNORED':
        return 'info';
      case 'OVERRIDE_SAVED':
        return 'primary';
      case 'UNMONITORED':
      case 'QUEUED_FOR_REVIEW':
      case 'OVERRIDE_DELETED':
        return 'warning';
      case 'DELETED':
        return 'danger';
      default:
        return 'default';
    }
  }

  function formatTarget(target: string): string {
    return targetLabels[target] ?? '-';
  }

  function formatTrigger(trigger: string): string {
    return triggerLabels[trigger] ?? trigger;
  }

  function openDetails(record: ActivityRecord) {
    selectedRecord = record;
    isDetailModalOpen = true;
  }

  function currentFilterKey(): string {
    return `${eventFilter}|${targetFilter}|${searchQuery.trim()}`;
  }

  function handleFilterChange() {
    loadData(1);
  }

  function handleSearchInput() {
    clearSearchDebounce();
    searchDebounceTimer = setTimeout(() => {
      loadData(1);
    }, 250);
  }

  function goToPage(nextPage: number) {
    if (nextPage < 1 || nextPage > totalPages || nextPage === page) return;
    loadData(nextPage);
  }

  async function loadData(requestedPage = page) {
    const seq = ++loadSeq;
    const filterKey = currentFilterKey();
    loading = true;
    errorMsg = '';
    try {
      const res = await api.getActivityHistory({
        page: requestedPage,
        pageSize,
        eventType: eventFilter || undefined,
        target: targetFilter || undefined,
        search: searchQuery.trim() || undefined,
      });
      if (seq !== loadSeq) return;
      const nextTotal = res.totalRecords ?? 0;
      const maxPage = Math.max(1, Math.ceil(nextTotal / pageSize));
      if (requestedPage > maxPage) {
        await loadData(maxPage);
        return;
      }
      page = requestedPage;
      totalRecords = nextTotal;
      records = res.records ?? [];
      loadedFilterKey = filterKey;
    } catch (e: any) {
      if (seq !== loadSeq) return;
      errorMsg = e.message || 'Failed to load activity history';
      if (filterKey !== loadedFilterKey) {
        page = 1;
        totalRecords = 0;
        records = [];
        loadedFilterKey = filterKey;
      }
    } finally {
      if (seq === loadSeq) {
        loading = false;
      }
    }
  }

  onMount(() => {
    loadData(1);
  });

  onDestroy(() => {
    clearSearchDebounce();
  });
</script>

<div class="viewContainer">
  <PageToolbar>
    <svelte:fragment slot="left">
      <PageToolbarButton
        label="Refresh"
        disabled={loading}
        on:click={() => loadData(page)}
      >
        <RefreshCw size={18} class={loading ? 'spinning' : ''} />
      </PageToolbarButton>
    </svelte:fragment>
    <svelte:fragment slot="right">
      <div class="toolbarFilters">
        <div class="toolbarFilter">
          <label for="history-event-filter">Event</label>
          <select
            id="history-event-filter"
            class="filterSelect"
            bind:value={eventFilter}
            on:change={handleFilterChange}
          >
            {#each eventTypeOptions as opt (opt.value)}
              <option value={opt.value}>{opt.label}</option>
            {/each}
          </select>
        </div>
        <div class="toolbarFilter">
          <label for="history-target-filter">Target</label>
          <select
            id="history-target-filter"
            class="filterSelect"
            bind:value={targetFilter}
            on:change={handleFilterChange}
          >
            {#each targetOptions as opt (opt.value)}
              <option value={opt.value}>{opt.label}</option>
            {/each}
          </select>
        </div>
        <div class="searchBox">
          <Search size={14} class="searchIcon" />
          <input
            id="history-search-input"
            type="search"
            class="searchInput"
            placeholder="Search title, reason, or ID..."
            bind:value={searchQuery}
            on:input={handleSearchInput}
          />
        </div>
      </div>
    </svelte:fragment>
  </PageToolbar>

  <div class="body">
    <div class="innerContentBody">
      {#if errorMsg}
        <Alert kind="danger">{errorMsg}</Alert>
      {/if}

      {#if records.length === 0 && !loading}
        <div class="emptyState">
          <h3>No Activity History</h3>
          <p>
            {#if eventFilter || targetFilter || searchQuery.trim()}
              No media activity matches the current filters.
            {:else}
              Media additions, monitoring changes, deletions, and triage actions will appear here.
            {/if}
          </p>
        </div>
      {:else if records.length > 0}
        <Table>
          <thead>
            <tr>
              <th>Event</th>
              <th>Title</th>
              <th>Details</th>
              <th>Target</th>
              <th>Trigger</th>
              <th>Date</th>
            </tr>
          </thead>
          <tbody>
            {#each records as item (item.id)}
              {@const summary = formatActivitySummary(item)}
              <tr class="clickableRow" on:click={() => openDetails(item)}>
                <td class="eventCell">
                  <Label kind={eventKind(item.eventType)} size="small">
                    {eventLabel(item.eventType)}
                  </Label>
                </td>
                <td class="titleCell">
                  <button
                    type="button"
                    class="titleButton"
                    on:click|stopPropagation={() => openDetails(item)}
                  >
                    <span class="titleRomaji">{item.titleRomaji || '-'}</span>
                    {#if item.titleEnglish && item.titleEnglish !== item.titleRomaji}
                      <span class="titleEnglish">{item.titleEnglish}</span>
                    {/if}
                  </button>
                </td>
                <td class="detailsCell" title={summary.full || undefined}>
                  {#if summary.inline}
                    {summary.inline}
                  {:else}
                    <span class="muted">-</span>
                  {/if}
                </td>
                <td>
                  {#if item.targetService === 'SONARR' || item.targetService === 'RADARR'}
                    <Label kind={item.targetService === 'SONARR' ? 'info' : 'primary'} size="small">
                      {formatTarget(item.targetService)}
                    </Label>
                  {:else}
                    <span class="muted">-</span>
                  {/if}
                </td>
                <td>
                  <span class="triggerBadge">{formatTrigger(item.triggerType)}</span>
                </td>
                <td class="dateCell">
                  {item.occurredAt ? new Date(item.occurredAt).toLocaleString() : '-'}
                </td>
              </tr>
            {/each}
          </tbody>
        </Table>

        <div class="paginationBar">
          <div class="paginationInfo">
            Page {page} of {totalPages} ({totalRecords} total)
          </div>
          <div class="paginationControls">
            <Button kind="default" size="small" disabled={page <= 1 || loading} on:click={() => goToPage(page - 1)}>
              <ChevronLeft size={14} /> Previous
            </Button>
            <Button kind="default" size="small" disabled={page >= totalPages || loading} on:click={() => goToPage(page + 1)}>
              Next <ChevronRight size={14} />
            </Button>
          </div>
        </div>
      {/if}
    </div>
  </div>

  <!-- Activity Details Modal -->
  <Modal
    isOpen={isDetailModalOpen}
    title="Activity Details"
    size="large"
    on:close={() => (isDetailModalOpen = false)}
  >
    <div slot="body">
      {#if selectedRecord}
        {@const selectedSummary = formatActivitySummary(selectedRecord)}
        <DescriptionList>
          <dt>Event</dt>
          <dd>
            <Label kind={eventKind(selectedRecord.eventType)} size="small">
              {eventLabel(selectedRecord.eventType)}
            </Label>
          </dd>

          {#if selectedSummary.full}
            <dt>Summary</dt>
            <dd>{selectedSummary.full}</dd>
          {/if}

          <dt>Trigger</dt>
          <dd>{formatTrigger(selectedRecord.triggerType)}</dd>

          <dt>Timestamp</dt>
          <dd>{selectedRecord.occurredAt ? new Date(selectedRecord.occurredAt).toLocaleString() : '-'}</dd>

          <dt>Title</dt>
          <dd>
            <div>{selectedRecord.titleRomaji || '-'}</div>
            {#if selectedRecord.titleEnglish && selectedRecord.titleEnglish !== selectedRecord.titleRomaji}
              <div class="modalSubtitle">{selectedRecord.titleEnglish}</div>
            {/if}
          </dd>

          {#if selectedRecord.anilistId}
            <dt>AniList ID</dt>
            <dd>
              <a
                href={`https://anilist.co/anime/${selectedRecord.anilistId}`}
                target="_blank"
                rel="noopener noreferrer"
                class="externalLink"
              >
                {selectedRecord.anilistId} <ExternalLink size={12} />
              </a>
            </dd>
          {/if}

          <dt>Target</dt>
          <dd>{formatTarget(selectedRecord.targetService)}</dd>

          {#if selectedRecord.tvdbId}
            <dt>TVDB ID</dt>
            <dd class="monoText">{selectedRecord.tvdbId}</dd>
          {/if}

          {#if selectedRecord.tmdbId}
            <dt>TMDB ID</dt>
            <dd class="monoText">{selectedRecord.tmdbId}</dd>
          {/if}

          {#if selectedRecord.servarrId}
            <dt>Servarr ID</dt>
            <dd class="monoText">{selectedRecord.servarrId}</dd>
          {/if}

          {#if selectedRecord.syncRunId}
            <dt>Sync Run</dt>
            <dd class="monoText">#{selectedRecord.syncRunId}</dd>
          {/if}

          <dt>Reason</dt>
          <dd>{selectedRecord.reason || '-'}</dd>
        </DescriptionList>

        {#if selectedRecord.details && Object.keys(selectedRecord.details).length > 0}
          <div class="detailSection">
            <h4>Details</h4>
            <pre class="notesPre">{JSON.stringify(selectedRecord.details, null, 2)}</pre>
          </div>
        {/if}
      {/if}
    </div>
    <div slot="footer">
      <Button kind="default" on:click={() => (isDetailModalOpen = false)}>Close</Button>
    </div>
  </Modal>
</div>

<style>
  .viewContainer {
    display: flex;
    flex-direction: column;
    flex: 1 1 auto;
    overflow: hidden;
  }

  .body {
    flex: 1 0 1px;
    overflow-y: auto;
  }

  .innerContentBody {
    padding: var(--pageContentBodyPadding);
  }

  .toolbarFilters {
    display: flex;
    align-items: center;
    gap: 12px;
    flex-wrap: wrap;
  }

  .toolbarFilter {
    display: flex;
    align-items: center;
    gap: 6px;
    font-size: var(--smallFontSize);
    color: var(--helpTextColor);
  }

  .filterSelect {
    background-color: var(--inputBackgroundColor);
    color: var(--textColor);
    border: 1px solid var(--inputBorderColor);
    border-radius: 4px;
    padding: 4px 8px;
    font-size: var(--smallFontSize);
  }

  .searchBox {
    position: relative;
    display: flex;
    align-items: center;
  }

  .searchBox :global(.searchIcon) {
    position: absolute;
    left: 8px;
    color: var(--helpTextColor);
    pointer-events: none;
  }

  .searchInput {
    background-color: var(--inputBackgroundColor);
    color: var(--textColor);
    border: 1px solid var(--inputBorderColor);
    border-radius: 4px;
    padding: 4px 8px 4px 28px;
    font-size: var(--smallFontSize);
    min-width: 210px;
  }

  .emptyState {
    text-align: center;
    padding: 60px 20px;
    color: var(--disabledColor);
  }

  .emptyState h3 {
    color: var(--textColor);
    font-size: 20px;
    margin-bottom: 8px;
  }

  .clickableRow {
    cursor: pointer;
  }

  .clickableRow:hover {
    background-color: rgba(255, 255, 255, 0.04);
  }

  .eventCell {
    white-space: nowrap;
  }

  .titleCell {
    min-width: 220px;
  }

  .detailsCell {
    max-width: 320px;
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
    color: var(--textColor);
    font-size: var(--smallFontSize);
  }

  .titleButton {
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    width: 100%;
    padding: 0;
    border: none;
    background: none;
    text-align: left;
    cursor: pointer;
    font: inherit;
    color: inherit;
  }

  .titleButton:focus-visible {
    outline: 2px solid var(--themeBlue);
    outline-offset: 2px;
    border-radius: 3px;
  }

  .titleRomaji {
    color: var(--white);
    font-weight: 500;
  }

  .titleEnglish,
  .modalSubtitle {
    color: var(--helpTextColor);
    font-size: var(--smallFontSize);
    margin-top: 2px;
  }

  .triggerBadge {
    color: var(--textColor);
    font-size: var(--smallFontSize);
  }

  .dateCell {
    white-space: nowrap;
    color: var(--helpTextColor);
    font-size: var(--smallFontSize);
  }

  .muted {
    color: var(--disabledColor);
  }

  .monoText {
    font-family: var(--monoSpaceFontFamily);
  }

  .externalLink {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    color: var(--themeBlue);
    text-decoration: none;
    font-family: var(--monoSpaceFontFamily);
  }

  .externalLink:hover {
    text-decoration: underline;
  }

  .paginationBar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    margin-top: 16px;
    padding-top: 12px;
    border-top: 1px solid rgba(255, 255, 255, 0.08);
  }

  .paginationInfo {
    font-size: var(--smallFontSize);
    color: var(--helpTextColor);
  }

  .paginationControls {
    display: flex;
    align-items: center;
    gap: 8px;
  }

  .detailSection {
    margin-top: 16px;
  }

  .detailSection h4 {
    margin: 0 0 8px 0;
    color: var(--white);
    font-size: var(--defaultFontSize);
  }

  .notesPre {
    background-color: var(--pageBackground);
    padding: 12px;
    border-radius: 4px;
    font-family: var(--monoSpaceFontFamily);
    font-size: var(--smallFontSize);
    color: var(--textColor);
    white-space: pre-wrap;
    word-break: break-word;
    border: 1px solid var(--borderColor);
    margin: 0;
  }
</style>
