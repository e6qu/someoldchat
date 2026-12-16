#!/usr/bin/env bash
# The hosted Ubuntu image includes a separate Microsoft product feed. A 403
# there makes even Ubuntu-only installs fail before Playwright starts. Leave
# Ubuntu, its security updates and the dqlite PPA on normal signed indexes.
set -euo pipefail
if [[ ${GITHUB_ACTIONS:-} != true || ${RUNNER_ENVIRONMENT:-} != github-hosted ]]; then
  echo "This script is only for GitHub-hosted CI runners." >&2
  exit 1
fi

shopt -s nullglob
for source in /etc/apt/sources.list.d/*.{list,sources}; do
  if grep -Eq 'https?://packages\.microsoft\.com/ubuntu/[0-9.]+/prod([/[:space:]]|$)' "$source"; then
    echo "Skipping unused Microsoft product feed in $source"
    sudo mv -- "$source" "$source.disabled"
  fi
done

# Bound stalled mirror connections inside the workflow's outer timeout.
printf 'Acquire::Retries "3";\nAcquire::http::Timeout "60";\nAcquire::https::Timeout "60";\n' | sudo tee /etc/apt/apt.conf.d/99-ci-retries >/dev/null
