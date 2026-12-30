#!/usr/bin/env bash
set -euo pipefail

# Unified local and CI security scanner for anilist-arr-sync.
# Usage:
#   ./scripts/security-check.sh                 # Full repo scan: gitleaks + semgrep + trivy fs + govulncheck
#   ./scripts/security-check.sh --staged        # Fast pre-commit secret scan on staged changes
#   ./scripts/security-check.sh --pre-push      # Pre-push scan: gitleaks + semgrep + trivy fs + govulncheck
#   ./scripts/security-check.sh --gitleaks      # Secret scan only
#   ./scripts/security-check.sh --semgrep       # SAST scan only
#   ./scripts/security-check.sh --trivy-fs      # Dependency + Dockerfile CVE/misconfig scan
#   ./scripts/security-check.sh --govulncheck   # Go vulnerability scan only

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

RUN_GITLEAKS=0
RUN_STAGED=0
RUN_SEMGREP=0
RUN_TRIVY_FS=0
RUN_GOVULNCHECK=0

if [ "$#" -eq 0 ]; then
  RUN_GITLEAKS=1
  RUN_SEMGREP=1
  RUN_TRIVY_FS=1
  RUN_GOVULNCHECK=1
else
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --staged)
        RUN_STAGED=1
        shift
        ;;
      --pre-push)
        RUN_GITLEAKS=1
        RUN_SEMGREP=1
        RUN_TRIVY_FS=1
        RUN_GOVULNCHECK=1
        shift
        ;;
      --gitleaks)
        RUN_GITLEAKS=1
        shift
        ;;
      --semgrep)
        RUN_SEMGREP=1
        shift
        ;;
      --trivy-fs)
        RUN_TRIVY_FS=1
        shift
        ;;
      --govulncheck)
        RUN_GOVULNCHECK=1
        shift
        ;;
      *)
        echo "Unknown argument: $1" >&2
        exit 2
        ;;
    esac
  done
fi

require_cmd() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "$1 is required on PATH" >&2
    exit 1
  fi
}

if [ "$RUN_STAGED" -eq 1 ]; then
  require_cmd gitleaks
  gitleaks protect --staged --redact --no-banner
fi

if [ "$RUN_GITLEAKS" -eq 1 ]; then
  require_cmd gitleaks
  if [ -d .git ] || [ -f .git ]; then
    gitleaks detect --source . --redact --no-banner
  else
    gitleaks detect --no-git --source . --redact --no-banner
  fi
fi

if [ "$RUN_SEMGREP" -eq 1 ]; then
  require_cmd semgrep
  semgrep scan --metrics=off --error \
    --config p/golang \
    --config p/typescript \
    --config p/dockerfile \
    --config p/github-actions \
    --exclude web/node_modules \
    --exclude web/dist \
    --exclude packaging/node_modules \
    --exclude .release \
    --exclude .tmp \
    .
fi

if [ "$RUN_TRIVY_FS" -eq 1 ]; then
  require_cmd trivy
  trivy fs \
    --scanners vuln,misconfig \
    --severity HIGH,CRITICAL \
    --ignore-unfixed \
    --exit-code 1 \
    --skip-dirs web/node_modules \
    --skip-dirs web/dist \
    --skip-dirs packaging/node_modules \
    --skip-dirs .release \
    --skip-dirs .tmp \
    .
fi

if [ "$RUN_GOVULNCHECK" -eq 1 ]; then
  if command -v govulncheck >/dev/null 2>&1; then
    govulncheck ./...
  else
    require_cmd go
    go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...
  fi
fi
