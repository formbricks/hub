#!/usr/bin/env bash
set -euo pipefail

chart_dir="$(cd "$(dirname "$0")/.." && pwd)"
render_dir="$(mktemp -d)"
trap 'rm -rf "$render_dir"' EXIT

helm template policy-regression "$chart_dir" --output-dir "$render_dir/managed" \
  --set-string secrets.stringData.DATABASE_URL=postgres://synthetic/test \
  --set-string secrets.stringData.API_KEY=synthetic-api-key \
  --set-string secrets.stringData.TAXONOMY_ORGANIZATION_POLICY_TOKEN=synthetic-policy-token >/dev/null
grep -qx '  TAXONOMY_ORGANIZATION_POLICY_TOKEN: "synthetic-policy-token"' "$render_dir/managed/hub/templates/secret.yaml"

helm template policy-regression "$chart_dir" --output-dir "$render_dir/existing" \
  --set-string secrets.existingSecret=provided-policy-secret >/dev/null
test ! -e "$render_dir/existing/hub/templates/secret.yaml"
echo 'Chart-managed policy token and existing-secret ownership pass'
