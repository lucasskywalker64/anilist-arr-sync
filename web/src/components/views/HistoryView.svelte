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
  import type { ActivityRecord } from '../../lib/types';

  export let completedSyncRunId = 0;

  const pageSize = 50;
  const eventTypeOptions = [
    { value: '', label: 'All Events' },
    { value: 'ADDED', label: 'Added' },
    { value: 'MONITORED', label: 'Monitored' },
    { value: 'UNMONITORED', label: 'Unmonitored' },
    { value: 'DELETED', label: 'Deleted' },
    { value: 'STAGED_REJECTED', label: 'Staged Rejected' },
    { value: 'QUEUED_FOR_REVIEW', label: 'Queued for Review' },
    { value: 'REVIEW_RESOLVED', label: 'Review Resolved' },
    { value: 'IGNORED', label: 'Ignored' },
    { value: 'UNIGNORED', label: 'Unignored' },
    { value: 'OVERRIDE_SAVED', label: 'Override Saved' },
    { value: 'OVERRIDE_DELETED', label: 'Override Deleted' },
  ];

  const targetOptions = [
    { value: '', label: 'All Targets' },
    { value: 'SONARR', label: 'Sonarr' },
    { value: 'RADARR', label: 'Radarr' },
  ];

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
  let searchDebounceTimer: ReturnType<typeof setTimeout> | null = null;
  let seenSyncRunId = completedSyncRunId;

  $: totalPages = Math.max(1, Math.ceil(totalRecords / pageSize));
  $: if (completedSyncRunId !== seenSyncRunId) {
    seenSyncRunId = completedSyncRunId;
    loadData();
  }

  function clearSearchDebounce() {
    if (searchDebounceTimer) {
      clearTimeout(searchDebounceTimer);
      searchDebounceTimer = null;
    }
  }

  function eventLabel(eventType: string): string {
    switch (eventType) {
      case 'ADDED': return 'Added';
      case 'MONITORED': return 'Monitored';
      case 'UNMONITORED': return 'Unmonitored';
      case 'DELETED': return 'Deleted';
      case 'STAGED_REJECTED': return 'Staged Rejected';
      case 'QUEUED_FOR_REVIEW': return 'Queued for Review';
      case 'REVIEW_RESOLVED': return 'Review Resolved';
      case 'IGNORED': return 'Ignored';
      case 'UNIGNORED': return 'Unignored';
      case 'OVERRIDE_SAVED': return 'Override Saved';
      case 'OVERRIDE_DELETED': return 'Override Deleted';
      default: return eventType;
    }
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
    switch (target) {
      case 'SONARR': return 'Sonarr';
      case 'RADARR': return 'Radarr';
      default: return '-';
    }
  }

  function formatTrigger(trigger: string): string {
    switch (trigger) {
      case 'SCHEDULED': return 'Scheduled';
      case 'MANUAL': return 'Manual';
      case 'CLI': return 'CLI';
      case 'USER': return 'User';
      default: return trigger;
    }
  }

  function openDetails(record: ActivityRecord) {
    selectedRecord = record;
    isDetailModalOpen = true;
  }

  function handleFilterChange() {
    page = 1;
    loadData();
  }

  function handleSearchInput() {
    clearSearchDebounce();
    searchDebounceTimer = setTimeout(() => {
      page = 1;
      loadData();
    }, 250);
  }

  function goToPage(nextPage: number) {
    if (nextPage < 1 || nextPage > totalPages || nextPage === page) return;
    page = nextPage;
    loadData();
  }

  async function loadData() {
    const seq = ++loadSeq;
    loading = true;
    errorMsg = '';
    try {
      const res = await api.getActivityHistory({
        page,
        pageSize,
        eventType: eventFilter || undefined,
        target: targetFilter || undefined,
        search: searchQuery.trim() || undefined,
      });
      if (seq !== loadSeq) return;
      totalRecords = res.totalRecords ?? 0;
      const maxPage = Math.max(1, Math.ceil(totalRecords / pageSize));
      if (page > maxPage) {
        page = maxPage;
        await loadData();
        return;
      }
      records = res.records ?? [];
    } catch (e: any) {
      if (seq !== loadSeq) return;
      errorMsg = e.message || 'Failed to load activity history';
    } finally {
      if (seq === loadSeq) {
        loading = false;
      }
    }
  }

  onMount(() => {
    loadData();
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
        on:click={loadData}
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
              <th>Target</th>
              <th>Trigger</th>
              <th>Date</th>
            </tr>
          </thead>
          <tbody>
            {#each records as item (item.id)}
              <tr class="clickableRow" on:click={() => openDetails(item)}>
                <td class="eventCell">
                  <Label kind={eventKind(item.eventType)} size="small">
                    {eventLabel(item.eventType)}
                  </Label>
                </td>
                <td class="titleCell">
                  <div class="titleRomaji">{item.titleRomaji || '-'}</div>
                  {#if item.titleEnglish && item.titleEnglish !== item.titleRomaji}
                    <div class="titleEnglish">{item.titleEnglish}</div>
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
        <DescriptionList>
          <dt>Event</dt>
          <dd>
            <Label kind={eventKind(selectedRecord.eventType)} size="small">
              {eventLabel(selectedRecord.eventType)}
            </Label>
          </dd>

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
