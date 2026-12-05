<script context="module" lang="ts">
  const statuses = [
    { value: 'CURRENT', label: 'Watching' },
    { value: 'PLANNING', label: 'Planning' },
    { value: 'COMPLETED', label: 'Completed' },
    { value: 'PAUSED', label: 'Paused' },
    { value: 'REPEATING', label: 'Rewatching' },
  ];

  function parseStatuses(value: string | undefined) {
    return value?.toUpperCase().split(',').map(status => status.trim()) ?? [];
  }

  function selectedStatuses(value: string | undefined) {
    const configured = parseStatuses(value).filter(Boolean);
    if (!configured.length) return statuses.slice(0, 1);
    return statuses.filter(status => configured.includes(status.value));
  }

  export function hasListStatus(value: string | undefined, target: string): boolean {
    return parseStatuses(value).includes(target.toUpperCase());
  }

  export function describeListStatuses(value: string | undefined) {
    return selectedStatuses(value).map(status => status.label).join(', ');
  }
</script>

<script lang="ts">
  export let label: string;
  export let showLegend = true;
  export let value: string | undefined = undefined;
  export let disabledStatuses: Partial<Record<string, string>> = {};

  $: selected = selectedStatuses(value);

  function toggle(status: typeof statuses[number], checked: boolean) {
    if (checked && disabledStatuses[status.value]) return;
    value = statuses.filter(option => option === status ? checked : selected.includes(option))
      .map(option => option.value).join(',');
  }
</script>

<fieldset class:aligned={!showLegend} aria-label={showLegend ? undefined : label}>
  {#if showLegend}<legend>{label}</legend>{/if}
  <div class="options">
    {#each statuses as status (status.value)}
      {@const checked = selected.includes(status)}
      {@const disabledReason = !checked ? disabledStatuses[status.value] : undefined}
      {@const isDisabled = (checked && selected.length === 1) || Boolean(disabledReason)}
      <label class="checkbox" class:disabled={isDisabled} title={disabledReason}>
        <input type="checkbox" value={status.value} {checked} disabled={isDisabled}
          on:change={event => toggle(status, event.currentTarget.checked)} />
        {status.label}
      </label>
    {/each}
  </div>
</fieldset>

<style>
  fieldset { border: 0; margin: 16px 0; padding: 0; min-width: 0; }
  .aligned { margin: 0; padding: 8px 0; }
  .aligned input { margin: 0; }
  legend { font-weight: 600; margin-bottom: 8px; padding: 0; }
  .options { display: flex; flex-wrap: wrap; gap: 8px 16px; }
  .aligned .options { column-gap: 10px; }
  label { display: flex; align-items: center; gap: 6px; }
  label.disabled { opacity: 0.6; cursor: not-allowed; }
</style>
