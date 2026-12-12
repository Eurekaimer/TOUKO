<p align="center">
  <img src="logo/touko-logo.png" alt="TOUKO" width="96" />
</p>

<h1 align="center">TOUKO</h1>

<p align="center">
  A local-first, Git-backed personal image host &amp; gallery — CLI, browser Webview, and native desktop GUI.
</p>

<p align="center">
  <a href="https://github.com/Eurekaimer/TOUKO/actions/workflows/ci.yml"><img src="https://github.com/Eurekaimer/TOUKO/actions/workflows/ci.yml/badge.svg" alt="CI" /></a>
  <a href="https://github.com/Eurekaimer/TOUKO/releases"><img src="https://img.shields.io/github/v/release/Eurekaimer/TOUKO?display_name=tag" alt="Release" /></a>
  <img src="https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&logoColor=white" alt="Go 1.27+" />
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-MIT-blue.svg" alt="MIT License" /></a>
  <a href="https://github.com/egoist/mygo?tab=readme-ov-file#awesome-mygo"><img src="https://img.shields.io/badge/Awesome-MyGo-00ADD8" alt="Awesome MyGo" /></a>
</p>

<p align="center">
  <strong>English</strong> · <a href="README_zh.md">简体中文</a>
</p>

---

**TOUKO** (**T**ransactional **O**bject **U**ploader, **K**eeper, **O**rganizer) stores your images and metadata in your own Git repositories. Changes are staged locally (`stage → commit → sync`) and published as a single atomic Git commit — with optional **Cloudflare R2** edge delivery and zero external database or CDN dependencies.

<p align="center">
  <img src="docs/images/webview-gallery.png" alt="TOUKO Gallery GUI" width="100%" />
</p>

## Highlights

- **Git as the single source of truth** — Images (`objects/...`) and JSON metadata (`meta/assets/<id>.json`) live in your own repositories. Local index caches are fully rebuildable (`touko reindex`) and verifiable (`touko verify`).
- **Multi-repository unified library** — Connect multiple Git repositories (or branches) in one interface with capacity-aware routing and zero lock-in.
- **Native desktop GUI & browser Webview** — Built on [MyGo 1.0](https://github.com/egoist/mygo) (GTK 4 / WebKitGTK 6 on Linux, WebView2 on Windows, WKWebView on macOS) sharing the exact same embedded UI and self-hosted fonts (`Kalam`, `Monaspace Xenon`, `LXGW WenKai`, `Quicksand`). Supports single-instance window activation, persisted window geometry, ~28 ms Linux tray exit, native file picker, large upload preview grid & lightbox, OS default-app image opening, and auto-displayed public links.
- **Cloudflare R2-first fast publish** — In the GUI/Webview, publishing uploads staged images straight to R2 in parallel (`PutObject` with `If-None-Match: *`) so your custom domain links are immediately live and copyable, while GitHub archival completes asynchronously in the background via a single fast-forward `git push` packfile — complete with per-image circular progress rings, ETA, and retry controls.
- **Smart WebP staging & cross-device R2 reuse** — Previewing WebP compression caches the encoded result so staging reuses it instead of re-encoding, and multi-image uploads ingest in parallel. R2 credentials are shared locally by bucket and optionally backed up via a GitHub Secret Gist (*note: Secret Gists are unlisted, not encrypted — treat the Gist URL as sensitive*).

## Performance (`v0.3.0`)

Measured on the same machine (`Intel Core i5-13500H`, 16 logical CPUs, Linux 7.3.8, Go 1.27.4, Git 2.56.1; medians of 3 runs). See [docs/benchmark.md](docs/benchmark.md) for full methodology, caveats, and reproduction commands.

| Workload | Pre-v0.3.0 (`3ae909e`) | `v0.3.0` (`463e4ce`) | Speedup |
| --- | ---: | ---: | ---: |
| **10-image publish → usable R2 public URL** *(100 ms/HTTP call fixture)* | 3.56 s | **0.20 s** | **17.6×** |
| **10-image GitHub REST API commit** *(100 ms/HTTP call fixture)* | 2.65 s | **0.92 s** | **2.9×** |
| **1-image WebP + SHA-256 stage after preview estimate** *(1920×1080 PNG, q=82)* | 106.5 ms | **10.4 ms** | **10.2×** |
| **10-image WebP + SHA-256 batch stage after estimates** *(1920×1080 PNG, q=82)* | 1,043.7 ms | **90.5 ms** | **11.5×** |
| **10-image cold WebP + SHA-256 batch stage** *(no prior estimate, parallel ingest)* | 1,063.1 ms | **416.6 ms** | **2.6×** |
| **Local CLI/HTTP 1,000-asset gallery** (`scripts/benchmark.py`) | `commit` 277.4 ms | `commit` **266.4 ms**, `http_state` **12.2 ms**, 20-img `image_bytes` **14.4 ms** | — |
| **5-platform GitHub Actions Release** | 7m 37s (`v0.2.0`) | **2m 15s** (`v0.3.0`) | **3.4×** |

<details>
<summary>Local CLI/HTTP scaling chart (0 / 100 / 1,000 committed assets)</summary>
<p align="center">
  <img src="docs/images/benchmark-cli.svg" alt="TOUKO local CLI/HTTP baseline" width="100%" />
</p>
</details>

## Quick Start

### Install

- **Prebuilt binaries** — Download from [GitHub Releases](https://github.com/Eurekaimer/TOUKO/releases) (`touko` CLI + `touko-desktop` GUI for Linux, macOS, and Windows).
- **Arch Linux** — Build with [packaging/PKGBUILD](packaging/PKGBUILD) (`makepkg -si`).
- **Build from source** — Requires Go 1.27.3+, Git (with `show-ref --exists`), and on Linux: GTK 4.14+, WebKitGTK 6.0, and `libwebp` (see [docs/webview.md](docs/webview.md)):

```bash
go build -o touko ./cmd/touko
go build -o touko-desktop ./cmd/touko-desktop
```

### Run

```bash
# Native desktop app (MyGo GUI, single-instance, system tray)
touko-desktop

# Browser Webview (local loopback HTTP only)
touko serve --port 7788

# CLI workflow (offline local Git example)
touko repo init --local /tmp/my-gallery.git
touko add --webp --hash --tag travel --collection 2026 ./photo.png
touko commit -m "add photo"
touko url <asset-id>
```

For GitHub repositories, sign in once via the desktop/Webview Settings dialog or run `touko auth login` (GitHub Device Flow / OAuth / `GITHUB_TOKEN`).

## Storage & Delivery

- **Git repository layout**: `objects/<namespace>/<timestamp>-<shortid>.<ext>` (or optional folder / original filename) alongside `meta/assets/<id>.json` and `meta/repository.json`.
- **Delivery channels**:
  - **GitHub Raw** and **jsDelivr** — available for public GitHub repositories (`raw.githubusercontent.com` / `cdn.jsdelivr.net`).
  - **Cloudflare R2** — optional S3-compatible mirror serving your own custom domain (`public_base_url`), supporting private GitHub repositories as the archive backend.
- **Release retention**: Prebuilt release assets are kept for the latest Stable, Alpha, and Beta channels respectively; Git tags, commits, release notes, and source archives are never deleted (see [docs/release.md](docs/release.md)).

## Documentation

- [Webview & Desktop Guide](docs/webview.md) — Browser UI, MyGo desktop app, multi-repository libraries, and workflows
- [CLI Usage](docs/usage.md) — Complete CLI flags, staging workflow, and JSON output contracts
- [GitHub & Cloudflare R2 Setup](docs/github.md) — GitHub authentication, repository setup, and R2 delivery
- [Publication & Atomicity](docs/publication.md) — Transactional commit journal and recovery invariants
- [Repository Format](docs/repository-format.md) — Git object layout, asset metadata, and index schema
- [Local State & Migration](docs/local-state.md) — Local cache layout; also see [Migration Guide](docs/migration.md)
- [Benchmarks](docs/benchmark.md) — Reproducible benchmark harness, `v0.3.0` timings, and RSS profiling
- [Release & Cleanup](docs/release.md) — Per-channel release asset retention, dry-run checks, and building from historical tags
- [Code Guide](docs/code-guide.md) — Package layout and contributor map ([Function Reference](docs/function-reference.md))

## Credits & License

Named after Touko Nanami from *Bloom Into You* (*Yagate Kimi ni Naru*). Embedded fonts — **Kalam** (hero headline), **Monaspace Xenon**, **LXGW WenKai**, and **Quicksand** (wordmark) — are licensed under SIL OFL. Native windowing is powered by [MyGo](https://github.com/egoist/mygo).

Licensed under the [MIT License](LICENSE).
