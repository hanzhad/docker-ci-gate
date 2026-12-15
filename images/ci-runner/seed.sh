#!/usr/bin/env bash
# Populates the read-only /mnt/seed volume (Node >= 22.21 / >= 24.5 and Playwright browsers).
# Mounted read-only into every Kata pod and overlaid onto /opt/hostedtoolcache and /opt/ms-playwright.
set -euo pipefail

SEED="${SEED_DIR:-/mnt/seed}"
TOOLCACHE="${SEED}/toolcache"
BROWSERS="${SEED}/ms-playwright"

case "$(uname -m)" in
  x86_64) arch=x64 ;;
  aarch64) arch=arm64 ;;
  *) echo "seed: unsupported architecture $(uname -m)" >&2; exit 1 ;;
esac

seed_node() {
  local v="$1"
  local dir="${TOOLCACHE}/node/${v}"
  local tmp file sums
  if [ -e "${dir}/${arch}.complete" ]; then
    echo "seed: node ${v} already present"
    return 0
  fi
  tmp=$(mktemp -d)
  file="node-v${v}-linux-${arch}.tar.xz"
  curl -fsSL -o "${tmp}/${file}" "https://nodejs.org/dist/v${v}/${file}"
  sums=$(curl -fsSL "https://nodejs.org/dist/v${v}/SHASUMS256.txt")
  (cd "${tmp}" && printf '%s\n' "${sums}" | grep "  ${file}\$" | sha256sum --check --status) \
    || { echo "seed: node ${v} checksum failed" >&2; rm -rf "${tmp}"; return 1; }
  rm -rf "${dir}"
  mkdir -p "${dir}/${arch}"
  tar -xJf "${tmp}/${file}" -C "${dir}/${arch}" --strip-components=1
  touch "${dir}/${arch}.complete"
  rm -rf "${tmp}"
  echo "seed: node ${v}"
}

seed_playwright() {
  local v="$1"
  local node_bin cache pkg
  node_bin=$(find "${TOOLCACHE}/node" -mindepth 3 -maxdepth 3 -path "*/${arch}/bin" -type d 2>/dev/null | sort -V | tail -n 1)
  [ -n "${node_bin}" ] || { echo "seed: playwright requires a node entry above it" >&2; return 1; }
  cache=$(mktemp -d)
  pkg="playwright"
  PATH="${node_bin}:${PATH}" PLAYWRIGHT_BROWSERS_PATH="${BROWSERS}" \
    npm_config_cache="${cache}" npm_config_ignore_scripts=true npm_config_update_notifier=false \
    npx --yes "${pkg}@${v}" install chromium firefox webkit
  rm -rf "${cache}"
  echo "seed: playwright ${v} browsers"
}

mkdir -p "${TOOLCACHE}" "${BROWSERS}"
rc=0
while read -r tool version _; do
  case "${tool}" in ''|'#'*) continue ;; esac
  [ -n "${version:-}" ] || { echo "seed: missing version for ${tool}" >&2; rc=1; continue; }
  case "${tool}" in
    node) seed_node "${version}" || rc=1 ;;
    playwright) seed_playwright "${version}" || rc=1 ;;
    *) echo "seed: unknown tool ${tool}" >&2; rc=1 ;;
  esac
done

chmod -R a+rX,go-w "${SEED}"
exit "${rc}"
