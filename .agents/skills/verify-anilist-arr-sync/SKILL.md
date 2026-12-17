---
name: verify-anilist-arr-sync
description: "Live E2E verification workflow for anilist-arr-sync: build the embedded Svelte SPA and Go binary, boot a disposable instance with local auth and initial setup completed, run health checks, drive the UI and API, simulate offline/Docker modes, capture evidence, and clean up safely. Use whenever verifying runtime, sync, API, DB, auth, or UI changes in anilist-arr-sync."
---

# Verify anilist-arr-sync

End-to-end verification runbook for exercising the real built binary against a temporary data directory with no production credentials.

## Launch

1. Ensure frontend dependencies exist (fresh Git worktrees may not have `web/node_modules`), build the SPA, and compile the Go binary:

```bash
[ -d web/node_modules ] || (cd web && npm ci)
mkdir -p /tmp/e2e-run/data
make frontend-build
go build -ldflags '-X main.version=v1.0.1 -X main.commit=1111111111111111111111111111111111111111' \
  -o /tmp/e2e-run/app ./cmd/anilist-arr-sync
```

2. Write a disposable `config.xml` (`AuthenticationMethod` must be `Forms` or `Basic`; `None` fails validation):

```bash
cat > /tmp/e2e-run/data/config.xml <<'EOF'
<Config>
  <Port>17171</Port>
  <BindAddress>127.0.0.1</BindAddress>
  <ApiKey>e2e-test-key</ApiKey>
  <AuthenticationMethod>Forms</AuthenticationMethod>
  <AuthenticationRequired>DisabledForLocalAddresses</AuthenticationRequired>
  <WizardCompleted>true</WizardCompleted>
</Config>
EOF
```

Optional launch variants:
- **Container mode:** Prefix the binary launch with `IN_DOCKER=1` to exercise Docker ownership behavior.
- **Simulated offline / proxy failure:** Add `<UseProxy>true</UseProxy><ProxyType>Http</ProxyType><ProxyHostname>127.0.0.1</ProxyHostname><ProxyPort>1</ProxyPort>` to `config.xml` before launch (or restart after editing; the outbound HTTP client captures proxy settings at startup and ignores `HTTP_PROXY` env vars when `UseProxy` is false).

3. Boot the binary and record `APP_PID`, wait for readiness, and complete initial admin setup so the UI skips `/setup`:

```bash
/tmp/e2e-run/app --no-browser --data-dir /tmp/e2e-run/data > /tmp/e2e-run/server.log 2>&1 &
APP_PID=$!
for ((i = 0; i < 60; i++)); do
  curl -sf http://127.0.0.1:17171/api/v1/health >/dev/null && break
  kill -0 "$APP_PID" 2>/dev/null || { tail -n 50 /tmp/e2e-run/server.log; exit 1; }
  sleep 0.5
done
curl -sf http://127.0.0.1:17171/api/v1/health >/dev/null || { tail -n 50 /tmp/e2e-run/server.log; kill "$APP_PID" 2>/dev/null || true; exit 1; }
curl -sf -X POST -H 'Content-Type: application/json' \
  -d '{"username":"admin","password":"e2e-password-123"}' \
  http://127.0.0.1:17171/api/v1/auth/setup
```

## Doctor

Before driving flows (and after any unexpected failure), run a read-only readiness and log check:

```bash
curl -sf http://127.0.0.1:17171/api/v1/health
curl -sf -H 'X-Api-Key: e2e-test-key' http://127.0.0.1:17171/api/v1/status >/dev/null
```

Check `/tmp/e2e-run/server.log` for migration or startup errors if either check fails.

## Drive

- **Auth:** With `DisabledForLocalAddresses`, localhost browser visits are authenticated automatically once `/api/v1/auth/setup` succeeds. Pass `X-Api-Key: e2e-test-key` on direct `PUT`/`POST`/`DELETE` API calls to bypass CSRF checks.
- **Selectors:** Target exact rendered DOM elements, ARIA roles, or specific labels. Never assert against `document.body.textContent` (it can match hidden `<option>` text inside `<select>` elements instead of the rendered label).
- **Error and state-transition checks:** Exercise tab switches, pagination edge cases, and error states (such as offline proxy failures) to verify banners stay short and human-readable and UI state does not corrupt on failed requests.

## Evidence

- Write screenshots and captured verification outputs to a separate artifact directory (such as `/tmp/e2e-artifacts/`) that Cleanup does not delete.
- Assert zero browser console errors, zero unexpected 4xx/5xx responses, and clean user-facing copy (no raw Go transport errors, URLs, or `.NET` Servarr stack traces).
- Inspect captured screenshots visually before declaring UI work done.

## Cleanup

Kill only `"$APP_PID"` (never kill by process name), remove `/tmp/e2e-run`, and confirm proof artifacts remain intact:

```bash
kill "$APP_PID" 2>/dev/null || true
rm -rf /tmp/e2e-run
```
