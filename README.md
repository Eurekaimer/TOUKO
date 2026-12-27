<p align="center">
  <img src="logo/touko-logo.png" alt="TOUKO — winking Touko Nanami in black ink" width="96" />
</p>

<h1 align="center">TOUKO</h1>

<p align="center">
  A local-first, Git-backed personal image host &amp; gallery — CLI, standalone browser mode, and native desktop GUI.
</p>

<p align="center">
  <a href="https://github.com/Eurekaimer/TOUKO/actions/workflows/ci.yml"><img src="https://github.com/Eurekaimer/TOUKO/actions/workflows/ci.yml/badge.svg" alt="CI" /></a>
  <a href="https://github.com/Eurekaimer/TOUKO/releases"><img src="https://img.shields.io/github/v/release/Eurekaimer/TOUKO?display_name=tag" alt="Release" /></a>
  <img src="https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&logoColor=white" alt="Go 1.27+" />
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-MITNC--1.0-blue.svg" alt="MITNC-1.0 License" /></a>
  <a href="https://awesomemygo.dev/apps/touko"><img src="https://awesomemygo.dev/badge.svg" alt="Listed on Awesome MyGo" height="20" /></a>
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

- **Git as the single source of truth** — Images and `.touko/assets/<id>.json` live in your repository. Rebuild the local index with `touko reindex` or check the committed images with `touko verify`.
- **Multi-repository unified library** — Connect multiple Git repositories (or branches) in one interface with capacity-aware routing and zero lock-in.
- **Native desktop and standalone browser frontends** — Shared logic lives in `internal/`; `apps/desktop` uses [MyGo 1.0](https://github.com/egoist/mygo) (GTK 4 / WebKitGTK 6 on Linux, WebView2 on Windows, WKWebView on macOS), while `apps/browser` ships a pure-Go browser mode with no GTK/WebKit link and `touko serve` remains as a compatible entry point. All share one embedded UI, workspace model and publication path and can be trimmed independently. The UI is monochrome and minimal, with a collapsible sidebar (button or `Ctrl+B`), centered gallery and fixed-size cards; it embeds `Monaspace Xenon`, a GB2312-level `LXGW WenKai` web subset and `Quicksand` wordmark, and moves repository-dialog documentation into circular `?` hover hints. Supports single-instance activation, remembered window geometry, fast Linux tray exit, native file picker, upload previews, OS default-app opening, and public-link display.
- **Cloudflare R2-first fast publish** — In the GUI/Webview, publishing uploads staged images straight to R2 in parallel (`PutObject` with `If-None-Match: *`) so your custom domain links are immediately live and copyable, while GitHub archival completes asynchronously in the background via a single fast-forward `git push` packfile — complete with per-image circular progress rings, ETA, and retry controls.
- **Smart WebP staging & cross-device R2 reuse** — Previewing WebP compression caches the encoded result so staging reuses it instead of re-encoding, and multi-image uploads ingest in parallel. R2 credentials are shared locally by bucket and optionally backed up via a GitHub Secret Gist (*note: Secret Gists are unlisted, not encrypted — treat the Gist URL as sensitive*).

## Performance

Local Git, 1,000 synthetic PNGs, five paired runs on Linux (i5-13500H). Times include starting a fresh CLI process. Both builds validate the same image content.

| Operation | Before, median | Current, median | Speedup |
| --- | ---: | ---: | ---: |
| Rebuild index | 1,213 ms | 56.7 ms | **21.4×** |
| Verify gallery | 1,198 ms | 55.9 ms | **21.4×** |
| Stage 10 images with SHA-256 | 26.7 ms | 13.6 ms | 1.96× |

These gains are **not** Internet upload speeds. On a local TLS fixture with 50 ms per request, ten-image GitHub publication took 395 ms vs PicGo Core's 758 ms, but one image took 290 ms vs 270 ms. [Startup, P50/P95, memory, R2, PicGo and reproduction](docs/benchmark.md).

<details>
<summary>Local CLI/HTTP scaling chart (0 / 100 / 1,000 committed assets)</summary>
<p align="center">
  <img src="docs/images/benchmark-cli.svg" alt="TOUKO local CLI/HTTP baseline" width="100%" />
</p>
</details>

## Quick Start

![Upload, publish and optional delivery paths](docs/images/touko-flow.svg)

Connect an existing GitHub gallery or initialize a local Git repository. Select or drop images, review the staged batch, then publish it as one commit. Local Git works offline and has no public URLs. With a public GitHub repository, copy a Raw or jsDelivr link after publication. The dashed R2 branch is optional: use a custom domain for delivery and `touko cloudflare sync` to backfill or repair the mirror. If a Git publication was interrupted, use `touko sync` to reconcile it first.

[Edit the workflow in Excalidraw](docs/images/touko-flow.excalidraw)

### Install

- **Prebuilt binaries** — Download from [GitHub Releases](https://github.com/Eurekaimer/TOUKO/releases) (`touko` CLI, `touko-browser` browser mode, and `touko-desktop` native GUI for Linux, macOS, and Windows).
- **Arch Linux** — Build with [packaging/PKGBUILD](packaging/PKGBUILD) (`makepkg -si`).
- **Build from source** — Requires Go 1.27.3+, Git (with `show-ref --exists`), and for the Linux desktop: GTK 4.14+, WebKitGTK 6.0, and `libwebp`; browser mode does not need WebKit. See [docs/build.md](docs/build.md) for layout and trimming:

```bash
make desktop   # bin/touko-desktop
make browser   # bin/touko-browser
make cli       # bin/touko
# or build all
make all
```

### Run

```bash
# Native desktop app (MyGo GUI, single-instance, system tray)
touko-desktop

# Standalone browser mode (local loopback HTTP only)
touko-browser --port 7788

# Compatible CLI entry point using the same core
touko serve --port 7788

# CLI workflow (offline local Git example)
touko repo init --local /tmp/my-gallery.git
touko add --webp --hash --tag travel --collection 2026 ./photo.png
touko commit -m "add photo"
touko ls
```

For GitHub repositories, sign in once via the desktop/Webview Settings dialog or run `touko auth login` (GitHub Device Flow / OAuth / `GITHUB_TOKEN`).

## Storage & Delivery

![Desktop, browser and CLI share one Go core](docs/images/touko-architecture.svg)

The desktop and browser share an embedded UI; the CLI calls the same Go services directly. Git stores the published gallery. SQLite can be rebuilt, but unpublished images and their journal belong to the workspace. [Excalidraw source](docs/images/touko-architecture.excalidraw)

- **Git repository layout**: new uploads default to `YYYYMMDDHHMMSS-NNNN.ext` in UTC (optional folder or original filename), with `.touko/assets/<id>.json` and `.touko/repository.json`.
- **Delivery channels**:
  - **GitHub Raw** and **jsDelivr** — available for public GitHub repositories (`raw.githubusercontent.com` / `cdn.jsdelivr.net`).
  - **Cloudflare R2** — optional S3-compatible mirror serving your own custom domain (`public_base_url`), supporting private GitHub repositories as the archive backend.
- **Release retention**: Prebuilt release assets are kept for the latest Stable, Alpha, and Beta channels respectively; Git tags, commits, release notes, and source archives are never deleted (see [docs/release.md](docs/release.md)).

## Documentation

- [Webview & Desktop Guide](docs/webview.md) — Browser UI, MyGo desktop app, multi-repository libraries, and workflows
- [Build & Frontend Layout](docs/build.md) — `apps/desktop`, `apps/browser`, `cmd/touko` artifacts, build commands, and trimming
- [CLI Usage](docs/usage.md) — Complete CLI flags, staging workflow, and JSON output contracts
- [GitHub & Cloudflare R2 Setup](docs/github.md) — GitHub authentication, repository setup, and R2 delivery
- [Publication & Atomicity](docs/publication.md) — Transactional commit journal and recovery invariants
- [Repository Format](docs/repository-format.md) — Git object layout, asset metadata, and index schema
- [Local State & Migration](docs/local-state.md) — Local cache layout; also see [Migration Guide](docs/migration.md)
- [Benchmarks](docs/benchmark.md) — Reproducible benchmark harness, paired before/after timings, PicGo comparison, and RSS profiling
- [Release & Cleanup](docs/release.md) — Per-channel release asset retention, dry-run checks, and building from historical tags
- [Code Guide](docs/code-guide.md) — Package layout and contributor map ([Function Reference](docs/function-reference.md))

## Credits & License

The [logo](logo/touko-logo.png) is a GPT Image 2 illustration of Touko Nanami. The sidebar, browser tab, tray and desktop icons all use the same monochrome line art. [Icon generation](docs/webview.md#7-视觉资源与设计).

Named after Touko Nanami from *Bloom Into You* (*Yagate Kimi ni Naru*). Embedded fonts — **Monaspace Xenon**, **LXGW WenKai** (GB2312-level web subset), and **Quicksand** (wordmark) — are licensed under SIL OFL. Native windowing is powered by [MyGo](https://github.com/egoist/mygo).

Released under the [MIT + NO CLAUDE License (MITNC-1.0)](LICENSE); not an OSI open-source license. Anthropic, Claude, and related automated systems are excluded from the grant.
