# fluctio-sandbox — runtime image for the agent's exec sandbox.
#
# Why this exists: the default `python:3.12-slim` image only has Python.
# Bundled skills (like camoufox-cli) drive a real browser, so we need
# Python + Node + a browser binary pre-installed so the agent can run
# `camoufox-cli open <url>` on the first turn with zero round-trips.
#
# Base: `node:22-bookworm-slim` — small Debian image with Node already
# wired up. We add Python on top and let camoufox-cli pull its own
# anti-detect Firefox (Camoufox) via `camoufox-cli install --with-deps`.

FROM node:22-bookworm-slim

ENV DEBIAN_FRONTEND=noninteractive \
    PIP_NO_CACHE_DIR=1 \
    PIP_DISABLE_PIP_VERSION_CHECK=1

# System deps: Python toolchain + the usual fetch/cert essentials +
# CJK/emoji fonts so Firefox can render real glyphs instead of tofu
# (.notdef) on Chinese/Japanese/Korean pages and emoji-laden sites.
# `sudo` is needed because camoufox-cli's `install --with-deps` shells
# out to `sudo apt-get …` to grab Firefox runtime libs even when the
# caller is already root.
# `ffmpeg` for audio/video processing (transcode/trim/mux/thumbnails) —
# the agent exec's it directly for media tasks; Debian's build ships
# x264/aac so no extra repos are needed.
# `ghostscript` for printing: IPP printers don't accept PDF directly, so
# the print skill rasterizes PDF → PWG via the `pwgraster` device before
# sending a print job. Without this package that device doesn't exist and
# the whole print chain is dead.
# `poppler-utils` for PDF → image / text extraction (pdftoppm et al.) —
# backup path for the print skill's image chain.
# `cups` + `cups-filters` complete the IPP print chain (pyipp below speaks
# IPP; these do the format conversion): cupsfilter (/usr/sbin/cupsfilter)
# runs a PDF/PWG job through the CUPS filter chain, and cups-filters ships
# the raster filters printers actually take — gstoraster itself, and
# pdftoraster via its cups-filters-core-drivers dependency (all under
# /usr/lib/cups/filter). `cups` already depends on cups-filters, ghostscript
# and poppler-utils on bookworm; they are listed anyway so the print chain
# stays intact if that ever changes. Only the CLI and filter binaries are
# used — no printing daemon runs in the sandbox.
# policy-rc.d exists for this one layer so cups-daemon's postinst does not
# try to start cupsd inside the build container (invoke-rc.d treats the
# policy's exit 101 as "not allowed" and returns success); it is removed
# again at the end of the layer.
RUN printf '#!/bin/sh\nexit 101\n' > /usr/sbin/policy-rc.d \
 && chmod +x /usr/sbin/policy-rc.d \
 && apt-get update \
 && apt-get install -y --no-install-recommends \
        python3 \
        python3-pip \
        python3-venv \
        ca-certificates \
        curl \
        git \
        sudo \
        ffmpeg \
        ghostscript \
        poppler-utils \
        cups \
        cups-filters \
        fonts-noto-cjk \
        fonts-noto-color-emoji \
 && rm -f /usr/sbin/policy-rc.d \
 && ln -sf /usr/bin/python3 /usr/local/bin/python

# camoufox-cli + uv (provides `uv` and `uvx`) + common Python utilities.
# Debian Bookworm enforces PEP 668 on the system Python;
# `--break-system-packages` is the documented escape hatch and safe
# inside a container.
# Pin the whole camoufox stack. PyPI deleted every camoufox-cli release
# older than 0.7.0 (Oct 2026), so the previous 0.6.0 pin became
# unresolvable and broke CI. 0.7.0 leaves camoufox unpinned — pip then
# pulls camoufox 0.5.x, whose install step crashes with
# `ModuleNotFoundError: No module named 'camoufox.locale'` (0.5.x dropped
# the locale submodule). 0.7.6/0.8.0 pin camoufox[geoip]==0.4.11 itself,
# which matches our explicit camoufox pin. We run 0.8.0 for its
# `camoufox-cli skill` command: it prints the usage guide for the
# installed version, so the bundled skill no longer carries a static
# command list that drifts (the entry skill just tells the agent to run
# it). Do NOT bump camoufox to 0.5.x (dropped the locale submodule the
# CLI imports) or playwright past 1.52.0 (camoufox-cli pins 1.52.0
# exactly; camoufox 0.5.9 itself declares playwright<1.63). Playwright
# stays pinned for the old reason too: 1.61+
# `setDefaultViewport` sends an `isMobile` field the Camoufox Firefox patch
# rejects ("not described in this scheme"), killing every `camoufox-cli
# open` at Browser.new_page; 1.52.0 is upstream's own pin and well under
# that break.
#
# pdf-inspector: Firecrawl's Rust PDF→Markdown engine with PyO3 bindings.
# Ships prebuilt Linux x86_64 wheels (no Rust toolchain at build time) and
# runs fully locally — no ML models, no network. Text-based PDFs (reports,
# invoices, contracts) in ~150ms with table + multi-column + CID/CJK font
# support; classifies scanned/image PDFs so the agent routes those to OCR.
# Faster + higher quality than pymupdf4llm/markitdown. The system prompt
# points the agent at `pdf_inspector.process_pdf` for /workspace PDFs.
#
# pyipp + aiohttp: IPP print-chain client — pyipp speaks the IPP protocol
# (status/attributes/print jobs) over aiohttp's TLS transport to reach the
# printer directly. Pillow (already listed) handles the page-layout side
# (photo sizing onto 6-inch/A4 PDF blanks).
#
# matplotlib: chart rendering (growth curves, data viz) — was being
# reinstalled from scratch after every sandbox rebuild; baked in now.
RUN pip install --break-system-packages --no-cache-dir \
        'camoufox==0.4.11' \
        'camoufox-cli==0.8.0' \
        'playwright==1.52.0' \
        uv \
        requests \
        pillow \
        beautifulsoup4 \
        lxml \
        pdf-inspector \
        pyipp \
        aiohttp \
        matplotlib

# Route runtime pip installs (skills' ensure_deps fallbacks) through the
# NJU PyPI mirror — default PyPI is slow/timeout-prone from CN networks.
# Deliberately set AFTER the build-time pip install above so CI builds
# keep pulling from default PyPI.
ENV PIP_INDEX_URL=https://mirror.nju.edu.cn/pypi/web/simple

# Pull Camoufox (anti-detect Firefox) + the system libs it needs to run
# headless. `--with-deps` shells out to apt for the Firefox runtime
# dependencies, so this has to happen before we wipe apt lists below.
# We deliberately let this fail the build if it errors — a silently
# broken browser ships an image that looks fine until the first
# `camoufox-cli open` blows up at runtime, which is worse than a
# build-time failure with an actionable error message.
RUN camoufox-cli install --with-deps

RUN rm -rf /var/lib/apt/lists/*

# Auto-inject --proxy from $HTTPS_PROXY (or its lowercase variants) into
# every camoufox-cli call when the caller didn't pass --proxy explicitly.
# Playwright/Camoufox don't pick up HTTPS_PROXY for the browser process —
# only the --proxy flag works — so without this shim a sandbox in a
# proxy-only network (e.g. behind the GFW) silently fails with
# `NS_ERROR_NET_INTERRUPT` on the first Page.goto, even though curl /
# pip / npm in the same container work fine via the env vars.
#
# Move the pip-installed entry point to camoufox-cli-bin and replace
# /usr/local/bin/camoufox-cli with the shim so PATH-based lookups (the
# only way the agent invokes it) flow through us transparently.
RUN mv /usr/local/bin/camoufox-cli /usr/local/bin/camoufox-cli-bin \
 && printf '%s\n' \
        '#!/bin/sh' \
        'proxy="${HTTPS_PROXY:-${https_proxy:-${HTTP_PROXY:-${http_proxy:-}}}}"' \
        'if [ -n "$proxy" ]; then' \
        '    for a in "$@"; do' \
        '        case "$a" in' \
        '            --proxy|--proxy=*) exec /usr/local/bin/camoufox-cli-bin "$@" ;;' \
        '        esac' \
        '    done' \
        '    exec /usr/local/bin/camoufox-cli-bin --proxy "$proxy" "$@"' \
        'fi' \
        'exec /usr/local/bin/camoufox-cli-bin "$@"' \
    > /usr/local/bin/camoufox-cli \
 && chmod +x /usr/local/bin/camoufox-cli

WORKDIR /workspace
