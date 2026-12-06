<script lang="ts">
  import {
    Archive,
    RefreshCw,
    Download,
    RotateCcw,
    CheckCircle,
    AlertTriangle,
    AlertCircle,
    Info,
    Trash2,
    ExternalLink,
    FileText,
    ChevronLeft,
    ChevronRight,
  } from 'lucide-svelte';
  import PageToolbar from '../layout/PageToolbar.svelte';
  import PageToolbarButton from '../layout/PageToolbarButton.svelte';
  import FieldSet from '../common/FieldSet.svelte';
  import DescriptionList from '../common/DescriptionList.svelte';
  import Table from '../common/Table.svelte';
  import Button from '../common/Button.svelte';
  import Label from '../common/Label.svelte';
  import Modal from '../common/Modal.svelte';
  import Alert from '../common/Alert.svelte';
  import { api } from '../../lib/api';
  import type { BackupItem, UpdateStatus, LogEvent, LogFileItem } from '../../lib/types';

  export let subTab: 'status' | 'events' | 'backup' | 'updates' | 'logs' = 'status';

  const eventsPageSize = 50;

  let loading = false;
  let actionLoading = false;
  let errorMsg = '';
  let successMsg = '';

  // Status data
  let health: { status: string; version: string } | null = null;

  // Events data
  let events: LogEvent[] = [];
  let eventsPage = 1;
  let eventsTotal = 0;
  let eventsLevelFilter: 'all' | 'info' | 'warn' | 'error' = 'all';
  let selectedEvent: LogEvent | null = null;
  let eventModalOpen = false;
  let clearEventsModalOpen = false;

  // Backup data
  let backups: BackupItem[] = [];
  let restoreModalOpen = false;
  let backupToRestore: BackupItem | null = null;

  // Updates data
  let updateStatus: UpdateStatus | null = null;

  // Log files data
  let logFiles: LogFileItem[] = [];

  let latestRequestId = 0;

  $: totalEventPages = Math.max(1, Math.ceil(eventsTotal / eventsPageSize));

  async function loadData(targetEventsPage = eventsPage): Promise<void> {
    const requestId = ++latestRequestId;
    loading = true;
    errorMsg = '';
    try {
      if (subTab === 'status') {
        const result = await api.getHealth();
        if (requestId === latestRequestId) health = result;
      } else if (subTab === 'events') {
        const result = await api.getLogEvents({
          page: targetEventsPage,
          pageSize: eventsPageSize,
          level: eventsLevelFilter === 'all' ? undefined : eventsLevelFilter,
        });
        if (requestId === latestRequestId) {
          eventsTotal = result.totalRecords ?? 0;
          const maxPage = Math.max(1, Math.ceil(eventsTotal / eventsPageSize));
          const returnedPage = result.page || targetEventsPage;
          if (returnedPage > maxPage) {
            return loadData(maxPage);
          }
          events = result.records || [];
          eventsPage = returnedPage;
        }
      } else if (subTab === 'backup') {
        const result = await api.getBackups();
        if (requestId === latestRequestId) backups = result;
      } else if (subTab === 'updates') {
        const result = await api.getUpdateStatus();
        if (requestId === latestRequestId) updateStatus = result;
      } else if (subTab === 'logs') {
        const result = await api.getLogFiles();
        if (requestId === latestRequestId) logFiles = result || [];
      }
    } catch (e: any) {
      if (requestId === latestRequestId) {
        errorMsg = e.message || 'Failed to load system data';
      }
    } finally {
      if (requestId === latestRequestId) {
        loading = false;
      }
    }
  }

  function handleLevelFilterChange(value: string) {
    eventsLevelFilter = value as 'all' | 'info' | 'warn' | 'error';
    void loadData(1);
  }

  function goToEventsPage(nextPage: number) {
    const clamped = Math.max(1, Math.min(totalEventPages, nextPage));
    if (clamped === eventsPage) return;
    void loadData(clamped);
  }

  function openEventDetails(item: LogEvent) {
    selectedEvent = item;
    eventModalOpen = true;
  }

  async function handleConfirmClearEvents() {
    if (actionLoading) return;
    actionLoading = true;
    errorMsg = '';
    successMsg = '';
    try {
      await api.clearLogEvents();
      clearEventsModalOpen = false;
      successMsg = 'Cleared operational events log.';
      await loadData(1);
    } catch (e: any) {
      errorMsg = e.message || 'Failed to clear events';
    } finally {
      actionLoading = false;
    }
  }

  async function handleBackupNow() {
    if (actionLoading) return;
    actionLoading = true;
    errorMsg = '';
    successMsg = '';
    try {
      const b = await api.createBackup();
      successMsg = `Created backup archive: ${b.filename}`;
      await loadData();
    } catch (e: any) {
      errorMsg = e.message || 'Failed to create backup';
    } finally {
      actionLoading = false;
    }
  }

  function openRestoreModal(item: BackupItem) {
    backupToRestore = item;
    restoreModalOpen = true;
  }

  async function handleConfirmRestore() {
    if (!backupToRestore || actionLoading) return;
    actionLoading = true;
    errorMsg = '';
    successMsg = '';
    try {
      await api.restoreBackup(backupToRestore.filename);
      restoreModalOpen = false;
      successMsg = `Database restored successfully from ${backupToRestore.filename}.`;
      backupToRestore = null;
    } catch (e: any) {
      errorMsg = e.message || 'Failed to restore backup';
    } finally {
      actionLoading = false;
    }
  }

  async function handleApplyUpdate() {
    if (actionLoading) return;
    actionLoading = true;
    errorMsg = '';
    successMsg = '';
    try {
      await api.applyUpdate();
      successMsg = 'Update started. The worker will verify startup and restore the previous version if needed.';
    } catch (e: any) {
      errorMsg = e.message || 'Failed to apply update';
    } finally {
      actionLoading = false;
    }
  }

  function formatBytes(bytes: number): string {
    if (bytes === 0) return '0 B';
    const k = 1024;
    const sizes = ['B', 'KiB', 'MiB', 'GiB'];
    const i = Math.floor(Math.log(bytes) / Math.log(k));
    return `${parseFloat((bytes / Math.pow(k, i)).toFixed(2))} ${sizes[i]}`;
  }

  function levelKind(level: string): 'info' | 'warning' | 'danger' | 'default' {
    switch (level.toLowerCase()) {
      case 'error':
        return 'danger';
      case 'warn':
        return 'warning';
      case 'info':
        return 'info';
      default:
        return 'default';
    }
  }

  $: subTab, loadData();
</script>

<div class="viewContainer">
  <PageToolbar>
    <svelte:fragment slot="left">
      {#if subTab === 'backup'}
        <PageToolbarButton
          label="Backup Now"
          disabled={actionLoading}
          on:click={handleBackupNow}
        >
          <Archive size={18} class={actionLoading ? 'spinning' : ''} />
        </PageToolbarButton>
      {/if}

      <PageToolbarButton
        label="Refresh"
        disabled={loading}
        on:click={() => loadData()}
      >
        <RefreshCw size={18} class={loading ? 'spinning' : ''} />
      </PageToolbarButton>

      {#if subTab === 'events'}
        <PageToolbarButton
          label="Clear"
          disabled={actionLoading || (eventsLevelFilter === 'all' && eventsTotal === 0)}
          on:click={() => (clearEventsModalOpen = true)}
        >
          <Trash2 size={18} />
        </PageToolbarButton>
      {/if}
    </svelte:fragment>

    <svelte:fragment slot="right">
      {#if subTab === 'events'}
        <div class="toolbarFilter">
          <label for="events-level-filter" class="filterLabel">Level</label>
          <select
            id="events-level-filter"
            class="filterSelect"
            value={eventsLevelFilter}
            on:change={(e) => handleLevelFilterChange(e.currentTarget.value)}
          >
            <option value="all">All</option>
            <option value="info">Info</option>
            <option value="warn">Warn</option>
            <option value="error">Error</option>
          </select>
        </div>
      {/if}
    </svelte:fragment>
  </PageToolbar>

  <div class="body">
    <div class="innerContentBody">
      {#if errorMsg}
        <Alert kind="danger">{errorMsg}</Alert>
      {/if}

      {#if successMsg}
        <Alert kind="success">{successMsg}</Alert>
      {/if}

      {#if subTab === 'status'}
        <!-- Health FieldSet -->
        <FieldSet legend="Health">
          {#if health}
            <div class="healthBanner">
              <span class="successIcon"><CheckCircle size={24} /></span>
              <span class="healthText">All system health checks passing</span>
            </div>
          {:else if loading}
            <p>Loading health status...</p>
          {/if}
        </FieldSet>

        <!-- About FieldSet using DescriptionList -->
        <FieldSet legend="About">
          <DescriptionList>
            <dt>Version</dt>
            <dd>{health?.version || '1.0.0'}</dd>

            <dt>Application</dt>
            <dd>AniList-Arr-Sync</dd>

            <dt>Database</dt>
            <dd>SQLite3 with WAL mode</dd>

            <dt>API Version</dt>
            <dd>v1 (REST)</dd>

            <dt>Frontend</dt>
            <dd>Svelte SPA (Arr Dark Theme)</dd>
          </DescriptionList>
        </FieldSet>

      {:else if subTab === 'events'}
        <FieldSet legend="Events">
          {#if loading && events.length === 0}
            <p>Loading events...</p>
          {:else if events.length === 0}
            <div class="emptyState">
              <h3>No Events</h3>
              <p>No operational events match the current filter.</p>
            </div>
          {:else}
            <Table>
              <thead>
                <tr>
                  <th style="width: 64px;">Level</th>
                  <th style="width: 190px;">Time</th>
                  <th style="width: 140px;">Component</th>
                  <th>Message</th>
                  <th style="text-align: right; width: 90px;">Details</th>
                </tr>
              </thead>
              <tbody>
                {#each events as item (item.id)}
                  <tr class="clickableRow" on:click={() => openEventDetails(item)}>
                    <td>
                      <span
                        class="levelIcon level-{item.level.toLowerCase()}"
                        title={item.level}
                        aria-label={item.level}
                      >
                        {#if item.level.toLowerCase() === 'error'}
                          <AlertCircle size={16} />
                        {:else if item.level.toLowerCase() === 'warn'}
                          <AlertTriangle size={16} />
                        {:else}
                          <Info size={16} />
                        {/if}
                      </span>
                    </td>
                    <td class="timeCell">{new Date(item.time).toLocaleString()}</td>
                    <td class="componentCell">{item.component}</td>
                    <td class="messageCell">{item.message}</td>
                    <td style="text-align: right;">
                      <Button
                        kind="default"
                        size="small"
                        on:click={(e) => {
                          e.stopPropagation();
                          openEventDetails(item);
                        }}
                      >
                        <FileText size={12} /> Details
                      </Button>
                    </td>
                  </tr>
                {/each}
              </tbody>
            </Table>

            <div class="paginationBar">
              <div class="paginationInfo">
                Page {eventsPage} of {totalEventPages} ({eventsTotal} total)
              </div>
              <div class="paginationControls">
                <Button
                  kind="default"
                  size="small"
                  disabled={loading || eventsPage <= 1}
                  on:click={() => goToEventsPage(eventsPage - 1)}
                >
                  <ChevronLeft size={14} /> Previous
                </Button>
                <Button
                  kind="default"
                  size="small"
                  disabled={loading || eventsPage >= totalEventPages}
                  on:click={() => goToEventsPage(eventsPage + 1)}
                >
                  Next <ChevronRight size={14} />
                </Button>
              </div>
            </div>
          {/if}
        </FieldSet>

      {:else if subTab === 'backup'}
        <!-- Backup Archives Table -->
        <FieldSet legend="Database Backups">
          {#if loading && backups.length === 0}
            <p>Loading backups...</p>
          {:else if backups.length === 0}
            <div class="emptyState">
              <h3>No Backup Archives</h3>
              <p>Create a backup to archive current mapping tables, review queue, and configuration.</p>
              <div style="margin-top: 15px;">
                <Button kind="primary" on:click={handleBackupNow} disabled={actionLoading}>
                  <Archive size={16} /> Backup Now
                </Button>
              </div>
            </div>
          {:else}
            <Table>
              <thead>
                <tr>
                  <th>Archive Filename</th>
                  <th>Size</th>
                  <th>Created</th>
                  <th style="text-align: right; width: 120px;">Actions</th>
                </tr>
              </thead>
              <tbody>
                {#each backups as item}
                  <tr>
                    <td class="boldName">{item.filename}</td>
                    <td>{formatBytes(item.size_bytes)}</td>
                    <td>{new Date(item.created_at).toLocaleString()}</td>
                    <td style="text-align: right;">
                      <Button kind="warning" size="small" on:click={() => openRestoreModal(item)} disabled={actionLoading}>
                        <RotateCcw size={12} /> Restore
                      </Button>
                    </td>
                  </tr>
                {/each}
              </tbody>
            </Table>
          {/if}
        </FieldSet>

      {:else if subTab === 'updates'}
        <!-- Updates -->
        <FieldSet legend="Updates">
          <div class="updateCard">
            <div class="updateInfo">
              <div class="versionRow">
                <span class="versionLabel">Current Version:</span>
                <strong>{updateStatus?.currentVersion || (loading ? 'Loading...' : 'Unknown')}</strong>
              </div>
              <div class="versionRow">
                <span class="versionLabel">Latest Version:</span>
                <strong>{updateStatus?.latestVersion || updateStatus?.currentVersion || (loading ? 'Loading...' : 'Unknown')}</strong>
                {#if updateStatus?.updateAvailable}
                  <Label kind="success" size="small">Update Available</Label>
                {:else if updateStatus}
                  <Label kind="default" size="small">Up to Date</Label>
                {:else}
                  <Label kind="default" size="small">Unknown</Label>
                {/if}
              </div>
              {#if updateStatus?.lastCheckedAt}
                <div class="versionSub">
                  Last checked: {new Date(updateStatus.lastCheckedAt).toLocaleString()}
                </div>
              {/if}
            </div>

            {#if updateStatus?.releaseNotes}
              <div class="notesSection">
                <h4>Release Notes</h4>
                <pre class="notesPre">{updateStatus.releaseNotes}</pre>
              </div>
            {/if}

            {#if updateStatus?.reason}
              <Alert kind="warning">{updateStatus.reason}</Alert>
            {/if}
            {#if updateStatus?.canUpdate}
              <div style="margin-top: 20px;">
                <Button kind="success" size="medium" on:click={handleApplyUpdate} disabled={actionLoading}>
                  <Download size={16} class={actionLoading ? 'spinning' : ''} /> Install Latest Update
                </Button>
              </div>
            {/if}
          </div>
        </FieldSet>

      {:else if subTab === 'logs'}
        <FieldSet legend="Log Files">
          {#if loading && logFiles.length === 0}
            <p>Loading log files...</p>
          {:else if logFiles.length === 0}
            <div class="emptyState">
              <h3>No Log Files</h3>
              <p>No application log files are available yet.</p>
            </div>
          {:else}
            <Table>
              <thead>
                <tr>
                  <th>Filename</th>
                  <th>Size</th>
                  <th>Last Modified</th>
                  <th style="text-align: right; width: 110px;">Actions</th>
                </tr>
              </thead>
              <tbody>
                {#each logFiles as file (file.filename)}
                  <tr>
                    <td class="boldName">
                      <a
                        href={file.url}
                        target="_blank"
                        rel="noopener noreferrer"
                        class="logFileLink"
                      >
                        {file.filename}
                      </a>
                    </td>
                    <td>{formatBytes(file.sizeBytes)}</td>
                    <td>{new Date(file.lastModified).toLocaleString()}</td>
                    <td style="text-align: right;">
                      <a
                        href={file.url}
                        target="_blank"
                        rel="noopener noreferrer"
                        class="openLogLink"
                      >
                        <ExternalLink size={12} /> Open
                      </a>
                    </td>
                  </tr>
                {/each}
              </tbody>
            </Table>
          {/if}
        </FieldSet>
      {/if}
    </div>
  </div>

  <!-- Event Details Modal -->
  <Modal
    isOpen={eventModalOpen}
    title="Event Details"
    size="large"
    on:close={() => (eventModalOpen = false)}
  >
    <div slot="body">
      {#if selectedEvent}
        <DescriptionList>
          <dt>Level</dt>
          <dd><Label kind={levelKind(selectedEvent.level)} size="small">{selectedEvent.level}</Label></dd>

          <dt>Time</dt>
          <dd>{new Date(selectedEvent.time).toLocaleString()}</dd>

          <dt>Component</dt>
          <dd class="monoText">{selectedEvent.component}</dd>

          <dt>Message</dt>
          <dd>{selectedEvent.message}</dd>
        </DescriptionList>

        {#if selectedEvent.error}
          <div class="detailSection">
            <h4>Error</h4>
            <pre class="notesPre errorPre">{selectedEvent.error}</pre>
          </div>
        {/if}

        {#if selectedEvent.fields && Object.keys(selectedEvent.fields).length > 0}
          <div class="detailSection">
            <h4>Structured Fields</h4>
            <pre class="notesPre">{JSON.stringify(selectedEvent.fields, null, 2)}</pre>
          </div>
        {/if}
      {/if}
    </div>
    <div slot="footer">
      <Button kind="default" on:click={() => (eventModalOpen = false)}>Close</Button>
    </div>
  </Modal>

  <!-- Clear Events Confirmation Modal -->
  <Modal
    isOpen={clearEventsModalOpen}
    title="Clear Events"
    size="medium"
    on:close={() => (clearEventsModalOpen = false)}
  >
    <div slot="body">
      <p>Are you sure you want to permanently clear all operational events?</p>
      <Alert kind="warning">
        This removes all rows from logs.db. Disk log files under Log Files are not affected.
      </Alert>
    </div>
    <div slot="footer">
      <Button kind="default" on:click={() => (clearEventsModalOpen = false)} disabled={actionLoading}>
        Cancel
      </Button>
      <Button kind="danger" on:click={handleConfirmClearEvents} disabled={actionLoading}>
        {actionLoading ? 'Clearing...' : 'Clear Events'}
      </Button>
    </div>
  </Modal>

  <!-- Restore Confirmation Modal -->
  <Modal
    isOpen={restoreModalOpen}
    title="Restore Database Backup"
    size="medium"
    on:close={() => (restoreModalOpen = false)}
  >
    <div slot="body">
      <p>
        Are you sure you want to restore the database from
        <strong>{backupToRestore?.filename}</strong>?
      </p>
      <Alert kind="warning">
        Restoring will overwrite current mapping overrides, review items, and synchronization history with the archived snapshot.
      </Alert>
    </div>
    <div slot="footer">
      <Button kind="default" on:click={() => (restoreModalOpen = false)} disabled={actionLoading}>
        Cancel
      </Button>
      <Button kind="danger" on:click={handleConfirmRestore} disabled={actionLoading}>
        {actionLoading ? 'Restoring...' : 'Confirm Restore'}
      </Button>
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

  .toolbarFilter {
    display: flex;
    align-items: center;
    gap: 8px;
  }

  .filterLabel {
    font-size: var(--smallFontSize);
    color: var(--helpTextColor);
  }

  .filterSelect {
    background-color: var(--inputBackgroundColor);
    color: var(--white);
    border: 1px solid rgba(255, 255, 255, 0.15);
    border-radius: 4px;
    padding: 4px 10px;
    font-size: var(--smallFontSize);
  }

  .healthBanner {
    display: flex;
    align-items: center;
    gap: 12px;
    padding: 15px 20px;
    background-color: var(--cardBackgroundColor);
    border-radius: 4px;
    border-left: 4px solid var(--successColor);
  }

  .successIcon {
    color: var(--successColor);
  }

  .healthText {
    font-size: var(--defaultFontSize);
    color: var(--textColor);
    font-weight: 500;
  }

  .boldName {
    font-weight: 500;
    color: var(--white);
    font-family: var(--monoSpaceFontFamily);
  }

  .monoText {
    font-family: var(--monoSpaceFontFamily);
  }

  .clickableRow {
    cursor: pointer;
  }

  .clickableRow:hover {
    background-color: rgba(255, 255, 255, 0.04);
  }

  .levelIcon {
    display: inline-flex;
    align-items: center;
    justify-content: center;
  }

  .level-info {
    color: var(--infoColor);
  }

  .level-warn {
    color: var(--warningColor);
  }

  .level-error {
    color: var(--dangerColor);
  }

  .timeCell {
    white-space: nowrap;
    color: var(--helpTextColor);
    font-size: var(--smallFontSize);
  }

  .componentCell {
    font-family: var(--monoSpaceFontFamily);
    color: var(--themeBlue);
    font-size: var(--smallFontSize);
  }

  .messageCell {
    color: var(--textColor);
    word-break: break-word;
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

  .logFileLink {
    color: var(--themeBlue);
    text-decoration: none;
  }

  .logFileLink:hover {
    text-decoration: underline;
  }

  .openLogLink {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    padding: 4px 10px;
    border-radius: 4px;
    background-color: rgba(255, 255, 255, 0.08);
    color: var(--white);
    font-size: var(--smallFontSize);
    text-decoration: none;
  }

  .openLogLink:hover {
    background-color: rgba(255, 255, 255, 0.16);
  }

  .detailSection {
    margin-top: 16px;
  }

  .detailSection h4 {
    margin: 0 0 8px 0;
    color: var(--white);
    font-size: var(--defaultFontSize);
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

  .updateCard {
    background-color: var(--cardBackgroundColor);
    padding: 20px;
    border-radius: 4px;
    border: 1px solid rgba(255, 255, 255, 0.05);
  }

  .versionRow {
    display: flex;
    align-items: center;
    gap: 10px;
    margin-bottom: 8px;
    font-size: var(--defaultFontSize);
  }

  .versionLabel {
    color: var(--helpTextColor);
    width: 140px;
  }

  .versionSub {
    font-size: var(--smallFontSize);
    color: var(--helpTextColor);
    margin-top: 4px;
  }

  .notesSection {
    margin-top: 20px;
    border-top: 1px solid rgba(255, 255, 255, 0.08);
    padding-top: 15px;
  }

  .notesSection h4 {
    margin: 0 0 10px 0;
    color: var(--white);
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
  }

  .errorPre {
    border-color: var(--dangerColor);
    color: var(--dangerColor);
  }
</style>
