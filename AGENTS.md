## Agent skills

### Issue tracker

GitHub issues via the `gh` CLI. See `docs/agents/issue-tracker.md`.

### Triage labels

Standard five-label vocabulary. See `docs/agents/triage-labels.md`.

### Domain docs

Single-context layout. See `docs/agents/domain.md`.

### Build and test entrypoints

Run Go builds, lint, and tests through `make` targets (`make build`, `make lint`, `make test`, `make go-test`, `make go-vulncheck`) so `web/dist` is built before Go embeds it. Run `./scripts/security-check.sh` to mirror the repository secret, SAST, dependency/Dockerfile, and Go vulnerability checks locally.

### Git worktrees

When working in a Git worktree, starting live dev servers, or running Windows installer or Docker targets, see `docs/agents/worktrees.md`.

### Live E2E verification

For booting a disposable built instance with local auth and driving the UI/API, see `.agents/skills/verify-anilist-arr-sync/SKILL.md`.

### Diagnostics

For tracing Sync Run Operations, inspecting live system statistics, reading durable 15-minute rollups, and running before/after A/B comparisons, see `docs/agents/diagnostics.md`.

### Local scratch notes

Place any temporary local notes, plans, or scratch research in `docs/scratch/` (gitignored).
