# Live E2E verification

Minimal headless boot recipe for exercising the real built binary against a temporary data directory.

## Booting a disposable instance

```bash
mkdir -p /tmp/e2e-run/data
make frontend-build
go build -ldflags '-X main.version=v1.0.1 -X main.commit=1111111111111111111111111111111111111111' \
  -o /tmp/e2e-run/app ./cmd/anilist-arr-sync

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

/tmp/e2e-run/app --no-browser --data-dir /tmp/e2e-run/data &
```

Wait for readiness, then complete initial admin setup on the fresh SQLite database so the UI skips `/setup`:

```bash
curl -sf http://127.0.0.1:17171/api/v1/health
curl -sf -X POST -H 'Content-Type: application/json' \
  -d '{"username":"admin","password":"e2e-password-123"}' \
  http://127.0.0.1:17171/api/v1/auth/setup
```

## Notes

- **Auth:** `AuthenticationMethod` must be `Forms` or `Basic` (`None` fails validation). With `DisabledForLocalAddresses`, localhost browser visits are authenticated automatically once `/api/v1/auth/setup` completes. Pass `X-Api-Key: e2e-test-key` on direct `PUT`/`POST`/`DELETE` API calls to bypass CSRF checks.
- **Container mode:** Prefix the binary launch with `IN_DOCKER=1` to test Docker ownership behavior.
- **Simulated offline / proxy failure:** Add `<UseProxy>true</UseProxy><ProxyType>Http</ProxyType><ProxyHostname>127.0.0.1</ProxyHostname><ProxyPort>1</ProxyPort>` to `config.xml` before launch (or restart the instance after editing; the outbound HTTP client captures proxy settings at startup and does not use `HTTP_PROXY` env vars when `UseProxy` is false).
- **Cleanup:** Kill the background server and remove `/tmp/e2e-run` when finished.
