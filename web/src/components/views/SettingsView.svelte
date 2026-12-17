<script lang="ts">
  import { onDestroy, onMount, tick } from "svelte";
  import {
    Save,
    Sliders,
    Copy,
    Plus,
    Edit,
    Trash2,
    Send,
    RefreshCw,
    Folder,
    Webhook,
    ArrowLeft,
  } from "lucide-svelte";
  import PageToolbar from "../layout/PageToolbar.svelte";
  import PageToolbarButton from "../layout/PageToolbarButton.svelte";
  import PageContentFooter from "../layout/PageContentFooter.svelte";
  import FieldSet from "../common/FieldSet.svelte";
  import FormGroup from "../common/FormGroup.svelte";
  import Button from "../common/Button.svelte";
  import CheckInput from "../common/CheckInput.svelte";
  import Modal from "../common/Modal.svelte";
  import FolderBrowserModal from "../common/FolderBrowserModal.svelte";
  import Alert from "../common/Alert.svelte";
  import Label from "../common/Label.svelte";
  import AniListStatusPicker, { hasListStatus } from "./AniListStatusPicker.svelte";
  import CountryProfileOverrides from "./CountryProfileOverrides.svelte";
  import { api } from "../../lib/api";
  import type { AppConfig, NotificationItem, ServarrConnectionOptions } from "../../lib/types";

  export let subTab: "general" | "sync" | "servarr" | "connect" = "general";
  export let openOnboarding: ((config: AppConfig) => void) | undefined = undefined;

  const servarrServices = [
    { kind: "sonarr", name: "Sonarr", versions: "v3/v4", port: 8989, url: "sonarrUrl", key: "sonarrApiKey",
      profile: "sonarrQualityProfileId", overrides: "sonarrQualityProfileOverrides", folder: "sonarrRootFolderPath", monitor: "sonarrMonitorOnAdd", search: "sonarrSearchOnAdd" },
    { kind: "radarr", name: "Radarr", versions: "v3/v4/v5", port: 7878, url: "radarrUrl", key: "radarrApiKey",
      profile: "radarrQualityProfileId", overrides: "radarrQualityProfileOverrides", folder: "radarrRootFolderPath", monitor: "radarrMonitorOnAdd", search: "radarrSearchOnAdd" },
  ] as const;
  type ServarrService = (typeof servarrServices)[number];

  interface ServarrLoadState {
    options?: ServarrConnectionOptions;
    loading: boolean;
    error?: string;
    requestId: number;
  }

  function createServarrLoadState(requestId = 0): ServarrLoadState {
    return { loading: false, requestId };
  }

  let servarrState: Record<ServarrService["kind"], ServarrLoadState> = {
    sonarr: createServarrLoadState(),
    radarr: createServarrLoadState(),
  };
  let wasServarrTab = false;
  let overridesResetToken = 0;

  let savedConfig: AppConfig | null = null;
  let formConfig: Partial<AppConfig> = {};
  let notifications: NotificationItem[] = [];

  let formPassword = "";
  let formPasswordConfirm = "";

  let showAdvanced = false;
  let loading = true;
  let saving = false;
  let errorMsg = "";
  let successMsg = "";

  // Notifications modal state
  let isNotifModalOpen = false;
  let isFolderBrowserOpen = false;
  let notifModalStep: "select" | "edit" = "select";
  let editingNotif: Partial<NotificationItem> | null = null;
  let notifName = "";
  let notifType: "DISCORD" | "WEBHOOK" = "DISCORD";
  let notifOnAdded = true;
  let notifOnReview = true;
  let notifOnError = true;
  let notifOnComplete = false;
  let notifOnUpdate = true;
  let notifWebhookUrl = "";
  let notifTesting = false;
  let notifSaving = false;
  let notifTestMsg = "";
  let notifError = "";
  let notifModalBodyEl: HTMLDivElement | null = null;

  async function scrollNotifModalTop() {
    await tick();
    const scroller = notifModalBodyEl?.parentElement;
    if (scroller) {
      scroller.scrollTop = 0;
    }
  }

  $: if (isNotifModalOpen && (notifError || notifTestMsg)) {
    void scrollNotifModalTop();
  }

  $: notifModalTitle = editingNotif
    ? `Edit Notification - ${editingNotif.name || (notifType === "DISCORD" ? "Discord" : "Webhook")}`
    : notifModalStep === "select"
      ? "Add Notification"
      : `Add Notification - ${notifType === "DISCORD" ? "Discord" : "Webhook"}`;

  const conditionalFieldGroups: ReadonlyArray<{
    toggle: keyof AppConfig;
    fields: ReadonlyArray<keyof AppConfig>;
  }> = [
    {
      toggle: "enableSsl",
      fields: ["sslPort"],
    },
    {
      toggle: "useProxy",
      fields: [
        "proxyType",
        "proxyHostname",
        "proxyPort",
        "proxyUsername",
        "proxyPassword",
        "proxyIgnoredAddresses",
        "proxyBypassLocalAddresses",
      ],
    },
  ];

  function copyOrDeleteField(
    target: Partial<AppConfig>,
    source: AppConfig,
    field: keyof AppConfig,
  ) {
    if (field in source) {
      (target as Record<string, unknown>)[field] = source[field];
    } else {
      delete target[field];
    }
  }

  function projectEffectiveConfig(
    form: Partial<AppConfig>,
    saved: AppConfig,
  ): Partial<AppConfig> {
    const effective: Partial<AppConfig> = { ...saved, ...form };
    for (const group of conditionalFieldGroups) {
      const formEnabled = Boolean(form[group.toggle]);
      const savedEnabled = Boolean(saved[group.toggle]);
      if (formEnabled === savedEnabled) {
        copyOrDeleteField(effective, saved, group.toggle);
      }
      if (!formEnabled) {
        for (const field of group.fields) {
          copyOrDeleteField(effective, saved, field);
        }
      }
    }
    if (Boolean(form.useProxy) && !effective.proxyType) {
      effective.proxyType = "Http";
    }
    return effective;
  }

  function computePendingChanges(
    saved: AppConfig | null,
    form: Partial<AppConfig>,
    password: string,
    passwordConfirm: string,
  ): boolean {
    return (
      (saved
        ? JSON.stringify(saved) !== JSON.stringify(projectEffectiveConfig(form, saved))
        : false) ||
      Boolean(password) ||
      Boolean(passwordConfirm)
    );
  }

  export function hasUnsavedChanges(): boolean {
    return computePendingChanges(
      savedConfig,
      formConfig,
      formPassword,
      formPasswordConfirm,
    );
  }

  $: hasPendingChanges = computePendingChanges(
    savedConfig,
    formConfig,
    formPassword,
    formPasswordConfirm,
  );

  let beforeUnloadRegistered = false;

  function handleBeforeUnload(event: BeforeUnloadEvent) {
    event.preventDefault();
    event.returnValue = "";
  }

  function syncBeforeUnload(active: boolean) {
    if (typeof window === "undefined") return;
    if (active && !beforeUnloadRegistered) {
      window.addEventListener("beforeunload", handleBeforeUnload);
      beforeUnloadRegistered = true;
    } else if (!active && beforeUnloadRegistered) {
      window.removeEventListener("beforeunload", handleBeforeUnload);
      beforeUnloadRegistered = false;
    }
  }

  $: syncBeforeUnload(hasPendingChanges);

  onDestroy(() => {
    syncBeforeUnload(false);
  });

  function computeDirtyFields(
    saved: AppConfig | null,
    form: Partial<AppConfig>,
  ): Set<keyof AppConfig> {
    const dirty = new Set<keyof AppConfig>();
    if (!saved) return dirty;
    const effective = projectEffectiveConfig(form, saved);
    const keys = new Set<keyof AppConfig>([
      ...(Object.keys(saved) as (keyof AppConfig)[]),
      ...(Object.keys(effective) as (keyof AppConfig)[]),
    ]);
    for (const key of keys) {
      if (JSON.stringify(saved[key]) !== JSON.stringify(effective[key])) {
        dirty.add(key);
      }
    }
    return dirty;
  }

  $: dirtyFields = computeDirtyFields(savedConfig, formConfig);

  function normalizeOverridesMap(raw?: Record<string, number>): Record<string, number> {
    if (!raw) return {};
    const entries = Object.entries(raw)
      .map(([country, id]) => [country.trim().toUpperCase(), id] as const)
      .sort(([a], [b]) => a.localeCompare(b));
    return Object.fromEntries(entries);
  }

  let notifRequestId = 0;
  let notifLoadError = "";

  async function loadNotifications() {
    const requestId = ++notifRequestId;
    try {
      const result = await api.getNotifications();
      if (requestId === notifRequestId) {
        notifications = result;
        if (notifLoadError && errorMsg === notifLoadError) {
          errorMsg = "";
        }
        notifLoadError = "";
      }
    } catch (e: any) {
      if (requestId === notifRequestId) {
        notifLoadError = e.message || "Failed to load notifications";
        errorMsg = notifLoadError;
      }
    }
  }

  $: if (subTab === "connect") {
    loadNotifications();
  }

  async function loadConfig() {
    loading = true;
    errorMsg = "";
    servarrState = {
      sonarr: createServarrLoadState(servarrState.sonarr.requestId + 1),
      radarr: createServarrLoadState(servarrState.radarr.requestId + 1),
    };
    try {
      const loaded = await api.getConfig();
      savedConfig = {
        ...loaded,
        sonarrQualityProfileOverrides: normalizeOverridesMap(loaded.sonarrQualityProfileOverrides),
        radarrQualityProfileOverrides: normalizeOverridesMap(loaded.radarrQualityProfileOverrides),
      };
      formConfig = JSON.parse(JSON.stringify(savedConfig));
    } catch (e: any) {
      errorMsg = e.message || "Failed to load configuration";
    } finally {
      loading = false;
    }
  }

  function patchServarrState(kind: ServarrService["kind"], patch: Partial<ServarrLoadState>) {
    servarrState = {
      ...servarrState,
      [kind]: { ...servarrState[kind], ...patch },
    };
  }

  function clearServarrOptions(kind: ServarrService["kind"]) {
    patchServarrState(kind, {
      requestId: servarrState[kind].requestId + 1,
      loading: false,
      options: undefined,
      error: undefined,
    });
  }

  function usesSavedServarrCredentials(service: ServarrService): boolean {
    if (!savedConfig) return false;
    const url = formConfig[service.url]?.trim() ?? "";
    const key = formConfig[service.key]?.trim() ?? "";
    const savedUrl = savedConfig[service.url]?.trim() ?? "";
    const savedKey = savedConfig[service.key]?.trim() ?? "";
    return Boolean(url && key && url === savedUrl && key === savedKey);
  }

  async function loadServarrOptions(service: ServarrService, refresh = false) {
    const url = formConfig[service.url]?.trim() ?? "";
    const key = formConfig[service.key]?.trim() ?? "";
    if (!url) return;

    const useSavedEndpoint = usesSavedServarrCredentials(service);
    const requestId = servarrState[service.kind].requestId + 1;
    patchServarrState(service.kind, { requestId, loading: true, error: undefined });

    const isCurrent = () =>
      requestId === servarrState[service.kind].requestId &&
      (formConfig[service.url]?.trim() ?? "") === url &&
      (formConfig[service.key]?.trim() ?? "") === key;

    try {
      const options = useSavedEndpoint
        ? await api.getServarrOptions(service.kind, refresh)
        : await api.testServarr(service.kind, url, key === "******" ? "" : key);
      if (isCurrent() && options) {
        patchServarrState(service.kind, { options });
      }
    } catch (err) {
      if (isCurrent()) {
        patchServarrState(service.kind, {
          options: undefined,
          error: err instanceof Error ? err.message : `Could not load ${service.name} options.`,
        });
      }
    } finally {
      if (requestId === servarrState[service.kind].requestId) {
        patchServarrState(service.kind, { loading: false });
      }
    }
  }

  function autoLoadSavedServarr() {
    if (!savedConfig) return;
    for (const service of servarrServices) {
      const state = servarrState[service.kind];
      if (state.options || state.loading) continue;
      if (usesSavedServarrCredentials(service)) {
        void loadServarrOptions(service, false);
      }
    }
  }

  $: {
    const onServarrTab = subTab === "servarr" && Boolean(savedConfig);
    if (onServarrTab && !wasServarrTab) {
      wasServarrTab = true;
      autoLoadSavedServarr();
    } else if (!onServarrTab) {
      wasServarrTab = false;
    }
  }

  const completedConflictMessage =
    "Completed cannot be selected in Series or Movie lists while Unmonitor Completed or Delete Completed Files is enabled.";

  $: completedListSelected =
    hasListStatus(formConfig.aniListTvStatus, "COMPLETED") ||
    hasListStatus(formConfig.aniListMovieStatus, "COMPLETED");
  $: completedCleanupEnabled = Boolean(
    formConfig.unmonitorCompleted || formConfig.deleteCompleted,
  );
  $: hasCompletedConflict = completedListSelected && completedCleanupEnabled;
  $: completedDisabledStatuses = completedCleanupEnabled
    ? { COMPLETED: completedConflictMessage }
    : {};
  $: savedTagName = savedConfig?.tagName?.trim() ?? "";
  $: configuredTagName = formConfig.tagName?.trim() ?? "";
  $: tagNameDirty = Boolean(savedConfig) && savedTagName !== configuredTagName;

  let activeSavePromise: Promise<boolean> | null = null;

  export async function saveConfig(): Promise<boolean> {
    while (activeSavePromise) {
      const ok = await activeSavePromise;
      if (!ok) return false;
      if (!hasUnsavedChanges()) return true;
    }
    if (!hasUnsavedChanges()) return false;
    if (formPassword || formPasswordConfirm) {
      if (formPassword !== formPasswordConfirm) {
        errorMsg = "Passwords do not match";
        return false;
      }
    }
    if (hasCompletedConflict) {
      errorMsg = completedConflictMessage;
      return false;
    }
    saving = true;
    errorMsg = "";
    successMsg = "";
    const submittedEffective = savedConfig
      ? projectEffectiveConfig(formConfig, savedConfig)
      : { ...formConfig };
    const submittedEffectiveJson = JSON.stringify(submittedEffective);
    const submittedFormJson = JSON.stringify(formConfig);
    const submittedPassword = formPassword;
    const submittedPasswordConfirm = formPasswordConfirm;

    activeSavePromise = (async () => {
      try {
        const payload: Partial<AppConfig> = { ...submittedEffective };
        delete payload.wizardCompleted;
        delete payload.updateMechanism;
        if (!isBuiltInUpdateMechanism) {
          payload.updateAutomatically = false;
        }
        if (submittedPassword) {
          payload.password = submittedPassword;
        }
        const res = await api.updateConfig(payload);
        savedConfig = JSON.parse(submittedEffectiveJson);
        if (JSON.stringify(formConfig) === submittedFormJson) {
          formConfig = JSON.parse(submittedEffectiveJson);
          overridesResetToken += 1;
        }
        if (subTab === "servarr") {
          autoLoadSavedServarr();
        }
        if (
          formPassword === submittedPassword &&
          formPasswordConfirm === submittedPasswordConfirm
        ) {
          formPassword = "";
          formPasswordConfirm = "";
        }
        if (res?.restartRequired) {
          successMsg =
            "Configuration changes saved. A service restart is required for these changes to take effect.";
        } else {
          successMsg = "Configuration changes saved successfully.";
        }
        return true;
      } catch (e: any) {
        errorMsg = e.message || "Failed to save configuration";
        return false;
      } finally {
        saving = false;
        activeSavePromise = null;
      }
    })();
    return activeSavePromise;
  }

  function resetConfig() {
    if (savedConfig) {
      formConfig = JSON.parse(JSON.stringify(savedConfig));
      servarrState = {
        sonarr: createServarrLoadState(servarrState.sonarr.requestId + 1),
        radarr: createServarrLoadState(servarrState.radarr.requestId + 1),
      };
      overridesResetToken += 1;
      formPassword = "";
      formPasswordConfirm = "";
      if (subTab === "servarr") {
        autoLoadSavedServarr();
      }
    }
  }

  function copyApiKey() {
    if (formConfig.apiKey) {
      navigator.clipboard?.writeText(formConfig.apiKey);
      successMsg = "API key copied to clipboard.";
    }
  }

  function resetApiKey() {
    if (
      confirm(
        "Resetting the API Key will invalidate the current key and require all external integrations to be updated. Continue?",
      )
    ) {
      const arr = new Uint8Array(16);
      crypto.getRandomValues(arr);
      formConfig.apiKey = Array.from(arr, (b) =>
        b.toString(16).padStart(2, "0"),
      ).join("");
      successMsg = 'New API key generated. Click "Save Changes" to apply.';
    }
  }

  // Connect Notifications handlers
  function openAddNotification() {
    editingNotif = null;
    notifModalStep = "select";
    notifName = "";
    notifType = "DISCORD";
    notifOnAdded = true;
    notifOnReview = true;
    notifOnError = true;
    notifOnComplete = false;
    notifOnUpdate = true;
    notifWebhookUrl = "";
    notifTestMsg = "";
    notifError = "";
    isNotifModalOpen = true;
  }

  function selectConnectionType(type: "DISCORD" | "WEBHOOK") {
    notifType = type;
    notifName = type === "DISCORD" ? "Discord" : "Webhook";
    notifWebhookUrl = "";
    notifOnAdded = true;
    notifOnReview = true;
    notifOnError = true;
    notifOnComplete = false;
    notifOnUpdate = true;
    notifTestMsg = "";
    notifError = "";
    notifModalStep = "edit";
  }

  function openEditNotification(item: NotificationItem) {
    editingNotif = item;
    notifModalStep = "edit";
    notifName = item.name;
    notifType = (item.provider || item.type || "DISCORD").toUpperCase() as
      | "DISCORD"
      | "WEBHOOK";
    notifOnAdded = item.onAdded ?? item.onSyncStart ?? true;
    notifOnReview = item.onReview ?? item.onReviewQueueNeeded ?? true;
    notifOnError = item.onError ?? item.onSyncFailure ?? true;
    notifOnComplete = item.onComplete ?? item.onSyncSuccess ?? false;
    notifOnUpdate = item.onUpdate ?? true;
    notifWebhookUrl =
      typeof item.settings?.webhookUrl === "string"
        ? item.settings.webhookUrl
        : typeof item.settings?.url === "string"
          ? item.settings.url
          : "";
    notifTestMsg = "";
    notifError = "";
    isNotifModalOpen = true;
  }

  async function testNotification() {
    if (!notifWebhookUrl.trim()) {
      notifError = "Webhook URL is required to test";
      return;
    }
    notifTesting = true;
    notifTestMsg = "";
    notifError = "";
    try {
      const res = await api.testNotificationPayload({
        type: notifType,
        settings: {
          webhookUrl: notifWebhookUrl.trim(),
          url: notifWebhookUrl.trim(),
        },
      });
      notifTestMsg = res.message || "Test notification sent successfully.";
    } catch (e: any) {
      notifError = e.message || "Test failed";
    } finally {
      notifTesting = false;
    }
  }

  async function saveNotification() {
    if (notifSaving) return;
    if (!notifName.trim()) {
      notifError = "Name is required";
      return;
    }
    if (!notifWebhookUrl.trim()) {
      notifError = "Webhook URL is required";
      return;
    }
    notifError = "";
    notifSaving = true;
    try {
      let existingSettings: Record<string, any> = {};
      if (editingNotif?.settings && typeof editingNotif.settings === 'object') {
        existingSettings = { ...editingNotif.settings };
      } else if (editingNotif?.configJson) {
        try {
          existingSettings = JSON.parse(editingNotif.configJson);
        } catch {
          // ignore invalid JSON
        }
      }
      const updatedSettings = {
        ...existingSettings,
        webhookUrl: notifWebhookUrl.trim(),
        url: notifWebhookUrl.trim(),
      };

      const payload: Partial<NotificationItem> = {
        name: notifName.trim(),
        type: notifType,
        provider: notifType,
        onAdded: notifOnAdded,
        onReview: notifOnReview,
        onError: notifOnError,
        onComplete: notifOnComplete,
        onUpdate: notifOnUpdate,
        onSyncStart: notifOnAdded,
        onSyncSuccess: notifOnComplete,
        onSyncFailure: notifOnError,
        onReviewQueueNeeded: notifOnReview,
        configJson: JSON.stringify(updatedSettings),
        settings: updatedSettings,
      };

      if (editingNotif?.id) {
        await api.updateNotification(editingNotif.id, payload);
      } else {
        await api.createNotification(payload);
      }

      isNotifModalOpen = false;
      await loadNotifications();
      successMsg = "Notification connection saved successfully.";
    } catch (e: any) {
      notifError = e.message || "Failed to save notification";
    } finally {
      notifSaving = false;
    }
  }

  async function deleteNotification(id: number) {
    if (
      !confirm("Are you sure you want to delete this notification connection?")
    )
      return;
    try {
      await api.deleteNotification(id);
      notifications = notifications.filter((n) => n.id !== id);
      try {
        await loadNotifications();
      } catch {
        // list already reconciled locally
      }
      successMsg = "Notification connection removed.";
    } catch (e: any) {
      errorMsg = e.message || "Failed to delete notification";
    }
  }

  $: effectiveUpdateMechanism = savedConfig?.updateMechanism || "BuiltIn";
  $: isBuiltInUpdateMechanism = effectiveUpdateMechanism === "BuiltIn";
  $: isDockerUpdateMechanism = effectiveUpdateMechanism === "Docker";
  $: updateMechanismLabel = isDockerUpdateMechanism ? "Docker" : "Built-in";

  onMount(() => {
    loadConfig();
  });
</script>

<div class="viewContainer">
  <PageToolbar>
    <svelte:fragment slot="left">
      <PageToolbarButton
        label={hasPendingChanges ? "Save Changes" : "No Changes"}
        disabled={!hasPendingChanges || saving}
        on:click={saveConfig}
      >
        <Save size={18} class={saving ? "spinning" : ""} />
      </PageToolbarButton>

      <PageToolbarButton
        label="Advanced"
        iconColor={showAdvanced ? "var(--advancedFormLabelColor)" : undefined}
        on:click={() => (showAdvanced = !showAdvanced)}
      >
        <Sliders size={18} />
      </PageToolbarButton>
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

      {#if subTab !== "connect" && !savedConfig}
        {#if loading}
          <p role="status">Loading settings...</p>
        {/if}
      {:else if subTab === "general"}
        {#if openOnboarding && savedConfig && !savedConfig.wizardCompleted}
          <FieldSet legend="Service Setup">
            <Button disabled={hasPendingChanges || saving}
              on:click={() => { if (savedConfig) openOnboarding?.(savedConfig); }}>
              Open Setup Wizard
            </Button>
          </FieldSet>
        {/if}
        <!-- Host -->
        <FieldSet legend="Host">
          <FormGroup
            label="Port Number"
            helpText="Port the internal HTTP web server listens on (requires service restart)"
            isDirty={dirtyFields.has("port")}
          >
            <input
              type="number"
              class="formInput"
              bind:value={formConfig.port}
            />
          </FormGroup>

          <FormGroup
            label="URL Base"
            helpText="For reverse proxy subpath support (e.g. /anilist-sync) (requires service restart)"
            isDirty={dirtyFields.has("urlBase")}
          >
            <input
              type="text"
              class="formInput"
              bind:value={formConfig.urlBase}
            />
          </FormGroup>

          {#if showAdvanced}
            <FormGroup
              label="Allowed Hosts"
              helpText="Allowed hostnames/domains or '*' for all (comma-separated). Localhost and IP addresses are always allowed."
              isAdvanced={true}
              isDirty={dirtyFields.has("allowedHosts")}
            >
              <input
                type="text"
                class="formInput"
                placeholder="e.g. sync.example.com or *"
                bind:value={formConfig.allowedHosts}
              />
            </FormGroup>

            <FormGroup
              label="Bind Address"
              helpText="Network interface address the HTTP listener binds to (* or 0.0.0.0 for all interfaces, requires service restart)"
              isAdvanced={true}
              isDirty={dirtyFields.has("bindAddress")}
            >
              <input
                type="text"
                class="formInput"
                bind:value={formConfig.bindAddress}
              />
            </FormGroup>

            <FormGroup
              label="Application URL"
              helpText="URL used to access this application externally, used for notifications and redirect URLs"
              isAdvanced={true}
              isDirty={dirtyFields.has("applicationUrl")}
            >
              <input
                type="text"
                class="formInput"
                placeholder="http://localhost:7171"
                bind:value={formConfig.applicationUrl}
              />
            </FormGroup>

            <FormGroup
              label="Instance Name"
              helpText="Display name rendered in header and page titles"
              isAdvanced={true}
              isDirty={dirtyFields.has("instanceName")}
            >
              <input
                type="text"
                class="formInput"
                bind:value={formConfig.instanceName}
              />
            </FormGroup>

            <FormGroup
              label="Enable SSL"
              helpText="Enables HTTPS listener on configured SSL port with certificates. Changing this setting requires a service restart and signing in again after restart."
              isAdvanced={true}
              isDirty={dirtyFields.has("enableSsl")}
            >
              <CheckInput
                checked={!!formConfig.enableSsl}
                on:change={(e) => (formConfig.enableSsl = e.detail)}
              />
            </FormGroup>

            {#if formConfig.enableSsl}
              <FormGroup
                label="SSL Port"
                helpText="Port the internal HTTPS listener listens on (requires service restart)"
                isAdvanced={true}
                isDirty={dirtyFields.has("sslPort")}
              >
                <input
                  type="number"
                  class="formInput"
                  bind:value={formConfig.sslPort}
                />
              </FormGroup>
            {/if}
          {/if}
        </FieldSet>

        <!-- Security -->
        <FieldSet legend="Security">
          <FormGroup
            label="Authentication Method"
            helpText="Authentication mode: Basic (Browser popup) or Forms (Login Page)"
            isDirty={dirtyFields.has("authenticationMethod")}
          >
            <select
              class="formInput"
              value={formConfig.authenticationMethod || "Forms"}
              on:change={(e) => (formConfig.authenticationMethod = e.currentTarget.value as AppConfig["authenticationMethod"])}
            >
              <option value="Basic">Basic (Browser popup)</option>
              <option value="Forms">Forms (Login Page)</option>
            </select>
          </FormGroup>

          <FormGroup
            label="Authentication Required"
            helpText="Controls whether authentication applies to all clients or is disabled for local LAN addresses"
            isDirty={dirtyFields.has("authenticationRequired")}
          >
            <select
              class="formInput"
              value={formConfig.authenticationRequired || "DisabledForLocalAddresses"}
              on:change={(e) => (formConfig.authenticationRequired = e.currentTarget.value as AppConfig["authenticationRequired"])}
            >
              <option value="Enabled">Enabled (All Clients)</option>
              <option value="DisabledForLocalAddresses"
                >Disabled for Local Addresses</option
              >
            </select>
          </FormGroup>

          <FormGroup
            label="Trusted Networks"
            helpText="Comma-separated IP addresses or CIDR blocks allowed to proxy client addresses via X-Forwarded-For"
            isDirty={dirtyFields.has("trustedNetworks")}
          >
            <input
              type="text"
              class="formInput"
              placeholder="127.0.0.1/32,::1/128,172.16.0.0/12,192.168.0.0/16,10.0.0.0/8"
              bind:value={formConfig.trustedNetworks}
            />
          </FormGroup>

          <FormGroup
            label="Username"
            helpText="Username for basic and forms authentication"
            isDirty={dirtyFields.has("username")}
          >
            <input
              type="text"
              class="formInput"
              bind:value={formConfig.username}
            />
          </FormGroup>

          <FormGroup
            label="Password"
            helpText="Leave blank to keep existing password"
          >
            <input
              type="password"
              class="formInput"
              placeholder="New password"
              bind:value={formPassword}
            />
          </FormGroup>

          {#if formPassword || formPasswordConfirm}
            <FormGroup
              label="Password Confirmation"
              helpText="Confirm the password entered above"
            >
              <input
                type="password"
                class="formInput"
                placeholder="Confirm new password"
                bind:value={formPasswordConfirm}
              />
            </FormGroup>
          {/if}

          <FormGroup
            label="API Key"
            helpText="Secret key used for API authentication and state-mutating requests"
            isDirty={dirtyFields.has("apiKey")}
          >
            <input
              type="text"
              class="formInput hasButton"
              bind:value={formConfig.apiKey}
              readonly
            />
            <button
              type="button"
              class="formInputButton"
              on:click={copyApiKey}
              title="Copy API Key"
            >
              <Copy size={16} />
            </button>
            <button
              type="button"
              class="formInputButton dangerButton"
              on:click={resetApiKey}
              title="Reset API Key"
            >
              <RefreshCw size={16} />
            </button>
          </FormGroup>
        </FieldSet>

        <!-- Proxy -->
        <FieldSet legend="Proxy">
          <FormGroup
            label="Use Proxy"
            helpText="Route outgoing HTTP and API requests through a proxy server"
            isDirty={dirtyFields.has("useProxy")}
          >
            <CheckInput
              checked={!!formConfig.useProxy}
              on:change={(e) => (formConfig.useProxy = e.detail)}
            />
          </FormGroup>

          {#if formConfig.useProxy}
            <FormGroup label="Proxy Type" isDirty={dirtyFields.has("proxyType")}>
              <select
                class="formInput"
                value={formConfig.proxyType || "Http"}
                on:change={(e) => (formConfig.proxyType = e.currentTarget.value)}
              >
                <option value="Http">HTTP(S)</option>
                <option value="Socks5">SOCKS5</option>
              </select>
            </FormGroup>

            <FormGroup label="Hostname" isDirty={dirtyFields.has("proxyHostname")}>
              <input
                type="text"
                class="formInput"
                placeholder="e.g. proxy.example.com"
                bind:value={formConfig.proxyHostname}
              />
            </FormGroup>

            <FormGroup label="Port" isDirty={dirtyFields.has("proxyPort")}>
              <input
                type="number"
                class="formInput"
                placeholder="8080"
                bind:value={formConfig.proxyPort}
              />
            </FormGroup>

            <FormGroup
              label="Username"
              helpText="You only need to enter a username and password if one is required. Leave them blank otherwise."
              isDirty={dirtyFields.has("proxyUsername")}
            >
              <input
                type="text"
                class="formInput"
                bind:value={formConfig.proxyUsername}
              />
            </FormGroup>

            <FormGroup
              label="Password"
              helpText="You only need to enter a username and password if one is required. Leave them blank otherwise."
              isDirty={dirtyFields.has("proxyPassword")}
            >
              <input
                type="password"
                class="formInput"
                bind:value={formConfig.proxyPassword}
              />
            </FormGroup>

            <FormGroup
              label="Ignored Addresses"
              helpText="Use ',' as a separator, and '*.' as a wildcard for subdomains"
              isDirty={dirtyFields.has("proxyIgnoredAddresses")}
            >
              <input
                type="text"
                class="formInput"
                placeholder="localhost, 127.0.0.1"
                bind:value={formConfig.proxyIgnoredAddresses}
              />
            </FormGroup>

            <FormGroup
              label="Bypass Proxy for Local Addresses"
              isDirty={dirtyFields.has("proxyBypassLocalAddresses")}
            >
              <CheckInput
                checked={formConfig.proxyBypassLocalAddresses ?? true}
                on:change={(e) =>
                  (formConfig.proxyBypassLocalAddresses = e.detail)}
              />
            </FormGroup>
          {/if}
        </FieldSet>

        <!-- Logging -->
        <FieldSet legend="Logging">
          <FormGroup
            label="Log Level"
            forId="logging-log-level"
            helpText="Minimum severity level recorded to disk logs"
            isDirty={dirtyFields.has("logLevel")}
          >
            <select
              id="logging-log-level"
              class="formInput"
              value={formConfig.logLevel || "Info"}
              on:change={(e) => (formConfig.logLevel = e.currentTarget.value)}
            >
              <option value="Trace">Trace</option>
              <option value="Debug">Debug</option>
              <option value="Info">Info</option>
              <option value="Warn">Warn</option>
              <option value="Error">Error</option>
            </select>
          </FormGroup>

          {#if showAdvanced}
            <FormGroup
              label="Console Log Level"
              forId="logging-console-level"
              helpText="Minimum severity level written to console (stderr)"
              isAdvanced={true}
              isDirty={dirtyFields.has("consoleLogLevel")}
            >
              <select
                id="logging-console-level"
                class="formInput"
                value={formConfig.consoleLogLevel || "Info"}
                on:change={(e) => (formConfig.consoleLogLevel = e.currentTarget.value)}
              >
                <option value="Trace">Trace</option>
                <option value="Debug">Debug</option>
                <option value="Info">Info</option>
                <option value="Warn">Warn</option>
                <option value="Error">Error</option>
              </select>
            </FormGroup>

            <FormGroup
              label="Log Size Limit"
              forId="logging-size-limit"
              helpText="Maximum log file size in MB before archiving. Default is 1MB."
              isAdvanced={true}
              isDirty={dirtyFields.has("logSizeLimit")}
            >
              <input
                id="logging-size-limit"
                type="number"
                min="1"
                class="formInput hasAddon"
                bind:value={formConfig.logSizeLimit}
              />
              <span class="formInputAddon">MB</span>
            </FormGroup>

            <FormGroup
              label="Log Rotate"
              forId="logging-log-rotate"
              helpText="Maximum number of rotated log archives to keep. Set to 0 to keep no archives."
              isAdvanced={true}
              isDirty={dirtyFields.has("logRotate")}
            >
              <input
                id="logging-log-rotate"
                type="number"
                min="0"
                class="formInput"
                bind:value={formConfig.logRotate}
              />
            </FormGroup>
          {/if}
        </FieldSet>

        {#if showAdvanced}
          <!-- Updates -->
          <FieldSet legend="Updates">
            <FormGroup
              label="Branch"
              helpText="Branch used by external update mechanism"
              isAdvanced={true}
              isDirty={dirtyFields.has("updateBranch")}
            >
              <input
                type="text"
                class="formInput"
                placeholder="main"
                bind:value={formConfig.updateBranch}
              />
            </FormGroup>

            <FormGroup
              label="Automatic"
              helpText="Automatically download and install updates. You will still be able to install from System: Updates"
              warningText={isDockerUpdateMechanism
                ? "Automatic updates are disabled when using Docker. Container images must be updated externally via Docker tags."
                : ""}
              isAdvanced={true}
              isDirty={dirtyFields.has("updateAutomatically")}
            >
              <CheckInput
                checked={isBuiltInUpdateMechanism && !!formConfig.updateAutomatically}
                disabled={!isBuiltInUpdateMechanism}
                on:change={(e) => {
                  if (isBuiltInUpdateMechanism) {
                    formConfig.updateAutomatically = e.detail;
                  }
                }}
              />
            </FormGroup>

            <FormGroup
              label="Mechanism"
              helpText="Method used to apply updates (detected from deployment environment)."
              isAdvanced={true}
            >
              <input
                type="text"
                class="formInput"
                value={updateMechanismLabel}
                readonly
                disabled
              />
            </FormGroup>
          </FieldSet>

          <!-- Backups -->
          <FieldSet legend="Backups">
            <FormGroup
              label="Folder"
              helpText="Relative paths will be under the application data directory"
              isAdvanced={true}
              isDirty={dirtyFields.has("backupFolder")}
            >
              <input
                type="text"
                class="formInput hasButton"
                placeholder="Backups"
                bind:value={formConfig.backupFolder}
              />
              <button
                type="button"
                class="formInputButton primaryButton"
                title="Browse Folder"
                on:click={() => (isFolderBrowserOpen = true)}
              >
                <Folder size={16} />
              </button>
            </FormGroup>

            <FormGroup
              label="Interval"
              helpText="Interval between automatic backups"
              isAdvanced={true}
              isDirty={dirtyFields.has("backupInterval")}
            >
              <input
                type="number"
                min="1"
                class="formInput hasAddon"
                placeholder="7"
                bind:value={formConfig.backupInterval}
              />
              <span class="formInputAddon">days</span>
            </FormGroup>

            <FormGroup
              label="Retention"
              helpText="Automatic backups older than the retention period will be cleaned up automatically"
              isAdvanced={true}
              isDirty={dirtyFields.has("backupRetention")}
            >
              <input
                type="number"
                min="1"
                class="formInput hasAddon"
                placeholder="28"
                bind:value={formConfig.backupRetention}
              />
              <span class="formInputAddon">days</span>
            </FormGroup>
          </FieldSet>
        {/if}
      {:else if subTab === "sync"}
        <!-- AniList & Sync Settings -->
        <FieldSet legend="AniList & Sync">
          <FormGroup
            label="AniList Username"
            helpText="The AniList user account to sync anime library lists from"
            isDirty={dirtyFields.has("aniListUsername")}
          >
            <input
              type="text"
              class="formInput"
              bind:value={formConfig.aniListUsername}
            />
          </FormGroup>

          <div class="aniListLists">
            <FormGroup label="Series lists" isDirty={dirtyFields.has("aniListTvStatus")}>
              <AniListStatusPicker
                label="Series lists"
                showLegend={false}
                disabledStatuses={completedDisabledStatuses}
                bind:value={formConfig.aniListTvStatus}
              />
            </FormGroup>
            <FormGroup
              label="Movie lists"
              warningText={hasCompletedConflict
                ? `${completedConflictMessage} Uncheck Completed above or disable Completed cleanup below before saving.`
                : completedCleanupEnabled
                  ? "Completed is disabled while Completed cleanup rules are enabled below."
                  : ""}
              helpText="Lists selected here are imported into Sonarr and Radarr. Enabling Dropped or Completed cleanup below inspects those AniList lists automatically."
              isDirty={dirtyFields.has("aniListMovieStatus")}
            >
              <AniListStatusPicker
                label="Movie lists"
                showLegend={false}
                disabledStatuses={completedDisabledStatuses}
                bind:value={formConfig.aniListMovieStatus}
              />
            </FormGroup>
          </div>

          <FormGroup
            label="Sync Interval (Hours)"
            helpText="Interval in hours between automated background synchronization cycles"
            isDirty={dirtyFields.has("syncIntervalHours")}
          >
            <input
              type="number"
              class="formInput"
              min="1"
              max="168"
              bind:value={formConfig.syncIntervalHours}
            />
          </FormGroup>

          {#if showAdvanced}
            <FormGroup
              label="Dry Run Mode"
              helpText="Stage all sync actions for manual approval on every sync cycle instead of applying changes automatically until turned off."
              isAdvanced={true}
              isDirty={dirtyFields.has("dryRunMode")}
            >
              <CheckInput
                ariaLabel="Dry Run Mode"
                checked={!!formConfig.dryRunMode}
                on:change={(e) => (formConfig.dryRunMode = e.detail)}
              />
            </FormGroup>
          {/if}
        </FieldSet>

        <FieldSet legend="Cleanup Policy">
          <div class="cleanupOverview">
            {#if !tagNameDirty}
              {#if savedTagName}
                Cleanup rules only modify Sonarr and Radarr items carrying the managed tag
                <code>{savedTagName}</code> (configured under Settings &gt; Servarr &gt; Arr Tag Name).
              {:else}
                <strong>Arr Tag Name is currently blank</strong> (Settings &gt; Servarr &gt; Arr Tag Name),
                so cleanup rules are inactive until a managed tag is configured.
              {/if}
            {:else if configuredTagName}
              Saving will update the managed tag to <code>{configuredTagName}</code>
              ({savedTagName ? `currently "${savedTagName}"` : "currently blank, cleanup inactive"}).
            {:else}
              <strong>Arr Tag Name is cleared in your unsaved draft</strong>: once saved,
              cleanup rules will become inactive (currently using <code>{savedTagName}</code>).
            {/if}
            Series and movie entries stay in Sonarr/Radarr and are never removed from your library.
            Delete options do not automatically unmonitor media; pair each Delete option with its
            matching Unmonitor option to prevent re-downloads.
          </div>

          <div class="cleanupSubgroup">
            <div class="cleanupSubgroupHeader">
              <span class="cleanupSubgroupTitle">Dropped</span>
              <span class="cleanupSubgroupScope">
                Sonarr &amp; Radarr &middot; Matched Sonarr season/cour or Radarr movie. Inspects your AniList Dropped list automatically.
              </span>
            </div>

            <FormGroup
              label="Unmonitor Dropped"
              helpText="Unmonitor the matched Sonarr season/cour or Radarr movie when dropped on AniList."
              isDirty={dirtyFields.has("unmonitorDropped")}
            >
              <CheckInput
                ariaLabel="Unmonitor Dropped"
                checked={!!formConfig.unmonitorDropped}
                on:change={(e) => (formConfig.unmonitorDropped = e.detail)}
              />
            </FormGroup>

            <FormGroup
              label="Delete Dropped Files"
              helpText="Delete downloaded files for the matched Sonarr season/cour or Radarr movie when dropped on AniList."
              warningText={formConfig.deleteDropped && !formConfig.unmonitorDropped
                ? "Unmonitor Dropped is off; Sonarr/Radarr may re-download deleted files while media remains monitored."
                : ""}
              isDirty={dirtyFields.has("deleteDropped")}
            >
              <CheckInput
                ariaLabel="Delete Dropped Files"
                checked={!!formConfig.deleteDropped}
                on:change={(e) => (formConfig.deleteDropped = e.detail)}
              />
              <span class="destructiveTag">Deletes files</span>
            </FormGroup>
          </div>

          <div class="cleanupSubgroup">
            <div class="cleanupSubgroupHeader">
              <span class="cleanupSubgroupTitle">Completed</span>
              <span class="cleanupSubgroupScope">
                Sonarr &amp; Radarr &middot; Matched Sonarr season/cour or Radarr movie. Inspects your AniList Completed list automatically.
              </span>
            </div>

            <FormGroup
              label="Unmonitor Completed"
              helpText="Unmonitor the matched Sonarr season/cour or Radarr movie when completed on AniList."
              warningText={completedListSelected
                ? "Unavailable while Completed is selected in Series or Movie lists."
                : ""}
              isDirty={dirtyFields.has("unmonitorCompleted")}
            >
              <CheckInput
                ariaLabel="Unmonitor Completed"
                checked={!!formConfig.unmonitorCompleted}
                disabled={!formConfig.unmonitorCompleted && completedListSelected}
                on:change={(e) => (formConfig.unmonitorCompleted = e.detail)}
              />
            </FormGroup>

            <FormGroup
              label="Delete Completed Files"
              helpText="Delete downloaded files for the matched Sonarr season/cour or Radarr movie when completed on AniList."
              warningText={completedListSelected
                ? "Unavailable while Completed is selected in Series or Movie lists."
                : formConfig.deleteCompleted && !formConfig.unmonitorCompleted
                  ? "Unmonitor Completed is off; Sonarr/Radarr may re-download deleted files while media remains monitored."
                  : ""}
              isDirty={dirtyFields.has("deleteCompleted")}
            >
              <CheckInput
                ariaLabel="Delete Completed Files"
                checked={!!formConfig.deleteCompleted}
                disabled={!formConfig.deleteCompleted && completedListSelected}
                on:change={(e) => (formConfig.deleteCompleted = e.detail)}
              />
              <span class="destructiveTag">Deletes files</span>
            </FormGroup>
          </div>

          <div class="cleanupSubgroup">
            <div class="cleanupSubgroupHeader">
              <span class="cleanupSubgroupTitle">Watched episodes</span>
              <span class="cleanupSubgroupScope">
                Sonarr only &middot; Applies to Watching and Completed series with AniList progress &gt; 0, covering the first N episodes in the matched season or split-cour slice.
              </span>
            </div>

            <FormGroup
              label="Unmonitor Watched"
              helpText="Unmonitor watched episodes in Sonarr based on AniList episode progress."
              isDirty={dirtyFields.has("unmonitorWatched")}
            >
              <CheckInput
                ariaLabel="Unmonitor Watched"
                checked={!!formConfig.unmonitorWatched}
                on:change={(e) => (formConfig.unmonitorWatched = e.detail)}
              />
            </FormGroup>

            <FormGroup
              label="Delete Watched Files"
              helpText="Delete downloaded episode files in Sonarr for episodes watched on AniList."
              warningText={formConfig.deleteWatched && !formConfig.unmonitorWatched
                ? "Unmonitor Watched is off; Sonarr may re-download deleted episodes while they remain monitored."
                : ""}
              isDirty={dirtyFields.has("deleteWatched")}
            >
              <CheckInput
                ariaLabel="Delete Watched Files"
                checked={!!formConfig.deleteWatched}
                on:change={(e) => (formConfig.deleteWatched = e.detail)}
              />
              <span class="destructiveTag">Deletes files</span>
            </FormGroup>
          </div>

          {#if showAdvanced}
            <FormGroup
              label="Delete Grace Period (Minutes)"
              helpText="Wait this many minutes after an AniList update before deleting files in Sonarr/Radarr (0 disables deferral)"
              isAdvanced={true}
              isDirty={dirtyFields.has("deleteGraceMinutes")}
            >
              <input
                type="number"
                class="formInput"
                min="0"
                step="1"
                bind:value={formConfig.deleteGraceMinutes}
              />
            </FormGroup>
          {/if}
        </FieldSet>

        {#if showAdvanced}
          <FieldSet legend="Matching Rules">
            <FormGroup
              label="Date Tolerance (Days)"
              helpText="Maximum allowable divergence in release dates when matching entries"
              isAdvanced={true}
              isDirty={dirtyFields.has("dateToleranceDays")}
            >
              <input
                type="number"
                class="formInput"
                min="0"
                max="365"
                bind:value={formConfig.dateToleranceDays}
              />
            </FormGroup>

            <FormGroup
              label="Confidence Threshold"
              helpText="Minimum fuzzy match score (0.0 - 1.0) required to auto-bind without review diversion"
              isAdvanced={true}
              isDirty={dirtyFields.has("confidenceThreshold")}
            >
              <input
                type="number"
                step="0.05"
                min="0"
                max="1"
                class="formInput"
                bind:value={formConfig.confidenceThreshold}
              />
            </FormGroup>
          </FieldSet>
        {/if}
      {:else if subTab === "servarr"}
        <datalist id="anilist-country-codes">
          <option value="CN">China</option>
          <option value="KR">South Korea</option>
          <option value="JP">Japan</option>
          <option value="TW">Taiwan</option>
        </datalist>
        {#each servarrServices as service}
          {@const serviceState = servarrState[service.kind]}
          {@const options = serviceState.options}
          <FieldSet legend={service.name}>
            <FormGroup label={`${service.name} URL`} forId={`${service.kind}-settings-url`}
              helpText={`Full base URL to your ${service.name} ${service.versions} server (e.g. http://localhost:${service.port})`} isDirty={dirtyFields.has(service.url)}>
              <input id={`${service.kind}-settings-url`} type="text" class="formInput" placeholder={`http://localhost:${service.port}`}
                bind:value={formConfig[service.url]} on:input={() => clearServarrOptions(service.kind)} />
            </FormGroup>
            <FormGroup label={`${service.name} API Key`} forId={`${service.kind}-settings-key`}
              helpText={`API key from ${service.name} -> Settings -> General -> Security`} isDirty={dirtyFields.has(service.key)}>
              <input id={`${service.kind}-settings-key`} type="text" class="formInput"
                bind:value={formConfig[service.key]} on:input={() => clearServarrOptions(service.kind)} />
            </FormGroup>
            <FormGroup
              label="Connection options"
              hasError={Boolean(serviceState.error)}
              errorMessage={serviceState.error ?? ""}
            >
              <Button disabled={serviceState.loading || !formConfig[service.url]?.trim()} on:click={() => loadServarrOptions(service, true)}>
                <RefreshCw size={14} class={serviceState.loading ? "spinning" : ""} />
                {serviceState.loading
                  ? 'Loading...'
                  : options
                    ? `Refresh ${service.name} profiles and folders`
                    : `Load ${service.name} profiles and folders`}
              </Button>
            </FormGroup>
            <FormGroup label="Quality Profile" forId={`${service.kind}-settings-profile`} isDirty={dirtyFields.has(service.profile)}>
              {#if options?.qualityProfiles?.length}
                <select id={`${service.kind}-settings-profile`} class="formInput"
                  bind:value={() => formConfig[service.profile], (value: number | undefined) => (formConfig[service.profile] = value)}>
                  {#if !options.qualityProfiles.some(profile => profile.id === formConfig[service.profile])}
                    <option value={formConfig[service.profile]}>Current ID ({formConfig[service.profile] ?? 'unset'})</option>
                  {/if}
                  {#each options.qualityProfiles as profile}<option value={profile.id}>{profile.name}</option>{/each}
                </select>
              {:else}
                <input id={`${service.kind}-settings-profile`} type="number" min="0" step="1" class="formInput"
                  bind:value={formConfig[service.profile]} />
              {/if}
            </FormGroup>
            <CountryProfileOverrides
              serviceKind={service.kind}
              serviceName={service.name}
              overrides={formConfig[service.overrides] ?? {}}
              qualityProfiles={options?.qualityProfiles ?? []}
              isDirty={dirtyFields.has(service.overrides)}
              disabled={saving}
              resetToken={overridesResetToken}
              on:change={(e) => {
                formConfig = { ...formConfig, [service.overrides]: e.detail };
              }}
            />
            <FormGroup label="Root Folder" forId={`${service.kind}-settings-folder`} isDirty={dirtyFields.has(service.folder)}>
              {#if options?.rootFolders?.length}
                <select id={`${service.kind}-settings-folder`} class="formInput"
                  bind:value={() => formConfig[service.folder], (value: string | undefined) => (formConfig[service.folder] = value)}>
                  {#if !options.rootFolders.some(folder => folder.path === formConfig[service.folder])}
                    <option value={formConfig[service.folder]}>{formConfig[service.folder] || 'Current folder (unset)'}</option>
                  {/if}
                  {#each options.rootFolders as folder}<option value={folder.path}>{folder.path}</option>{/each}
                </select>
              {:else}
                <input id={`${service.kind}-settings-folder`} type="text" class="formInput" bind:value={formConfig[service.folder]} />
              {/if}
            </FormGroup>
            <FormGroup label="Monitor on Add" isDirty={dirtyFields.has(service.monitor)}>
              <CheckInput ariaLabel={`${service.name} monitor on add`} checked={!!formConfig[service.monitor]}
                on:change={(e) => (formConfig[service.monitor] = e.detail)} />
            </FormGroup>
            <FormGroup label="Search on Add" isDirty={dirtyFields.has(service.search)}
              helpText={service.kind === 'sonarr'
                ? 'Search for missing episodes when adding a monitored series or newly monitoring a season.'
                : 'Search immediately when adding a monitored movie.'}>
              <CheckInput ariaLabel={`${service.name} search on add`} checked={!!formConfig[service.search]}
                on:change={(e) => (formConfig[service.search] = e.detail)} />
            </FormGroup>
          </FieldSet>
        {/each}

        <FieldSet legend="Tagging">
          <FormGroup
            label="Arr Tag Name"
            helpText="Tag applied to items managed by AniList sync in Sonarr and Radarr"
            isDirty={dirtyFields.has("tagName")}
          >
            <input
              type="text"
              class="formInput"
              placeholder="anilist"
              bind:value={formConfig.tagName}
            />
          </FormGroup>
        </FieldSet>
      {:else if subTab === "connect"}
        <!-- Connect Notifications -->
        <FieldSet legend="Notification Connections">
          <div class="notificationsGrid">
            {#each notifications as notif (notif.id)}
              <div
                class="notificationCard"
                on:click={() => openEditNotification(notif)}
                role="button"
                tabindex="0"
                on:keydown={(e) => {
                  if (e.key === "Enter" || e.key === " ") {
                    openEditNotification(notif);
                  }
                }}
              >
                <div class="notifHeader">
                  <span class="notifName">{notif.name}</span>
                  <Label kind="primary" size="small"
                    >{notif.type || notif.provider}</Label
                  >
                </div>
                <div class="notifUrl">
                  {notif.settings?.webhookUrl ||
                    notif.settings?.url ||
                    "Webhook URL configured"}
                </div>
                <div class="notifTriggers">
                  {#if notif.onAdded || notif.onSyncStart}<Label
                      kind="default"
                      size="small">Added</Label
                    >{/if}
                  {#if notif.onReview || notif.onReviewQueueNeeded}<Label
                      kind="warning"
                      size="small">Review Needed</Label
                    >{/if}
                  {#if notif.onComplete || notif.onSyncSuccess}<Label
                      kind="success"
                      size="small">Complete</Label
                    >{/if}
                  {#if notif.onError || notif.onSyncFailure}<Label
                      kind="danger"
                      size="small">Error</Label
                    >{/if}
                  {#if notif.onUpdate}<Label kind="info" size="small"
                      >Update</Label
                    >{/if}
                </div>
                <div class="notifActions">
                  <button
                    class="notifActionBtn"
                    on:click|stopPropagation={() => openEditNotification(notif)}
                    title="Edit"
                  >
                    <Edit size={16} />
                  </button>
                  <button
                    class="notifActionBtn deleteBtn"
                    on:click|stopPropagation={() =>
                      deleteNotification(notif.id)}
                    title="Delete"
                  >
                    <Trash2 size={16} />
                  </button>
                </div>
              </div>
            {/each}

            <!-- 290px Add Notification Card -->
            <button
              type="button"
              class="addNotificationCard"
              on:click={openAddNotification}
            >
              <div class="centerPlus">
                <Plus size={40} />
              </div>
              <span class="addLabel">Add Notification Connection</span>
            </button>
          </div>
        </FieldSet>
      {/if}
    </div>
  </div>

  <!-- Sticky Unsaved Changes Save Bar -->
  {#if hasPendingChanges}
    <PageContentFooter>
      <div class="stickySaveText">
        <span>Unsaved configuration changes</span>
      </div>
      <div class="stickySaveActions">
        <Button
          kind="default"
          size="medium"
          on:click={resetConfig}
          disabled={saving}
        >
          Reset
        </Button>
        <Button
          kind="primary"
          size="medium"
          on:click={saveConfig}
          disabled={saving}
        >
          <Save size={16} class={saving ? "spinning" : ""} /> Save Changes
        </Button>
      </div>
    </PageContentFooter>
  {/if}

  <!-- Add / Edit Notification Connection Modal -->
  <Modal
    isOpen={isNotifModalOpen}
    title={notifModalTitle}
    size="medium"
    on:close={() => (isNotifModalOpen = false)}
  >
    <div slot="body" bind:this={notifModalBodyEl}>
      {#if notifModalStep === "select"}
        <div class="notifSelectSubtitle">
          Select a notification connection to add:
        </div>

        <div class="connectionSelectorGrid">
          <button
            type="button"
            class="connectionSelectCard"
            on:click={() => selectConnectionType("DISCORD")}
          >
            <div class="connectionSelectIcon discordIcon">
              <svg
                width="38"
                height="38"
                viewBox="0 0 24 24"
                fill="currentColor"
              >
                <path
                  d="M20.317 4.37a19.791 19.791 0 0 0-4.885-1.515.074.074 0 0 0-.079.037c-.21.375-.444.864-.608 1.25a18.27 18.27 0 0 0-5.487 0 12.64 12.64 0 0 0-.617-1.25.077.077 0 0 0-.079-.037A19.736 19.736 0 0 0 3.677 4.37a.07.07 0 0 0-.032.027C.533 9.046-.32 13.58.099 18.057a.082.082 0 0 0 .031.057 19.9 19.9 0 0 0 5.993 3.03.078.078 0 0 0 .084-.028c.462-.63.874-1.295 1.226-1.994.021-.041.001-.09-.041-.106a13.107 13.107 0 0 1-1.872-.892.077.077 0 0 1-.008-.128 10.2 10.2 0 0 0 .372-.292.074.074 0 0 1 .077-.01c3.929 1.793 8.18 1.793 12.061 0a.074.074 0 0 1 .078.01c.12.098.246.198.373.292a.077.077 0 0 1-.006.127 12.299 12.299 0 0 1-1.873.894.077.077 0 0 0-.041.107c.36.698.772 1.362 1.225 1.993a.076.076 0 0 0 .084.028 19.839 19.839 0 0 0 6.002-3.03.077.077 0 0 0 .032-.054c.5-5.177-.838-9.674-3.549-13.66a.061.061 0 0 0-.031-.028zM8.02 15.33c-1.183 0-2.157-1.085-2.157-2.419 0-1.333.956-2.419 2.157-2.419 1.21 0 2.176 1.096 2.157 2.42 0 1.333-.956 2.418-2.157 2.418zm7.975 0c-1.183 0-2.157-1.085-2.157-2.419 0-1.333.955-2.419 2.157-2.419 1.21 0 2.176 1.096 2.157 2.42 0 1.333-.946 2.418-2.157 2.418z"
                />
              </svg>
            </div>
            <div class="connectionSelectName">Discord</div>
            <div class="connectionSelectDescription">
              Send notifications to a Discord channel via webhook with rich
              embedded message cards.
            </div>
          </button>

          <button
            type="button"
            class="connectionSelectCard"
            on:click={() => selectConnectionType("WEBHOOK")}
          >
            <div class="connectionSelectIcon webhookIcon">
              <Webhook size={38} />
            </div>
            <div class="connectionSelectName">Webhook</div>
            <div class="connectionSelectDescription">
              Send HTTP POST requests with structured JSON event payloads to any
              custom webhook endpoint.
            </div>
          </button>
        </div>
      {:else}
        {#if notifError}
          <Alert kind="danger">{notifError}</Alert>
        {/if}
        {#if notifTestMsg}
          <Alert kind="success">{notifTestMsg}</Alert>
        {/if}

        <FormGroup
          label="Name"
          helpText="Display name for this notification connection"
        >
          <input
            type="text"
            class="formInput"
            placeholder={notifType === "DISCORD" ? "Discord" : "Webhook"}
            bind:value={notifName}
          />
        </FormGroup>

        <FieldSet legend="Notification Triggers">
          <FormGroup
            label="On Media Added"
            helpText="Notify when anime series or movies are added or monitored"
          >
            <CheckInput
              checked={notifOnAdded}
              on:change={(e) => (notifOnAdded = e.detail)}
            />
          </FormGroup>

          <FormGroup
            label="On Review Needed"
            helpText="Notify when titles require manual matching review in the queue"
          >
            <CheckInput
              checked={notifOnReview}
              on:change={(e) => (notifOnReview = e.detail)}
            />
          </FormGroup>

          <FormGroup
            label="On Sync Complete"
            helpText="Notify when a synchronization cycle completes successfully"
          >
            <CheckInput
              checked={notifOnComplete}
              on:change={(e) => (notifOnComplete = e.detail)}
            />
          </FormGroup>

          <FormGroup
            label="On Sync Error"
            helpText="Notify when synchronization fails or encounters errors"
          >
            <CheckInput
              checked={notifOnError}
              on:change={(e) => (notifOnError = e.detail)}
            />
          </FormGroup>

          <FormGroup
            label="On Update Available"
            helpText="Notify when a new version of AniList Arr Sync is available"
          >
            <CheckInput
              checked={notifOnUpdate}
              on:change={(e) => (notifOnUpdate = e.detail)}
            />
          </FormGroup>
        </FieldSet>

        <FieldSet
          legend={notifType === "DISCORD"
            ? "Discord Settings"
            : "Webhook Settings"}
        >
          {#if notifType === "DISCORD"}
            <FormGroup
              label="Webhook URL"
              helpText="Discord webhook URL configured in channel settings under Integrations -> Webhooks"
            >
              <input
                type="text"
                class="formInput"
                placeholder="https://discord.com/api/webhooks/..."
                bind:value={notifWebhookUrl}
              />
            </FormGroup>
          {:else}
            <FormGroup
              label="Webhook URL"
              helpText="HTTP URL to deliver JSON notification payloads to"
            >
              <input
                type="text"
                class="formInput"
                placeholder="https://example.com/webhook"
                bind:value={notifWebhookUrl}
              />
            </FormGroup>

            <FormGroup
              label="Method"
              helpText="HTTP method used for generic webhook requests"
            >
              <input
                type="text"
                class="formInput"
                value="POST"
                readonly
                disabled
              />
            </FormGroup>
          {/if}
        </FieldSet>
      {/if}
    </div>

    <div
      slot="footer"
      class="modalFooterContainer {notifModalStep === 'select'
        ? 'alignRight'
        : ''}"
    >
      {#if notifModalStep === "select"}
        <Button kind="default" on:click={() => (isNotifModalOpen = false)}>
          Cancel
        </Button>
      {:else}
        <div class="footerLeft">
          <Button
            kind="default"
            on:click={testNotification}
            disabled={notifTesting}
          >
            <Send size={14} class={notifTesting ? "spinning" : ""} /> Test
          </Button>
        </div>
        <div class="footerRight">
          {#if !editingNotif}
            <Button
              kind="default"
              on:click={() => (notifModalStep = "select")}
            >
              <ArrowLeft size={14} /> Back
            </Button>
          {:else}
            <Button
              kind="danger"
              on:click={() => {
                const id = editingNotif?.id;
                if (id) {
                  deleteNotification(id);
                  isNotifModalOpen = false;
                }
              }}
            >
              <Trash2 size={14} /> Delete
            </Button>
          {/if}
          <Button kind="default" on:click={() => (isNotifModalOpen = false)}>
            Cancel
          </Button>
          <Button kind="primary" on:click={saveNotification} disabled={notifSaving}>
            <Save size={14} /> {notifSaving ? 'Saving...' : 'Save Connection'}
          </Button>
        </div>
      {/if}
    </div>
  </Modal>

  <FolderBrowserModal
    isOpen={isFolderBrowserOpen}
    initialPath={formConfig.backupFolder || ''}
    on:close={() => (isFolderBrowserOpen = false)}
    on:select={(e) => {
      formConfig.backupFolder = e.detail;
      formConfig = { ...formConfig };
    }}
  />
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

  .aniListLists {
    padding-block: 8px 12px;
  }

  .cleanupOverview {
    max-width: var(--formGroupMediumWidth);
    margin: 0 0 18px;
    padding: 10px 14px;
    border-left: 3px solid var(--sonarrBlue);
    border-radius: 3px;
    background-color: var(--cardBackgroundColor);
    color: var(--helpTextColor);
    font-size: var(--defaultFontSize);
    line-height: 1.45;
  }

  .cleanupOverview code {
    padding: 1px 5px;
    border-radius: 3px;
    background-color: var(--inputBackgroundColor);
    color: var(--textColor);
    font-size: var(--smallFontSize);
  }

  .cleanupSubgroup {
    max-width: var(--formGroupMediumWidth);
    margin-bottom: 20px;
    padding-top: 12px;
    border-top: 1px solid rgba(229, 229, 229, 0.12);
  }

  .cleanupSubgroupHeader {
    display: flex;
    flex-wrap: wrap;
    align-items: baseline;
    gap: 4px 10px;
    margin-bottom: 14px;
  }

  .cleanupSubgroupTitle {
    font-size: 15px;
    font-weight: 600;
    color: var(--textColor);
  }

  .cleanupSubgroupScope {
    font-size: var(--smallFontSize);
    color: var(--helpTextColor);
    line-height: 1.4;
  }

  .destructiveTag {
    display: inline-flex;
    align-items: center;
    margin-top: 7px;
    margin-left: 6px;
    padding: 1px 7px;
    border: 1px solid rgba(240, 80, 80, 0.45);
    border-radius: 3px;
    color: var(--dangerColor);
    font-size: 11px;
    font-weight: 600;
    line-height: 18px;
    white-space: nowrap;
  }

  .stickySaveText {
    color: var(--warningColor);
    font-weight: 500;
    font-size: var(--defaultFontSize);
  }

  .stickySaveActions {
    display: flex;
    gap: 12px;
  }

  /* Connect Notification Cards */
  .notificationsGrid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(290px, 1fr));
    gap: 20px;
    margin-top: 15px;
  }

  .notificationCard {
    width: 290px;
    min-height: 180px;
    padding: 20px;
    background-color: var(--cardBackgroundColor);
    border-radius: 4px;
    box-shadow: 0 2px 8px rgba(0, 0, 0, 0.4);
    display: flex;
    flex-direction: column;
    justify-content: space-between;
    border: 1px solid rgba(255, 255, 255, 0.05);
    cursor: pointer;
    transition:
      border-color 150ms ease,
      background-color 150ms ease,
      transform 150ms ease;
  }

  .notificationCard:hover {
    border-color: var(--sonarrBlue);
    background-color: var(--toolbarMenuItemHoverBackgroundColor);
    transform: translateY(-2px);
  }

  .notifHeader {
    display: flex;
    justify-content: space-between;
    align-items: center;
    margin-bottom: 8px;
  }

  .notifName {
    font-size: 16px;
    font-weight: 600;
    color: var(--white);
  }

  .notifUrl {
    font-size: var(--smallFontSize);
    color: var(--helpTextColor);
    word-break: break-all;
    margin-bottom: 12px;
  }

  .notifTriggers {
    display: flex;
    flex-wrap: wrap;
    gap: 4px;
    margin-bottom: 15px;
  }

  .notifActions {
    display: flex;
    justify-content: flex-end;
    gap: 8px;
    border-top: 1px solid rgba(255, 255, 255, 0.05);
    padding-top: 10px;
  }

  .notifActionBtn {
    background: transparent;
    border: none;
    color: var(--textColor);
    cursor: pointer;
    padding: 4px;
    border-radius: 3px;
    transition: color 150ms ease;
  }

  .notifActionBtn:hover {
    color: var(--themeBlue);
  }

  .deleteBtn:hover {
    color: var(--dangerColor);
  }

  .addNotificationCard {
    width: 290px;
    min-height: 180px;
    background-color: var(--cardCenterBackgroundColor);
    border: 2px dashed var(--borderColor);
    border-radius: 4px;
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: center;
    cursor: pointer;
    transition:
      background-color 200ms ease,
      border-color 200ms ease;
    padding: 20px;
  }

  .addNotificationCard:hover {
    background-color: var(--toolbarMenuItemHoverBackgroundColor);
    border-color: var(--sonarrBlue);
  }

  .centerPlus {
    color: var(--sonarrBlue);
    margin-bottom: 10px;
  }

  .addLabel {
    font-size: var(--defaultFontSize);
    color: var(--textColor);
    text-align: center;
  }

  /* Connection Selector Modal */
  .notifSelectSubtitle {
    color: var(--helpTextColor);
    font-size: var(--defaultFontSize);
    margin-bottom: 16px;
  }

  .connectionSelectorGrid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(260px, 1fr));
    gap: 16px;
    padding: 4px 0 16px;
  }

  .connectionSelectCard {
    background-color: var(--cardBackgroundColor);
    border: 1px solid rgba(255, 255, 255, 0.08);
    border-radius: 6px;
    padding: 24px 20px;
    display: flex;
    flex-direction: column;
    align-items: center;
    text-align: center;
    cursor: pointer;
    transition:
      border-color 180ms ease,
      background-color 180ms ease,
      transform 180ms ease,
      box-shadow 180ms ease;
    outline: none;
    box-shadow: 0 2px 6px rgba(0, 0, 0, 0.2);
  }

  .connectionSelectCard:hover {
    border-color: var(--sonarrBlue);
    background-color: var(--toolbarMenuItemHoverBackgroundColor);
    transform: translateY(-2px);
    box-shadow: 0 4px 14px rgba(0, 0, 0, 0.4);
  }

  .connectionSelectIcon {
    width: 48px;
    height: 48px;
    display: flex;
    align-items: center;
    justify-content: center;
    margin-bottom: 14px;
  }

  .discordIcon {
    color: #5865f2;
  }

  .webhookIcon {
    color: var(--sonarrBlue);
  }

  .connectionSelectName {
    font-size: 16px;
    font-weight: 600;
    color: var(--white);
    margin-bottom: 6px;
  }

  .connectionSelectDescription {
    font-size: 13px;
    color: var(--helpTextColor);
    line-height: 1.45;
  }

  .modalFooterContainer {
    display: flex;
    justify-content: space-between;
    align-items: center;
    width: 100%;
  }

  .alignRight {
    justify-content: flex-end;
  }

  .footerLeft,
  .footerRight {
    display: flex;
    align-items: center;
    gap: 8px;
  }
</style>
