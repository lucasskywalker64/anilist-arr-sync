// @vitest-environment jsdom
import { afterEach, expect, it, vi } from 'vitest';
import { tick } from 'svelte';
import { api } from '../../lib/api';
import SettingsView from './SettingsView.svelte';
import type { AppConfig } from '../../lib/types';

vi.mock('../../lib/api', () => ({
  api: {
    getConfig: vi.fn(),
    updateConfig: vi.fn(),
    testServarr: vi.fn(),
    getServarrOptions: vi.fn(),
    getNotifications: vi.fn(),
    testNotificationPayload: vi.fn(),
  },
}));

let component: SettingsView | undefined;

afterEach(() => {
  component?.$destroy();
  document.body.replaceChildren();
  vi.resetAllMocks();
});

function baseConfig(overrides: Partial<AppConfig> = {}): AppConfig {
  return {
    bindAddress: '0.0.0.0',
    port: 7171,
    urlBase: '',
    enableSsl: false,
    sslPort: 7272,
    authenticationMethod: 'Forms',
    authenticationRequired: 'DisabledForLocalAddresses',
    apiKey: 'test-key',
    logLevel: 'Info',
    instanceName: 'AniList Arr Sync',
    wizardCompleted: true,
    aniListUsername: 'tester',
    aniListTvStatus: 'CURRENT',
    aniListMovieStatus: 'CURRENT',
    syncIntervalHours: 4,
    dateToleranceDays: 14,
    confidenceThreshold: 0.6,
    unmonitorDropped: false,
    deleteGraceMinutes: 60,
    dryRunMode: false,
    sonarrUrl: 'http://localhost:8989',
    sonarrApiKey: '******',
    sonarrQualityProfileId: 1,
    sonarrQualityProfileOverrides: {},
    sonarrRootFolderPath: '/tv',
    sonarrMonitorOnAdd: true,
    sonarrSearchOnAdd: false,
    radarrUrl: 'http://localhost:7878',
    radarrApiKey: '******',
    radarrQualityProfileId: 2,
    radarrQualityProfileOverrides: {},
    radarrRootFolderPath: '/movies',
    radarrMonitorOnAdd: true,
    radarrSearchOnAdd: false,
    tagName: 'anilist-sync',
    ...overrides,
  };
}

function getServiceFieldSet(legendText: 'Sonarr' | 'Radarr'): HTMLFieldSetElement {
  const fieldSet = [...document.querySelectorAll<HTMLFieldSetElement>('fieldset.fieldSet')].find(
    (el) => el.querySelector('legend')?.textContent?.trim() === legendText,
  );
  if (!fieldSet) {
    throw new Error(`Expected ${legendText} fieldset to be rendered`);
  }
  return fieldSet;
}

function getOverrideProfileLabels(legendText: 'Sonarr' | 'Radarr'): string[] {
  return [...getServiceFieldSet(legendText).querySelectorAll('.overrideProfileLabel')].map(
    (el) => el.textContent?.trim() ?? '',
  );
}

it('adds, edits, and removes Sonarr country profile overrides using loaded profiles', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(baseConfig({ sonarrQualityProfileOverrides: { TW: 4 } }));
  vi.mocked(api.getServarrOptions).mockResolvedValue({
    qualityProfiles: [
      { id: 1, name: 'Anime (JP)' },
      { id: 4, name: 'Donghua' },
      { id: 5, name: 'Korean' },
    ],
    rootFolders: [{ id: 1, path: '/tv' }],
  });
  vi.mocked(api.updateConfig).mockResolvedValue({ status: 'ok' });

  component = new SettingsView({ target: document.body, props: { subTab: 'servarr' } });
  await vi.waitFor(() => expect(document.querySelector('#sonarr-override-profile')?.tagName).toBe('SELECT'));
  expect(getOverrideProfileLabels('Sonarr')).toEqual(['Donghua']);

  // Add CN -> Donghua (4) using lowercase input
  const countryInput = document.querySelector<HTMLInputElement>('#sonarr-override-country')!;
  expect(countryInput.getAttribute('aria-label')).toBe('Add Sonarr country code');
  countryInput.value = 'cn';
  countryInput.dispatchEvent(new Event('input', { bubbles: true }));
  const profileSelect = document.querySelector<HTMLSelectElement>('#sonarr-override-profile')!;
  expect(profileSelect.getAttribute('aria-label')).toBe('Add Sonarr quality profile');
  profileSelect.value = '4';
  profileSelect.dispatchEvent(new Event('change', { bubbles: true }));
  await tick();

  document.querySelector<HTMLButtonElement>('[aria-label="Add Sonarr country override"]')!.click();
  await tick();
  expect([...getServiceFieldSet('Sonarr').querySelectorAll('.countryCodeBadge')].map((el) => el.textContent?.trim())).toEqual(['CN', 'TW']);
  expect(getOverrideProfileLabels('Sonarr')).toEqual(['Donghua', 'Donghua']);

  // Edit CN -> KR with Korean (5)
  document.querySelector<HTMLButtonElement>('[aria-label="Edit Sonarr override CN"]')!.click();
  await tick();
  const editCountry = document.querySelector<HTMLInputElement>('#sonarr-edit-override-country')!;
  expect(editCountry.getAttribute('aria-label')).toBe('Edit Sonarr override country for CN');
  editCountry.value = 'kr';
  editCountry.dispatchEvent(new Event('input', { bubbles: true }));
  const editProfile = document.querySelector<HTMLSelectElement>('#sonarr-edit-override-profile')!;
  expect(editProfile.getAttribute('aria-label')).toBe('Edit Sonarr override profile for CN');
  editProfile.value = '5';
  editProfile.dispatchEvent(new Event('change', { bubbles: true }));
  await tick();
  document.querySelector<HTMLButtonElement>('[aria-label="Save Sonarr override edit"]')!.click();
  await tick();
  expect(getOverrideProfileLabels('Sonarr')).toEqual(['Korean', 'Donghua']);

  // Remove existing TW override
  document.querySelector<HTMLButtonElement>('[aria-label="Remove Sonarr override TW"]')!.click();
  await tick();
  expect(getOverrideProfileLabels('Sonarr')).toEqual(['Korean']);

  // Save configuration
  const saveBtn = [...document.querySelectorAll('button')].find((b) =>
    b.textContent?.includes('Save Changes'),
  )!;
  saveBtn.click();

  await vi.waitFor(() =>
    expect(api.updateConfig).toHaveBeenCalledWith(
      expect.objectContaining({
        sonarrQualityProfileOverrides: { KR: 5 },
        radarrQualityProfileOverrides: {},
      }),
    ),
  );
});

it('supports numeric profile ID entry for Radarr overrides and rejects invalid country codes', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(baseConfig());
  vi.mocked(api.updateConfig).mockResolvedValue({ status: 'ok' });

  component = new SettingsView({ target: document.body, props: { subTab: 'servarr' } });
  await vi.waitFor(() =>
    expect((document.querySelector('#radarr-settings-url') as HTMLInputElement | null)?.value).toBe('http://localhost:7878'),
  );

  // Invalid 3-letter country code should show validation message and not add
  const countryInput = document.querySelector<HTMLInputElement>('#radarr-override-country')!;
  countryInput.value = 'CHN';
  countryInput.dispatchEvent(new Event('input', { bubbles: true }));
  const profileInput = document.querySelector<HTMLInputElement>('#radarr-override-profile')!;
  profileInput.value = '6';
  profileInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();

  document.querySelector<HTMLButtonElement>('[aria-label="Add Radarr country override"]')!.click();
  await tick();
  expect(document.body.textContent).toContain('2-letter');

  // Fix country code to CN and add
  countryInput.value = 'cn';
  countryInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  document.querySelector<HTMLButtonElement>('[aria-label="Add Radarr country override"]')!.click();
  await tick();

  const saveBtn = [...document.querySelectorAll('button')].find((b) =>
    b.textContent?.includes('Save Changes'),
  )!;
  saveBtn.click();

  await vi.waitFor(() =>
    expect(api.updateConfig).toHaveBeenCalledWith(
      expect.objectContaining({
        radarrQualityProfileOverrides: { CN: 6 },
      }),
    ),
  );
});

it('disables override controls while a configuration save is pending', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(baseConfig({ sonarrQualityProfileOverrides: { CN: 4 } }));
  let resolveSave!: (value: { status: string }) => void;
  vi.mocked(api.updateConfig).mockImplementation(
    () => new Promise((resolve) => { resolveSave = resolve; }),
  );

  component = new SettingsView({ target: document.body, props: { subTab: 'servarr' } });
  await vi.waitFor(() =>
    expect((document.querySelector('#sonarr-settings-url') as HTMLInputElement | null)?.value).toBe('http://localhost:8989'),
  );

  // Add an override to make the form dirty
  const countryInput = document.querySelector<HTMLInputElement>('#sonarr-override-country')!;
  countryInput.value = 'KR';
  countryInput.dispatchEvent(new Event('input', { bubbles: true }));
  const profileInput = document.querySelector<HTMLInputElement>('#sonarr-override-profile')!;
  profileInput.value = '5';
  profileInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  document.querySelector<HTMLButtonElement>('[aria-label="Add Sonarr country override"]')!.click();
  await tick();

  // Start saving and verify override controls are disabled while in flight
  const saveBtn = [...document.querySelectorAll('button')].find((b) =>
    b.textContent?.includes('Save Changes'),
  )!;
  saveBtn.click();
  await tick();

  expect(document.querySelector<HTMLInputElement>('#sonarr-override-country')!.disabled).toBe(true);
  expect(document.querySelector<HTMLInputElement>('#sonarr-override-profile')!.disabled).toBe(true);
  expect(document.querySelector<HTMLButtonElement>('[aria-label="Edit Sonarr override CN"]')!.disabled).toBe(true);
  expect(document.querySelector<HTMLButtonElement>('[aria-label="Add Sonarr country override"]')!.disabled).toBe(true);

  resolveSave({ status: 'ok' });
  await vi.waitFor(() =>
    expect(document.querySelector<HTMLInputElement>('#sonarr-override-country')!.disabled).toBe(false),
  );
});

it('registers beforeunload while dirty and cleans it up on save, reset, and unmount', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(baseConfig());
  vi.mocked(api.updateConfig).mockResolvedValue({ status: 'ok' });

  component = new SettingsView({ target: document.body, props: { subTab: 'general' } });
  await vi.waitFor(() =>
    expect([...document.querySelectorAll<HTMLInputElement>('input')].some((i) => i.value === '7171')).toBe(true),
  );

  const dispatchBeforeUnload = () => {
    const event = new Event('beforeunload', { cancelable: true });
    window.dispatchEvent(event);
    return event;
  };

  // Clean state: should not prevent unload
  expect(dispatchBeforeUnload().defaultPrevented).toBe(false);

  // Edit port -> dirty -> should prevent unload
  const portInput = [...document.querySelectorAll<HTMLInputElement>('input')].find((i) => i.value === '7171')!;
  portInput.value = '7172';
  portInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  expect(dispatchBeforeUnload().defaultPrevented).toBe(true);

  // Reset -> clean -> listener removed
  const resetBtn = [...document.querySelectorAll('button')].find((b) => b.textContent?.trim() === 'Reset')!;
  resetBtn.click();
  await tick();
  expect(dispatchBeforeUnload().defaultPrevented).toBe(false);

  // Type password and confirmation, then clear password: formPasswordConfirm alone still counts as dirty
  const passwordInput = document.querySelector<HTMLInputElement>('input[placeholder="New password"]')!;
  passwordInput.value = 'secret';
  passwordInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  const confirmInput = document.querySelector<HTMLInputElement>('input[placeholder="Confirm new password"]')!;
  confirmInput.value = 'secret';
  confirmInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  passwordInput.value = '';
  passwordInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  expect(dispatchBeforeUnload().defaultPrevented).toBe(true);

  // Restore matching password and save -> clean -> listener removed
  passwordInput.value = 'secret';
  passwordInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  const saveBtn = [...document.querySelectorAll('button')].find((b) => b.textContent?.includes('Save Changes'))!;
  saveBtn.click();
  await vi.waitFor(() => expect(api.updateConfig).toHaveBeenCalledTimes(1));
  await tick();
  expect(dispatchBeforeUnload().defaultPrevented).toBe(false);

  // Dirty again, then unmount -> listener removed
  portInput.value = '7173';
  portInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  expect(dispatchBeforeUnload().defaultPrevented).toBe(true);

  component.$destroy();
  component = undefined;
  expect(dispatchBeforeUnload().defaultPrevented).toBe(false);
});

it('exposes saveConfig returning true on success and false on validation or API error', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(baseConfig());
  vi.mocked(api.updateConfig)
    .mockRejectedValueOnce(new Error('Backend unavailable'))
    .mockResolvedValueOnce({ status: 'ok' });

  component = new SettingsView({ target: document.body, props: { subTab: 'general' } });
  await vi.waitFor(() =>
    expect([...document.querySelectorAll<HTMLInputElement>('input')].some((i) => i.value === '7171')).toBe(true),
  );

  // Password mismatch -> returns false, no API call, error rendered
  const passwordInput = document.querySelector<HTMLInputElement>('input[placeholder="New password"]')!;
  passwordInput.value = 'secret-a';
  passwordInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  const confirmInput = document.querySelector<HTMLInputElement>('input[placeholder="Confirm new password"]')!;
  confirmInput.value = 'secret-b';
  confirmInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();

  await expect(component.saveConfig()).resolves.toBe(false);
  expect(api.updateConfig).not.toHaveBeenCalled();
  expect(document.body.textContent).toContain('Passwords do not match');

  // Fix password mismatch, API error -> returns false, error rendered
  confirmInput.value = 'secret-a';
  confirmInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();

  await expect(component.saveConfig()).resolves.toBe(false);
  expect(api.updateConfig).toHaveBeenCalledTimes(1);
  expect(document.body.textContent).toContain('Backend unavailable');

  // Retry succeeds -> returns true
  await expect(component.saveConfig()).resolves.toBe(true);
  expect(api.updateConfig).toHaveBeenCalledTimes(2);
});

it('reuses an in-flight save promise when saveConfig is called concurrently', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(baseConfig());
  let resolveSave!: (value: { status: string }) => void;
  vi.mocked(api.updateConfig).mockImplementation(
    () => new Promise((resolve) => { resolveSave = resolve; }),
  );

  component = new SettingsView({ target: document.body, props: { subTab: 'general' } });
  await vi.waitFor(() =>
    expect([...document.querySelectorAll<HTMLInputElement>('input')].some((i) => i.value === '7171')).toBe(true),
  );

  const portInput = [...document.querySelectorAll<HTMLInputElement>('input')].find((i) => i.value === '7171')!;
  portInput.value = '7175';
  portInput.dispatchEvent(new Event('input', { bubbles: true }));

  const first = component.saveConfig();
  const second = component.saveConfig();
  expect(api.updateConfig).toHaveBeenCalledTimes(1);

  resolveSave({ status: 'ok' });
  await expect(Promise.all([first, second])).resolves.toEqual([true, true]);
});

function findFormGroup(labelText: string, root: ParentNode = document): Element {
  const group = [...root.querySelectorAll('.group')].find(
    (el) => el.querySelector('.label')?.textContent?.trim() === labelText,
  );
  if (!group) throw new Error(`FormGroup "${labelText}" not found`);
  return group;
}

function findGroupControl<T extends HTMLElement>(labelText: string, selector: string): T {
  const group = findFormGroup(labelText);
  const control = group.querySelector<T>(selector);
  if (!control) throw new Error(`Control "${selector}" in "${labelText}" not found`);
  return control;
}

function hasGroupDirtyIndicator(labelText: string, root: ParentNode = document): boolean {
  return findFormGroup(labelText, root).querySelector('[title="Field has unsaved changes"]') !== null;
}

it('ignores hidden proxy and SSL sub-settings when their parent toggle is disabled', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(
    baseConfig({ enableSsl: false, sslPort: 7272, useProxy: false, proxyHostname: 'saved.proxy', proxyPort: 8080 }),
  );
  vi.mocked(api.updateConfig).mockResolvedValue({ status: 'ok' });

  component = new SettingsView({ target: document.body, props: { subTab: 'general' } });
  await vi.waitFor(() =>
    expect([...document.querySelectorAll<HTMLInputElement>('input')].some((i) => i.value === '7171')).toBe(true),
  );

  // Enable Proxy, edit hostname, then disable Proxy -> clean again, draft preserved if re-enabled
  const useProxyCheckbox = findGroupControl<HTMLElement>('Use Proxy', '[role="checkbox"]');
  useProxyCheckbox.click();
  await tick();
  const hostnameInput = findGroupControl<HTMLInputElement>('Hostname', 'input');
  hostnameInput.value = 'draft.proxy';
  hostnameInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  expect(component.hasUnsavedChanges()).toBe(true);
  expect(hasGroupDirtyIndicator('Use Proxy')).toBe(true);
  expect(hasGroupDirtyIndicator('Hostname')).toBe(true);

  useProxyCheckbox.click();
  await tick();
  expect(component.hasUnsavedChanges()).toBe(false);
  expect(document.querySelector('[title="Field has unsaved changes"]')).toBeNull();

  // Re-enabling Proxy before saving preserves typed draft and marks dirty again
  useProxyCheckbox.click();
  await tick();
  expect(findGroupControl<HTMLInputElement>('Hostname', 'input').value).toBe('draft.proxy');
  expect(component.hasUnsavedChanges()).toBe(true);
  useProxyCheckbox.click();
  await tick();
  expect(component.hasUnsavedChanges()).toBe(false);

  // Enable Advanced -> enable SSL -> edit SSL Port -> disable SSL -> clean again
  const advancedBtn = [...document.querySelectorAll('button')].find((b) => b.textContent?.includes('Advanced'))!;
  advancedBtn.click();
  await tick();
  const enableSslCheckbox = findGroupControl<HTMLElement>('Enable SSL', '[role="checkbox"]');
  enableSslCheckbox.click();
  await tick();
  const sslPortInput = findGroupControl<HTMLInputElement>('SSL Port', 'input');
  sslPortInput.value = '7443';
  sslPortInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  expect(component.hasUnsavedChanges()).toBe(true);

  enableSslCheckbox.click();
  await tick();
  expect(component.hasUnsavedChanges()).toBe(false);

  // Saving an unrelated field does not leak hidden proxy or SSL edits
  const portInput = findGroupControl<HTMLInputElement>('Port Number', 'input');
  portInput.value = '7172';
  portInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  await expect(component.saveConfig()).resolves.toBe(true);

  expect(api.updateConfig).toHaveBeenCalledWith(
    expect.objectContaining({
      port: 7172,
      useProxy: false,
      proxyHostname: 'saved.proxy',
      enableSsl: false,
      sslPort: 7272,
    }),
  );
  expect(component.hasUnsavedChanges()).toBe(false);
});

it('preserves previously saved proxy sub-settings when disabling an already-enabled proxy', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(
    baseConfig({ useProxy: true, proxyType: 'Http', proxyHostname: 'corp.proxy', proxyPort: 8080 }),
  );
  vi.mocked(api.updateConfig).mockResolvedValue({ status: 'ok' });

  component = new SettingsView({ target: document.body, props: { subTab: 'general' } });
  await vi.waitFor(() =>
    expect([...document.querySelectorAll<HTMLInputElement>('input')].some((i) => i.value === 'corp.proxy')).toBe(true),
  );

  // Edit hostname, then disable proxy -> still dirty because useProxy changed from true to false
  const hostnameInput = findGroupControl<HTMLInputElement>('Hostname', 'input');
  hostnameInput.value = 'temp.proxy';
  hostnameInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();

  findGroupControl<HTMLElement>('Use Proxy', '[role="checkbox"]').click();
  await tick();
  expect(component.hasUnsavedChanges()).toBe(true);

  await expect(component.saveConfig()).resolves.toBe(true);
  expect(api.updateConfig).toHaveBeenCalledWith(
    expect.objectContaining({
      useProxy: false,
      proxyHostname: 'corp.proxy',
    }),
  );
});

it('treats omitted optional proxy fields as clean after toggling Use Proxy on and off', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(baseConfig());
  component = new SettingsView({ target: document.body, props: { subTab: 'general' } });
  await vi.waitFor(() =>
    expect([...document.querySelectorAll<HTMLInputElement>('input')].some((i) => i.value === '7171')).toBe(true),
  );

  const useProxyCheckbox = findGroupControl<HTMLElement>('Use Proxy', '[role="checkbox"]');
  useProxyCheckbox.click();
  await tick();
  expect(component.hasUnsavedChanges()).toBe(true);

  useProxyCheckbox.click();
  await tick();
  expect(component.hasUnsavedChanges()).toBe(false);
});

it('does not render editable config inputs before savedConfig loads or on load failure', async () => {
  let resolveConfig!: (cfg: AppConfig) => void;
  vi.mocked(api.getConfig).mockImplementation(
    () => new Promise((resolve) => { resolveConfig = resolve; }),
  );

  component = new SettingsView({ target: document.body, props: { subTab: 'general' } });
  await tick();
  expect(document.querySelector('[role="status"]')?.textContent).toContain('Loading settings');
  expect(document.querySelector('input')).toBeNull();
  expect(component.hasUnsavedChanges()).toBe(false);

  resolveConfig(baseConfig());
  await vi.waitFor(() => expect(findGroupControl<HTMLInputElement>('Port Number', 'input').value).toBe('7171'));

  component.$destroy();
  component = undefined;

  vi.mocked(api.getConfig).mockRejectedValue(new Error('Config unavailable'));
  component = new SettingsView({ target: document.body, props: { subTab: 'general' } });
  await vi.waitFor(() => expect(document.body.textContent).toContain('Config unavailable'));
  expect(document.querySelector('input')).toBeNull();
  expect(component.hasUnsavedChanges()).toBe(false);
});

it('preserves edits made while a save is in flight and saves the newer draft on a concurrent saveConfig call', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(baseConfig());
  const resolvers: Array<(value: { status: string }) => void> = [];
  vi.mocked(api.updateConfig).mockImplementation(
    () => new Promise((resolve) => { resolvers.push(resolve); }),
  );

  component = new SettingsView({ target: document.body, props: { subTab: 'general' } });
  await vi.waitFor(() => expect(findGroupControl<HTMLInputElement>('Port Number', 'input').value).toBe('7171'));

  const portInput = findGroupControl<HTMLInputElement>('Port Number', 'input');
  portInput.value = '7172';
  portInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();

  // Start initial toolbar save for 7172
  const firstSave = component.saveConfig();
  await vi.waitFor(() => expect(api.updateConfig).toHaveBeenCalledTimes(1));

  // Edit port to 7173 while 7172 is still in flight, then invoke saveConfig again (Save and leave)
  portInput.value = '7173';
  portInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  const secondSave = component.saveConfig();

  // Finish 7172 save -> live draft 7173 must survive and trigger a second save for 7173
  resolvers[0]({ status: 'ok' });
  await expect(firstSave).resolves.toBe(true);
  await vi.waitFor(() => expect(api.updateConfig).toHaveBeenCalledTimes(2));
  expect(portInput.value).toBe('7173');
  expect(api.updateConfig).toHaveBeenNthCalledWith(1, expect.objectContaining({ port: 7172 }));
  expect(api.updateConfig).toHaveBeenNthCalledWith(2, expect.objectContaining({ port: 7173 }));

  resolvers[1]({ status: 'ok' });
  await expect(secondSave).resolves.toBe(true);
  expect(component.hasUnsavedChanges()).toBe(false);
});

it('sends Http when Proxy is enabled over a stored empty proxyType and stays clean if disabled again', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(
    baseConfig({ useProxy: false, proxyType: '', proxyHostname: 'proxy.local', proxyPort: 8080 }),
  );
  vi.mocked(api.updateConfig).mockResolvedValue({ status: 'ok' });

  component = new SettingsView({ target: document.body, props: { subTab: 'general' } });
  await vi.waitFor(() => expect(findGroupControl<HTMLInputElement>('Port Number', 'input').value).toBe('7171'));

  const useProxyCheckbox = findGroupControl<HTMLElement>('Use Proxy', '[role="checkbox"]');
  useProxyCheckbox.click();
  await tick();
  expect(findGroupControl<HTMLSelectElement>('Proxy Type', 'select').value).toBe('Http');

  // Disabling again without saving returns to clean
  useProxyCheckbox.click();
  await tick();
  expect(component.hasUnsavedChanges()).toBe(false);

  // Re-enabling and saving sends proxyType: 'Http' matching the displayed select option
  useProxyCheckbox.click();
  await tick();
  await expect(component.saveConfig()).resolves.toBe(true);
  expect(api.updateConfig).toHaveBeenCalledWith(
    expect.objectContaining({
      useProxy: true,
      proxyType: 'Http',
    }),
  );
});

it('shows Delete Grace Period (Minutes) behind Advanced toggle and saves updates', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(baseConfig({ deleteGraceMinutes: 60 }));
  vi.mocked(api.updateConfig).mockResolvedValue({ status: 'ok' });

  component = new SettingsView({ target: document.body, props: { subTab: 'sync' } });
  await vi.waitFor(() =>
    expect(findGroupControl<HTMLInputElement>('Sync Interval (Hours)', 'input').value).toBe('4'),
  );

  // Hidden until Advanced is toggled on
  expect(
    [...document.querySelectorAll('.group')].some((g) =>
      g.textContent?.includes('Delete Grace Period (Minutes)'),
    ),
  ).toBe(false);

  const advancedBtn = [...document.querySelectorAll('button')].find((b) =>
    b.textContent?.includes('Advanced'),
  )!;
  advancedBtn.click();
  await tick();

  const graceInput = findGroupControl<HTMLInputElement>('Delete Grace Period (Minutes)', 'input');
  expect(graceInput.value).toBe('60');

  graceInput.value = '90';
  graceInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  expect(component.hasUnsavedChanges()).toBe(true);

  await expect(component.saveConfig()).resolves.toBe(true);
  expect(api.updateConfig).toHaveBeenCalledWith(
    expect.objectContaining({
      deleteGraceMinutes: 90,
    }),
  );
});

async function mountGeneralAdvancedSettings(overrides: Partial<AppConfig>) {
  vi.mocked(api.getConfig).mockResolvedValue(baseConfig(overrides));
  component = new SettingsView({ target: document.body, props: { subTab: 'general' } });
  await vi.waitFor(() => expect(findGroupControl<HTMLInputElement>('Port Number', 'input').value).toBe('7171'));

  const advancedBtn = [...document.querySelectorAll('button')].find((b) => b.textContent?.includes('Advanced'))!;
  advancedBtn.click();
  await tick();

  const findGroup = (labelText: string) =>
    [...document.querySelectorAll('.group')].find(
      (el) => el.querySelector('.label')?.textContent?.trim() === labelText,
    )!;
  return {
    mechanismGroup: findGroup('Mechanism'),
    automaticGroup: findGroup('Automatic'),
  };
}

it('renders Mechanism as read-only Built-in and allows toggling Automatic on direct installs', async () => {
  vi.mocked(api.updateConfig).mockResolvedValue({ status: 'ok' });
  const { mechanismGroup, automaticGroup } = await mountGeneralAdvancedSettings({
    updateMechanism: 'BuiltIn',
    updateAutomatically: false,
  });

  expect(mechanismGroup.querySelector('select')).toBeNull();
  const mechanismInput = mechanismGroup.querySelector<HTMLInputElement>('input')!;
  expect(mechanismInput.value).toBe('Built-in');
  expect(mechanismInput.readOnly).toBe(true);
  expect(mechanismInput.disabled).toBe(true);

  expect(automaticGroup.querySelector('.warningText')).toBeNull();
  const automaticCheckbox = automaticGroup.querySelector<HTMLElement>('[role="checkbox"]')!;
  expect(automaticCheckbox.getAttribute('aria-disabled')).toBe('false');
  expect(automaticCheckbox.getAttribute('aria-checked')).toBe('false');

  automaticCheckbox.click();
  await tick();
  expect(automaticCheckbox.getAttribute('aria-checked')).toBe('true');

  await expect(component!.saveConfig()).resolves.toBe(true);
  expect(api.updateConfig).toHaveBeenCalledWith(
    expect.objectContaining({ updateAutomatically: true }),
  );
  const submitted = vi.mocked(api.updateConfig).mock.calls[0][0];
  expect(submitted).not.toHaveProperty('updateMechanism');
});

it('renders Mechanism as read-only Docker, disables Automatic, and shows Docker warning in containers', async () => {
  const { mechanismGroup, automaticGroup } = await mountGeneralAdvancedSettings({
    updateMechanism: 'Docker',
    updateAutomatically: true,
  });

  expect(mechanismGroup.querySelector('select')).toBeNull();
  const mechanismInput = mechanismGroup.querySelector<HTMLInputElement>('input')!;
  expect(mechanismInput.value).toBe('Docker');
  expect(mechanismInput.readOnly).toBe(true);
  expect(mechanismInput.disabled).toBe(true);

  expect(automaticGroup.querySelector('.warningText')?.textContent).toContain('Docker');
  const automaticCheckbox = automaticGroup.querySelector<HTMLElement>('[role="checkbox"]')!;
  expect(automaticCheckbox.getAttribute('aria-disabled')).toBe('true');
  expect(automaticCheckbox.getAttribute('aria-checked')).toBe('false');

  automaticCheckbox.click();
  await tick();
  expect(automaticCheckbox.getAttribute('aria-checked')).toBe('false');
  expect(component!.hasUnsavedChanges()).toBe(false);
});

it('groups Sync settings cleanly, hides Matching Rules and Dry Run Mode behind Advanced, and warns on delete without unmonitor', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(baseConfig({ tagName: 'my-anilist', dryRunMode: false }));
  vi.mocked(api.updateConfig).mockResolvedValue({ status: 'ok' });

  component = new SettingsView({ target: document.body, props: { subTab: 'sync' } });
  await vi.waitFor(() =>
    expect(findGroupControl<HTMLInputElement>('Sync Interval (Hours)', 'input').value).toBe('4'),
  );

  // Default view: AniList & Sync + Cleanup Policy only (no empty Matching Rules, no Dry Run Mode)
  const legends = () => [...document.querySelectorAll('fieldset.fieldSet > legend')].map((el) => el.textContent?.trim());
  expect(legends()).toEqual(['AniList & Sync', 'Cleanup Policy']);
  expect(document.body.textContent).not.toContain('Dry Run Mode');
  expect(document.body.textContent).not.toContain('Date Tolerance (Days)');
  expect(document.body.textContent).not.toContain('Confidence Threshold');

  // Cleanup Policy mentions configured managed tag and pairs Unmonitor + Delete per trigger in consistent order
  const cleanupFieldSet = [...document.querySelectorAll('fieldset.fieldSet')].find(
    (el) => el.querySelector('legend')?.textContent?.trim() === 'Cleanup Policy',
  )!;
  expect(cleanupFieldSet.textContent).toContain('my-anilist');
  const cleanupLabels = [...cleanupFieldSet.querySelectorAll('.group .label')].map((el) => el.textContent?.trim());
  expect(cleanupLabels).toEqual([
    'Unmonitor Dropped',
    'Delete Dropped Files',
    'Unmonitor Completed',
    'Delete Completed Files',
    'Unmonitor Watched',
    'Delete Watched Files',
  ]);

  // Enabling Delete Dropped Files without Unmonitor Dropped shows a re-download warning
  const deleteDroppedGroup = [...cleanupFieldSet.querySelectorAll('.group')].find(
    (el) => el.querySelector('.label')?.textContent?.trim() === 'Delete Dropped Files',
  )!;
  expect(deleteDroppedGroup.querySelector('.warningText')).toBeNull();
  deleteDroppedGroup.querySelector<HTMLElement>('[role="checkbox"]')!.click();
  await tick();
  expect(deleteDroppedGroup.querySelector('.warningText')?.textContent).toMatch(/re-download/i);

  // Enabling Unmonitor Dropped clears the re-download warning
  findGroupControl<HTMLElement>('Unmonitor Dropped', '[role="checkbox"]').click();
  await tick();
  expect(deleteDroppedGroup.querySelector('.warningText')).toBeNull();

  // Toggling Advanced reveals Matching Rules fieldset and Dry Run Mode
  const advancedBtn = [...document.querySelectorAll('button')].find((b) => b.textContent?.includes('Advanced'))!;
  advancedBtn.click();
  await tick();
  expect(legends()).toEqual(['AniList & Sync', 'Cleanup Policy', 'Matching Rules']);
  expect(findGroupControl<HTMLInputElement>('Date Tolerance (Days)', 'input').value).toBe('14');
  expect(findGroupControl<HTMLInputElement>('Confidence Threshold', 'input').value).toBe('0.6');

  const dryRunCheckbox = findGroupControl<HTMLElement>('Dry Run Mode', '[role="checkbox"]');
  expect(dryRunCheckbox.getAttribute('aria-checked')).toBe('false');
  dryRunCheckbox.click();
  await tick();

  await expect(component.saveConfig()).resolves.toBe(true);
  expect(api.updateConfig).toHaveBeenCalledWith(
    expect.objectContaining({
      dryRunMode: true,
      unmonitorDropped: true,
      deleteDropped: true,
    }),
  );
});

it('removes Dropped from status pickers and enforces Completed mutual exclusion in Sync settings', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(baseConfig());
  vi.mocked(api.updateConfig).mockResolvedValue({ status: 'ok' });

  component = new SettingsView({ target: document.body, props: { subTab: 'sync' } });
  await vi.waitFor(() =>
    expect(findGroupControl<HTMLInputElement>('Sync Interval (Hours)', 'input').value).toBe('4'),
  );

  // Dropped checkbox must not be offered in Series or Movie status pickers
  expect(document.querySelector('input[value="DROPPED"]')).toBeNull();

  const completedCheckboxes = () => [...document.querySelectorAll<HTMLInputElement>('input[value="COMPLETED"]')];
  expect(completedCheckboxes()).toHaveLength(2);
  const unmonitorCompleted = () => findGroupControl<HTMLElement>('Unmonitor Completed', '[role="checkbox"]');
  const deleteCompleted = () => findGroupControl<HTMLElement>('Delete Completed Files', '[role="checkbox"]');

  // Selecting Completed in Series lists disables Unmonitor Completed and Delete Completed Files
  completedCheckboxes()[0].click();
  await tick();
  expect(unmonitorCompleted().getAttribute('aria-disabled')).toBe('true');
  expect(deleteCompleted().getAttribute('aria-disabled')).toBe('true');
  unmonitorCompleted().click();
  await tick();
  expect(unmonitorCompleted().getAttribute('aria-checked')).toBe('false');

  // Unchecking Completed re-enables Completed cleanup toggles
  completedCheckboxes()[0].click();
  await tick();
  expect(unmonitorCompleted().getAttribute('aria-disabled')).toBe('false');
  expect(deleteCompleted().getAttribute('aria-disabled')).toBe('false');

  // Enabling Unmonitor Completed disables Completed in both Series and Movie lists
  unmonitorCompleted().click();
  await tick();
  expect(completedCheckboxes().every((cb) => cb.disabled)).toBe(true);
});

it('allows untangling a legacy Completed conflict loaded from config and blocks saving until resolved', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(
    baseConfig({ aniListMovieStatus: 'CURRENT,COMPLETED', unmonitorCompleted: true }),
  );
  vi.mocked(api.updateConfig).mockResolvedValue({ status: 'ok' });

  component = new SettingsView({ target: document.body, props: { subTab: 'sync' } });
  await vi.waitFor(() =>
    expect(findGroupControl<HTMLInputElement>('Sync Interval (Hours)', 'input').value).toBe('4'),
  );

  const movieCompleted = document.querySelectorAll<HTMLInputElement>('input[value="COMPLETED"]')[1];
  const unmonitorCompleted = findGroupControl<HTMLElement>('Unmonitor Completed', '[role="checkbox"]');
  const deleteCompleted = findGroupControl<HTMLElement>('Delete Completed Files', '[role="checkbox"]');

  // Checked conflicting controls remain enabled so the user can uncheck either side; unchecked conflicting control is disabled
  expect(movieCompleted.checked).toBe(true);
  expect(movieCompleted.disabled).toBe(false);
  expect(unmonitorCompleted.getAttribute('aria-checked')).toBe('true');
  expect(unmonitorCompleted.getAttribute('aria-disabled')).toBe('false');
  expect(deleteCompleted.getAttribute('aria-disabled')).toBe('true');

  // Editing an unrelated field cannot save while conflict remains
  const intervalInput = findGroupControl<HTMLInputElement>('Sync Interval (Hours)', 'input');
  intervalInput.value = '6';
  intervalInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  await expect(component.saveConfig()).resolves.toBe(false);
  expect(api.updateConfig).not.toHaveBeenCalled();

  // Resolving by unchecking movie Completed allows saving
  movieCompleted.click();
  await tick();
  await expect(component.saveConfig()).resolves.toBe(true);
  expect(api.updateConfig).toHaveBeenCalledWith(
    expect.objectContaining({
      aniListMovieStatus: 'CURRENT',
      unmonitorCompleted: true,
      syncIntervalHours: 6,
    }),
  );
});

it('auto-loads Sonarr and Radarr options concurrently via cached endpoint and supports manual refresh', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(
    baseConfig({
      sonarrQualityProfileOverrides: { CN: 4 },
      radarrQualityProfileOverrides: { KR: 9 },
    }),
  );

  let resolveSonarr!: (value: { qualityProfiles: { id: number; name: string }[]; rootFolders: { id: number; path: string }[] }) => void;
  let resolveRadarr!: (value: { qualityProfiles: { id: number; name: string }[]; rootFolders: { id: number; path: string }[] }) => void;

  vi.mocked(api.getServarrOptions).mockImplementation((service) => {
    if (service === 'sonarr') {
      return new Promise((resolve) => { resolveSonarr = resolve; });
    }
    return new Promise((resolve) => { resolveRadarr = resolve; });
  });

  component = new SettingsView({ target: document.body, props: { subTab: 'servarr' } });

  // Both requests fire concurrently on tab open without clicking any button
  await vi.waitFor(() => expect(api.getServarrOptions).toHaveBeenCalledTimes(2));
  expect(api.getServarrOptions).toHaveBeenCalledWith('sonarr', false);
  expect(api.getServarrOptions).toHaveBeenCalledWith('radarr', false);
  expect(getOverrideProfileLabels('Sonarr')).toEqual(['Profile ID 4']);
  expect(getOverrideProfileLabels('Radarr')).toEqual(['Profile ID 9']);

  // Resolving Radarr first populates Radarr dropdowns and override names while Sonarr is still loading
  resolveRadarr({
    qualityProfiles: [{ id: 2, name: 'Movies HD' }, { id: 9, name: 'Korean Film' }],
    rootFolders: [{ id: 1, path: '/movies' }],
  });
  await vi.waitFor(() => expect(document.querySelector('select#radarr-settings-profile')).not.toBeNull());
  expect(document.querySelector('select#radarr-settings-folder')).not.toBeNull();
  expect(getOverrideProfileLabels('Radarr')).toEqual(['Korean Film']);
  expect(getOverrideProfileLabels('Sonarr')).toEqual(['Profile ID 4']);
  expect(document.querySelector('select#sonarr-settings-profile')).toBeNull();

  // Resolving Sonarr populates Sonarr dropdowns and updates Sonarr override label
  resolveSonarr({
    qualityProfiles: [{ id: 1, name: 'Anime HD' }, { id: 4, name: 'Donghua' }],
    rootFolders: [{ id: 1, path: '/tv' }],
  });
  await vi.waitFor(() => expect(document.querySelector('select#sonarr-settings-profile')).not.toBeNull());
  expect(document.querySelector('select#sonarr-settings-folder')).not.toBeNull();
  expect(getOverrideProfileLabels('Sonarr')).toEqual(['Donghua']);

  // Clicking Refresh bypasses backend TTL cache (refresh=true) and updates renamed profile labels
  vi.mocked(api.getServarrOptions).mockResolvedValueOnce({
    qualityProfiles: [{ id: 1, name: 'Anime 4K' }, { id: 4, name: 'Donghua 4K' }],
    rootFolders: [{ id: 1, path: '/tv-4k' }],
  });
  const refreshBtn = [...document.querySelectorAll('button')].find((b) =>
    b.textContent?.includes('Refresh Sonarr profiles and folders'),
  )!;
  refreshBtn.click();
  await vi.waitFor(() => expect(getOverrideProfileLabels('Sonarr')).toEqual(['Donghua 4K']));
  expect(api.getServarrOptions).toHaveBeenLastCalledWith('sonarr', true);

  // If a subsequent refresh no longer contains the saved profile ID, the label falls back to Profile ID <id>
  vi.mocked(api.getServarrOptions).mockResolvedValueOnce({
    qualityProfiles: [{ id: 1, name: 'Anime 4K' }],
    rootFolders: [{ id: 1, path: '/tv-4k' }],
  });
  refreshBtn.click();
  await vi.waitFor(() => expect(getOverrideProfileLabels('Sonarr')).toEqual(['Profile ID 4']));
});

it('handles per-service auto-load failure non-blockingly and restores manual entry when refresh fails', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(
    baseConfig({
      sonarrQualityProfileOverrides: { CN: 1 },
      radarrQualityProfileOverrides: { KR: 2 },
    }),
  );
  vi.mocked(api.getServarrOptions).mockImplementation(async (service) => {
    if (service === 'sonarr') {
      return {
        qualityProfiles: [{ id: 1, name: 'Anime HD' }],
        rootFolders: [{ id: 1, path: '/tv' }],
      };
    }
    throw new Error('Radarr unreachable');
  });

  component = new SettingsView({ target: document.body, props: { subTab: 'servarr' } });
  await vi.waitFor(() => expect(document.querySelector('select#sonarr-settings-profile')).not.toBeNull());
  await vi.waitFor(() => expect(document.body.textContent).toContain('Radarr unreachable'));

  // Radarr keeps fallback numeric/text inputs and displays error inline inside the Radarr section
  expect(document.querySelector('input#radarr-settings-profile')).not.toBeNull();
  expect(document.querySelector('input#radarr-settings-folder')).not.toBeNull();
  const radarrFieldSet = getServiceFieldSet('Radarr');
  expect(radarrFieldSet.textContent).toContain('Radarr unreachable');
  expect(getOverrideProfileLabels('Sonarr')).toEqual(['Anime HD']);
  expect(getOverrideProfileLabels('Radarr')).toEqual(['Profile ID 2']);

  // Manual retry on Radarr succeeds, clears the inline error, and resolves the override profile name
  vi.mocked(api.getServarrOptions).mockResolvedValueOnce({
    qualityProfiles: [{ id: 2, name: 'Movies HD' }],
    rootFolders: [{ id: 1, path: '/movies' }],
  });
  const retryBtn = [...radarrFieldSet.querySelectorAll('button')].find((b) =>
    b.textContent?.includes('Load Radarr profiles and folders'),
  )!;
  retryBtn.click();

  await vi.waitFor(() => expect(document.querySelector('select#radarr-settings-profile')).not.toBeNull());
  expect(radarrFieldSet.textContent).not.toContain('Radarr unreachable');
  expect(getOverrideProfileLabels('Radarr')).toEqual(['Movies HD']);

  // If a subsequent manual refresh on Sonarr fails, Sonarr clears cached dropdowns back to manual inputs while Radarr stays loaded
  vi.mocked(api.getServarrOptions).mockRejectedValueOnce(new Error('Sonarr offline'));
  const sonarrRefreshBtn = [...document.querySelectorAll('button')].find((b) =>
    b.textContent?.includes('Refresh Sonarr profiles and folders'),
  )!;
  sonarrRefreshBtn.click();

  await vi.waitFor(() => expect(document.querySelector('input#sonarr-settings-profile')).not.toBeNull());
  expect(document.querySelector('input#sonarr-settings-folder')).not.toBeNull();
  expect(document.body.textContent).toContain('Sonarr offline');
  expect(document.querySelector('select#radarr-settings-profile')).not.toBeNull();
  expect(getOverrideProfileLabels('Sonarr')).toEqual(['Profile ID 1']);
  expect(getOverrideProfileLabels('Radarr')).toEqual(['Movies HD']);
});

it('ignores stale in-flight responses on both URL edits and API-key-only edits', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(baseConfig({ radarrUrl: '', radarrApiKey: '' }));
  let resolveUrlStale!: (value: { qualityProfiles: { id: number; name: string }[]; rootFolders: { id: number; path: string }[] }) => void;
  vi.mocked(api.getServarrOptions).mockImplementationOnce(
    () => new Promise((resolve) => { resolveUrlStale = resolve; }),
  );

  component = new SettingsView({ target: document.body, props: { subTab: 'servarr' } });
  await vi.waitFor(() => expect(api.getServarrOptions).toHaveBeenCalledTimes(1));

  // Unconfigured Radarr should not trigger auto-load
  expect(api.getServarrOptions).toHaveBeenCalledWith('sonarr', false);

  // 1. Edit Sonarr API key only while auto-load is pending -> button re-enables immediately before settlement
  const sonarrKeyInput = document.querySelector<HTMLInputElement>('#sonarr-settings-key')!;
  sonarrKeyInput.value = 'new-sonarr-key';
  sonarrKeyInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();

  const findSonarrLoadBtn = () => [...document.querySelectorAll('button')].find((b) =>
    b.textContent?.includes('Load Sonarr profiles and folders'),
  )!;
  expect(findSonarrLoadBtn().disabled).toBe(false);

  // Late auto-load response must not populate controls
  resolveUrlStale({
    qualityProfiles: [{ id: 1, name: 'Stale Key Profile' }],
    rootFolders: [{ id: 1, path: '/stale-key' }],
  });
  await tick();
  await Promise.resolve();
  await tick();
  expect(document.querySelector('select#sonarr-settings-profile')).toBeNull();
  expect(document.body.textContent).not.toContain('Stale Key Profile');

  // 2. Trigger manual load with unsaved key (uses testServarr), then edit URL mid-flight
  let resolveManualStale!: (value: { qualityProfiles: { id: number; name: string }[]; rootFolders: { id: number; path: string }[] }) => void;
  vi.mocked(api.testServarr).mockImplementationOnce(
    () => new Promise((resolve) => { resolveManualStale = resolve; }),
  );
  findSonarrLoadBtn().click();
  await vi.waitFor(() => expect(api.testServarr).toHaveBeenCalledTimes(1));

  const sonarrUrlInput = document.querySelector<HTMLInputElement>('#sonarr-settings-url')!;
  sonarrUrlInput.value = 'http://sonarr.new:8989';
  sonarrUrlInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  expect(findSonarrLoadBtn().disabled).toBe(false);

  resolveManualStale({
    qualityProfiles: [{ id: 2, name: 'Stale URL Profile' }],
    rootFolders: [{ id: 1, path: '/stale-url' }],
  });
  await tick();
  await Promise.resolve();
  await tick();
  expect(document.querySelector('select#sonarr-settings-profile')).toBeNull();
  expect(document.body.textContent).not.toContain('Stale URL Profile');

  // Manual load for the edited URL + key succeeds via testServarr
  vi.mocked(api.testServarr).mockResolvedValueOnce({
    qualityProfiles: [{ id: 3, name: 'Fresh Profile' }],
    rootFolders: [{ id: 2, path: '/fresh' }],
  });
  findSonarrLoadBtn().click();
  await vi.waitFor(() => expect(document.querySelector('select#sonarr-settings-profile')).not.toBeNull());
  expect(document.body.textContent).toContain('Fresh Profile');
  expect(api.testServarr).toHaveBeenLastCalledWith('sonarr', 'http://sonarr.new:8989', 'new-sonarr-key');
});

it('explains saved blank Arr Tag Name and distinguishes unsaved draft tag edits on Sync tab', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(baseConfig({ tagName: '' }));

  component = new SettingsView({ target: document.body, props: { subTab: 'sync' } });
  await vi.waitFor(() =>
    expect(findGroupControl<HTMLInputElement>('Sync Interval (Hours)', 'input').value).toBe('4'),
  );

  const cleanupFieldSet = () => [...document.querySelectorAll('fieldset.fieldSet')].find(
    (el) => el.querySelector('legend')?.textContent?.trim() === 'Cleanup Policy',
  )!;
  expect(cleanupFieldSet().textContent).toMatch(/Arr Tag Name is currently blank/i);
  expect(cleanupFieldSet().textContent).toMatch(/inactive/i);
  expect(cleanupFieldSet().textContent).not.toContain('anilist-sync');

  // Unsaved clearing of a saved tag should state it becomes inactive only after saving
  component.$destroy();
  component = undefined;
  vi.mocked(api.getConfig).mockResolvedValue(baseConfig({ tagName: 'anilist-sync' }));
  component = new SettingsView({ target: document.body, props: { subTab: 'servarr' } });
  await vi.waitFor(() =>
    expect((document.querySelector('#sonarr-settings-url') as HTMLInputElement | null)?.value).toBe('http://localhost:8989'),
  );

  const tagInput = findGroupControl<HTMLInputElement>('Arr Tag Name', 'input');
  tagInput.value = '';
  tagInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();

  component.$set({ subTab: 'sync' });
  await tick();
  expect(cleanupFieldSet().textContent).toMatch(/unsaved draft/i);
  expect(cleanupFieldSet().textContent).toMatch(/once saved/i);
  expect(cleanupFieldSet().textContent).toContain('anilist-sync');
});

it('re-attempts auto-load for saved services missing options on tab return without auto-loading unsaved URL edits', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(baseConfig());
  vi.mocked(api.getServarrOptions)
    .mockResolvedValueOnce({
      qualityProfiles: [{ id: 1, name: 'Anime HD' }],
      rootFolders: [{ id: 1, path: '/tv' }],
    })
    .mockRejectedValueOnce(new Error('Radarr offline'))
    .mockResolvedValueOnce({
      qualityProfiles: [{ id: 2, name: 'Movies HD' }],
      rootFolders: [{ id: 1, path: '/movies' }],
    });

  component = new SettingsView({ target: document.body, props: { subTab: 'servarr' } });
  await vi.waitFor(() => expect(document.querySelector('select#sonarr-settings-profile')).not.toBeNull());
  await vi.waitFor(() => expect(document.body.textContent).toContain('Radarr offline'));
  expect(api.getServarrOptions).toHaveBeenCalledTimes(2);

  // Edit Sonarr URL without saving (leaving masked API key), switch away, and return
  const sonarrUrlInput = document.querySelector<HTMLInputElement>('#sonarr-settings-url')!;
  sonarrUrlInput.value = 'http://unsaved-sonarr:8989';
  sonarrUrlInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();

  component.$set({ subTab: 'sync' });
  await tick();
  component.$set({ subTab: 'servarr' });
  await vi.waitFor(() => expect(document.querySelector('select#radarr-settings-profile')).not.toBeNull());

  // Radarr (saved URL/key, missing options) auto-loaded again; unsaved Sonarr URL did NOT trigger auto-load or error
  expect(api.getServarrOptions).toHaveBeenCalledTimes(3);
  expect(api.getServarrOptions).toHaveBeenNthCalledWith(3, 'radarr', false);
  expect(api.testServarr).not.toHaveBeenCalled();
  const sonarrFieldSet = [...document.querySelectorAll('fieldset.fieldSet')].find(
    (el) => el.querySelector('legend')?.textContent?.trim() === 'Sonarr',
  )!;
  expect(sonarrFieldSet.querySelector('.errorMessage')).toBeNull();
});

it('does not silently add Watching when editing a legacy Dropped-only list selection', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(baseConfig({ aniListTvStatus: 'DROPPED' }));
  vi.mocked(api.updateConfig).mockResolvedValue({ status: 'ok' });

  component = new SettingsView({ target: document.body, props: { subTab: 'sync' } });
  await vi.waitFor(() =>
    expect(findGroupControl<HTMLInputElement>('Sync Interval (Hours)', 'input').value).toBe('4'),
  );

  const seriesGroup = [...document.querySelectorAll('.group')].find(
    (el) => el.querySelector('.label')?.textContent?.trim() === 'Series lists',
  )!;
  const watchingCheckbox = seriesGroup.querySelector<HTMLInputElement>('input[value="CURRENT"]')!;
  const planningCheckbox = seriesGroup.querySelector<HTMLInputElement>('input[value="PLANNING"]')!;

  // Neither Watching nor Planning is falsely shown as checked for a legacy Dropped-only config
  expect(watchingCheckbox.checked).toBe(false);
  expect(planningCheckbox.checked).toBe(false);

  planningCheckbox.click();
  await tick();
  await expect(component.saveConfig()).resolves.toBe(true);
  expect(api.updateConfig).toHaveBeenCalledWith(
    expect.objectContaining({
      aniListTvStatus: 'PLANNING',
    }),
  );
});

it('exposes Console Log Level and Log Rotate under Advanced settings and submits them on save', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(
    baseConfig({
      logLevel: 'Info',
      consoleLogLevel: 'Info',
      logSizeLimit: 1,
      logRotate: 5,
    }),
  );
  vi.mocked(api.updateConfig).mockResolvedValue({ status: 'ok', restartRequired: false });

  component = new SettingsView({ target: document.body, props: { subTab: 'general' } });
  await vi.waitFor(() =>
    expect(findGroupControl<HTMLSelectElement>('Log Level', 'select').value).toBe('Info'),
  );

  // Hidden before toggling Advanced
  expect(document.body.textContent).not.toContain('Console Log Level');
  expect(document.body.textContent).not.toContain('Log Rotate');

  const advancedBtn = [...document.querySelectorAll('button')].find((b) =>
    b.textContent?.includes('Advanced'),
  )!;
  advancedBtn.click();
  await tick();

  const consoleSelect = findGroupControl<HTMLSelectElement>('Console Log Level', 'select');
  const rotateInput = findGroupControl<HTMLInputElement>('Log Rotate', 'input');
  const sizeInput = findGroupControl<HTMLInputElement>('Log Size Limit', 'input');
  expect(consoleSelect.id).toBe('logging-console-level');
  expect(document.querySelector('label[for="logging-console-level"]')?.textContent?.trim()).toBe('Console Log Level');
  expect(rotateInput.id).toBe('logging-log-rotate');
  expect(document.querySelector('label[for="logging-log-rotate"]')?.textContent?.trim()).toBe('Log Rotate');
  expect(sizeInput.id).toBe('logging-size-limit');
  expect(document.querySelector('label[for="logging-size-limit"]')?.textContent?.trim()).toBe('Log Size Limit');
  expect(consoleSelect.value).toBe('Info');
  expect(rotateInput.value).toBe('5');

  consoleSelect.value = 'Debug';
  consoleSelect.dispatchEvent(new Event('change', { bubbles: true }));
  rotateInput.value = '0';
  rotateInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();

  await expect(component.saveConfig()).resolves.toBe(true);
  expect(api.updateConfig).toHaveBeenCalledWith(
    expect.objectContaining({
      consoleLogLevel: 'Debug',
      logRotate: 0,
    }),
  );
});

it('scrolls notification modal back to top when test surfaces an error or success alert', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(baseConfig());
  vi.mocked(api.getNotifications).mockResolvedValue([]);
  vi.mocked(api.testNotificationPayload).mockRejectedValueOnce(
    new Error('Webhook authentication failed (HTTP 401)'),
  );

  component = new SettingsView({ target: document.body, props: { subTab: 'connect' } });
  await vi.waitFor(() => expect(api.getNotifications).toHaveBeenCalledTimes(1));

  const addBtn = [...document.querySelectorAll('button')].find((b) =>
    b.textContent?.includes('Add Notification Connection'),
  )!;
  addBtn.click();
  await tick();

  const webhookCard = [...document.querySelectorAll('button')].find((b) =>
    b.textContent?.trim().startsWith('Webhook'),
  )!;
  webhookCard.click();
  await tick();

  const urlInput = document.querySelector<HTMLInputElement>('input[placeholder="https://example.com/webhook"]')!;
  urlInput.value = 'https://example.com/hook';
  urlInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();

  const modalBody = document.querySelector<HTMLElement>('.modalBody')!;
  modalBody.scrollTop = 320;

  const testBtn = [...document.querySelectorAll('button')].find((b) =>
    b.textContent?.trim() === 'Test',
  )!;
  testBtn.click();

  await vi.waitFor(() =>
    expect(document.body.textContent).toContain('Webhook authentication failed (HTTP 401)'),
  );
  await tick();
  expect(modalBody.scrollTop).toBe(0);
});

it('shows per-field unsaved-change indicators on edit and clears them on revert, reset, and save without switching tabs', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(baseConfig({ port: 7171, urlBase: '', useProxy: false }));
  vi.mocked(api.updateConfig).mockResolvedValue({ status: 'ok' });

  component = new SettingsView({ target: document.body, props: { subTab: 'general' } });
  await vi.waitFor(() =>
    expect(findGroupControl<HTMLInputElement>('Port Number', 'input').value).toBe('7171'),
  );

  // Clean initial state
  expect(hasGroupDirtyIndicator('Port Number')).toBe(false);
  expect(hasGroupDirtyIndicator('URL Base')).toBe(false);
  expect(hasGroupDirtyIndicator('Use Proxy')).toBe(false);

  // Edit Port Number -> dirty indicator appears immediately only for Port Number
  const portInput = findGroupControl<HTMLInputElement>('Port Number', 'input');
  portInput.value = '7172';
  portInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  expect(hasGroupDirtyIndicator('Port Number')).toBe(true);
  expect(hasGroupDirtyIndicator('URL Base')).toBe(false);

  // Revert Port Number back to saved value -> dirty indicator clears immediately
  portInput.value = '7171';
  portInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  expect(hasGroupDirtyIndicator('Port Number')).toBe(false);

  // Edit multiple fields -> each edited field shows dirty indicator; Reset clears all without switching tabs
  portInput.value = '7173';
  portInput.dispatchEvent(new Event('input', { bubbles: true }));
  const urlBaseInput = findGroupControl<HTMLInputElement>('URL Base', 'input');
  urlBaseInput.value = '/anilist-sync';
  urlBaseInput.dispatchEvent(new Event('input', { bubbles: true }));
  const useProxyCheckbox = findGroupControl<HTMLElement>('Use Proxy', '[role="checkbox"]');
  useProxyCheckbox.click();
  await tick();
  expect(hasGroupDirtyIndicator('Port Number')).toBe(true);
  expect(hasGroupDirtyIndicator('URL Base')).toBe(true);
  expect(hasGroupDirtyIndicator('Use Proxy')).toBe(true);

  const resetBtn = [...document.querySelectorAll('button')].find((b) => b.textContent?.trim() === 'Reset')!;
  resetBtn.click();
  await tick();
  expect(hasGroupDirtyIndicator('Port Number')).toBe(false);
  expect(hasGroupDirtyIndicator('URL Base')).toBe(false);
  expect(hasGroupDirtyIndicator('Use Proxy')).toBe(false);
  expect(document.querySelector('[title="Field has unsaved changes"]')).toBeNull();

  // Edit and save -> dirty indicator clears immediately on save without switching tabs
  portInput.value = '7174';
  portInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  expect(hasGroupDirtyIndicator('Port Number')).toBe(true);

  const saveBtn = [...document.querySelectorAll('button')].find((b) => b.textContent?.includes('Save Changes'))!;
  saveBtn.click();
  await vi.waitFor(() => expect(api.updateConfig).toHaveBeenCalledTimes(1));
  await tick();
  expect(hasGroupDirtyIndicator('Port Number')).toBe(false);
  expect(document.querySelector('[title="Field has unsaved changes"]')).toBeNull();

  // Password and Password Confirmation show dirty indicators on input and clear on revert, reset, and save
  expect(hasGroupDirtyIndicator('Password')).toBe(false);
  const passwordInput = document.querySelector<HTMLInputElement>('input[placeholder="New password"]')!;
  passwordInput.value = 'secret-1';
  passwordInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  expect(hasGroupDirtyIndicator('Password')).toBe(true);
  expect(hasGroupDirtyIndicator('Password Confirmation')).toBe(false);

  const confirmInput = document.querySelector<HTMLInputElement>('input[placeholder="Confirm new password"]')!;
  confirmInput.value = 'secret-1';
  confirmInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  expect(hasGroupDirtyIndicator('Password')).toBe(true);
  expect(hasGroupDirtyIndicator('Password Confirmation')).toBe(true);

  // Clearing Password alone clears its dot while Confirmation stays dirty
  passwordInput.value = '';
  passwordInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  expect(hasGroupDirtyIndicator('Password')).toBe(false);
  expect(hasGroupDirtyIndicator('Password Confirmation')).toBe(true);

  // Reset clears password fields and dirty indicators
  const resetPasswordBtn = [...document.querySelectorAll('button')].find((b) => b.textContent?.trim() === 'Reset')!;
  resetPasswordBtn.click();
  await tick();
  expect(hasGroupDirtyIndicator('Password')).toBe(false);
  expect(document.querySelector('[title="Field has unsaved changes"]')).toBeNull();

  // Enter matching password and save -> clears dirty indicators without switching tabs
  passwordInput.value = 'secret-2';
  passwordInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  const confirmInput2 = document.querySelector<HTMLInputElement>('input[placeholder="Confirm new password"]')!;
  confirmInput2.value = 'secret-2';
  confirmInput2.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  expect(hasGroupDirtyIndicator('Password')).toBe(true);
  expect(hasGroupDirtyIndicator('Password Confirmation')).toBe(true);

  const savePasswordBtn = [...document.querySelectorAll('button')].find((b) => b.textContent?.includes('Save Changes'))!;
  savePasswordBtn.click();
  await vi.waitFor(() => expect(api.updateConfig).toHaveBeenCalledTimes(2));
  await tick();
  expect(hasGroupDirtyIndicator('Password')).toBe(false);
  expect(document.querySelector('[title="Field has unsaved changes"]')).toBeNull();
});

it('updates per-field dirty indicators for Country Profile Overrides and Servarr fields on edit, revert, reset, and save', async () => {
  vi.mocked(api.getConfig).mockResolvedValue(
    baseConfig({ sonarrQualityProfileOverrides: { TW: 4 }, radarrQualityProfileOverrides: {} }),
  );
  vi.mocked(api.getServarrOptions).mockResolvedValue({
    qualityProfiles: [
      { id: 1, name: 'Anime (JP)' },
      { id: 4, name: 'Donghua' },
      { id: 5, name: 'Korean' },
    ],
    rootFolders: [{ id: 1, path: '/tv' }],
  });
  vi.mocked(api.updateConfig).mockResolvedValue({ status: 'ok' });

  component = new SettingsView({ target: document.body, props: { subTab: 'servarr' } });
  await vi.waitFor(() => expect(document.querySelector('#sonarr-override-profile')?.tagName).toBe('SELECT'));

  const sonarrFieldSet = getServiceFieldSet('Sonarr');
  const radarrFieldSet = getServiceFieldSet('Radarr');

  // Clean initial state
  expect(hasGroupDirtyIndicator('Country Profile Overrides', sonarrFieldSet)).toBe(false);
  expect(hasGroupDirtyIndicator('Country Profile Overrides', radarrFieldSet)).toBe(false);
  expect(hasGroupDirtyIndicator('Arr Tag Name')).toBe(false);

  // Add Sonarr override -> Sonarr dirty indicator appears immediately, Radarr stays clean
  const countryInput = document.querySelector<HTMLInputElement>('#sonarr-override-country')!;
  countryInput.value = 'CN';
  countryInput.dispatchEvent(new Event('input', { bubbles: true }));
  const profileSelect = document.querySelector<HTMLSelectElement>('#sonarr-override-profile')!;
  profileSelect.value = '4';
  profileSelect.dispatchEvent(new Event('change', { bubbles: true }));
  await tick();
  document.querySelector<HTMLButtonElement>('[aria-label="Add Sonarr country override"]')!.click();
  await tick();
  expect(hasGroupDirtyIndicator('Country Profile Overrides', sonarrFieldSet)).toBe(true);
  expect(hasGroupDirtyIndicator('Country Profile Overrides', radarrFieldSet)).toBe(false);

  // Remove the added CN override -> reverts to saved { TW: 4 } and clears dirty indicator immediately
  document.querySelector<HTMLButtonElement>('[aria-label="Remove Sonarr override CN"]')!.click();
  await tick();
  expect(hasGroupDirtyIndicator('Country Profile Overrides', sonarrFieldSet)).toBe(false);

  // Edit existing TW override and Arr Tag Name -> both show dirty indicator; Reset clears both
  document.querySelector<HTMLButtonElement>('[aria-label="Edit Sonarr override TW"]')!.click();
  await tick();
  const editProfile = document.querySelector<HTMLSelectElement>('#sonarr-edit-override-profile')!;
  editProfile.value = '5';
  editProfile.dispatchEvent(new Event('change', { bubbles: true }));
  document.querySelector<HTMLButtonElement>('[aria-label="Save Sonarr override edit"]')!.click();
  const tagInput = findGroupControl<HTMLInputElement>('Arr Tag Name', 'input');
  tagInput.value = 'custom-tag';
  tagInput.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
  expect(hasGroupDirtyIndicator('Country Profile Overrides', sonarrFieldSet)).toBe(true);
  expect(hasGroupDirtyIndicator('Arr Tag Name')).toBe(true);

  const resetBtn = [...document.querySelectorAll('button')].find((b) => b.textContent?.trim() === 'Reset')!;
  resetBtn.click();
  await tick();
  expect(hasGroupDirtyIndicator('Country Profile Overrides', sonarrFieldSet)).toBe(false);
  expect(hasGroupDirtyIndicator('Arr Tag Name')).toBe(false);

  // Add KR override and save -> dirty indicator appears then clears on save without switching tabs
  countryInput.value = 'KR';
  countryInput.dispatchEvent(new Event('input', { bubbles: true }));
  profileSelect.value = '5';
  profileSelect.dispatchEvent(new Event('change', { bubbles: true }));
  await tick();
  document.querySelector<HTMLButtonElement>('[aria-label="Add Sonarr country override"]')!.click();
  await tick();
  expect(hasGroupDirtyIndicator('Country Profile Overrides', sonarrFieldSet)).toBe(true);

  const saveBtn = [...document.querySelectorAll('button')].find((b) => b.textContent?.includes('Save Changes'))!;
  saveBtn.click();
  await vi.waitFor(() => expect(api.updateConfig).toHaveBeenCalledTimes(1));
  await tick();
  expect(hasGroupDirtyIndicator('Country Profile Overrides', sonarrFieldSet)).toBe(false);
});
