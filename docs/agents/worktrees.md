# Git worktrees

Rules for parallel agent sessions running in separate Git worktrees.

## Untracked build outputs

Fresh worktrees only contain tracked files; `web/node_modules`, `web/dist/*`, and `cmd/anilist-arr-sync/resource_windows_*.syso` are absent. Use `make` targets so `frontend-build` populates `web/dist`, and run `make windows-resources` when a Windows build needs `.syso` files.

## Live dev servers

The default dev server port (`7171`) is shared across the host. When running `cmd/devserver` or Vite concurrently in a worktree, pick distinct ports:

```powershell
go run ./cmd/devserver -port 7172 -seed
$env:DEVSERVER_URL = 'http://localhost:7172'; npm run dev --prefix web -- --port 5174
```

Unit and race tests (`go test`, Vitest) use ephemeral ports and isolated temp directories and run safely in parallel.

## Host-global targets

- **Safe in parallel worktrees:** `make test`, `make test-race`, `make lint`, `make packaging-test`, `make installer-only`, `make installer-process-test`.
- **Run serially in the main checkout:** `make installer-test`, `make verify-elevated`, `make release-snapshot`. These touch host-global Windows registry keys, shortcuts, `%ProgramData%\AniList-Arr-Sync`, and Windows services.
- **Docker builds:** Pass a unique image tag when running `make docker` in parallel: `make docker DOCKER_IMAGE=anilist-arr-sync:<branch>`.

## Language server (`gopls`)

Verify `go_workspace` points at the worktree root before relying on `gopls` diagnostics or symbol lookups.
