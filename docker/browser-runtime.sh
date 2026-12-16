#!/usr/bin/env bash
set -Eeuo pipefail

browser_packages=(
  xvfb
  fonts-noto-color-emoji
  fonts-unifont
  libfontconfig1
  libfreetype6
  xfonts-scalable
  fonts-liberation
  fonts-ipafont-gothic
  fonts-wqy-zenhei
  fonts-tlwg-loma-otf
  fonts-freefont-ttf
  libasound2
  libatk-bridge2.0-0
  libatk1.0-0
  libatspi2.0-0
  libcairo2
  libcups2
  libdbus-1-3
  libdrm2
  libgbm1
  libglib2.0-0
  libnspr4
  libnss3
  libpango-1.0-0
  libx11-6
  libxcb1
  libxcomposite1
  libxdamage1
  libxext6
  libxfixes3
  libxkbcommon0
  libxrandr2
  libgtk-3-0
  libdbus-glib-1-2
)

prepare_cache() {
  local target=${1:?cache target is required}
  local baseline=${2:-}
  local package path parent copy_path
  local -a copy_paths

  install -d "${target}"
  while IFS= read -r package; do
    if [[ -f ${baseline} ]] && grep -Fxq "${package}" "${baseline}"; then
      continue
    fi
    dpkg-query -W "${package}" >/dev/null 2>&1 || continue
    copy_paths=()
    while IFS= read -r path; do
      [[ ${path} == /* ]] || continue
      [[ -e ${path} || -L ${path} ]] || continue
      [[ ! -d ${path} || -L ${path} ]] || continue
      case "${path}" in
        /bin|/lib|/lib64|/sbin) continue ;;
      esac
      parent=$(readlink -f "$(dirname "${path}")")
      copy_path="${parent%/}/$(basename "${path}")"
      copy_paths+=(".${copy_path}")
    done < <(dpkg-query -L "${package}")
    if ((${#copy_paths[@]})); then
      (cd / && cp -a --parents "${copy_paths[@]}" "${target}")
    fi
  done < <(
    apt-cache depends --installed --recurse \
      --no-recommends --no-suggests --no-conflicts --no-breaks \
      --no-replaces --no-enhances "${browser_packages[@]}" \
      | sed -nE 's/^([^ |][^ ]*)$/\1/p' \
      | sort -u
  )
}

browser_canary() {
  python - <<'PY'
from camoufox.sync_api import Camoufox
from playwright.sync_api import sync_playwright

with sync_playwright() as playwright:
    browser = playwright.chromium.launch(headless=True, args=["--no-sandbox"])
    page = browser.new_page()
    page.set_content("<title>playwright-build-canary</title><main>ready</main>")
    assert page.title() == "playwright-build-canary"
    assert page.locator("main").inner_text() == "ready"
    browser.close()

with Camoufox(headless=True) as browser:
    page = browser.new_page()
    page.set_content("<title>camoufox-build-canary</title><main>ready</main>")
    assert page.title() == "camoufox-build-canary"
    assert page.locator("main").inner_text() == "ready"
PY
}

install_and_validate() {
  if browser_canary; then
    return
  fi

  export DEBIAN_FRONTEND=noninteractive
  python -m playwright install-deps chromium
  apt-get update
  apt-get install -y --no-install-recommends libgtk-3-0 libdbus-glib-1-2
  apt-get clean
  rm -rf /var/lib/apt/lists/*
  browser_canary
}

case "${1:-}" in
  prepare-cache)
    prepare_cache "${2:-}" "${3:-}"
    ;;
  install-and-validate)
    install_and_validate
    ;;
  *)
    echo "usage: $0 prepare-cache <target> | install-and-validate" >&2
    exit 2
    ;;
esac
