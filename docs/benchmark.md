# Performance and reproducible benchmarks

## Current Linux measurements

Intel Core i5-13500H, 16 logical CPUs, 15.34 GiB RAM, Linux 7.3.8-1-cachyos x86-64, Go 1.27.5-X:nodwarf5, Git 2.98, Python 3.14.10, Node 26.15. Local fixtures lived on tmpfs. These are fresh processes with a warm host page cache, not cold boots. No CPU pinning or global cache flush. Downloads were outside the measurements; loopback requests did not use an external proxy. Times are **P50 / P95 in ms** unless stated otherwise. Speedup is old median divided by new median. For paired runs, order alternates, P50 is the median and P95 the nearest rank. With five samples P95 is the maximum.

### Startup, gallery and preview

| Endpoint | Before | Current | Speedup |
| --- | ---: | ---: | ---: |
| Desktop mapped (5) | 177.93 / 835.23 | 168.05 / 179.06 | 1.06× |
| Desktop first nonblank frame (5) | 483.59 / 1208.84 | 480.58 / 500.96 | 1.01× |
| Browser service through HTML (30) | 6.79 / 8.08 | 5.68 / 6.59 | 1.20× |
| Browser through HTML then gallery JSON (30) | 8.01 / 9.58 | 6.93 / 7.84 | 1.16× |
| CLI `--version` through exit (30) | 4.18 / 4.93 | 3.84 / 4.76 | 1.09× |
| First WebP thumbnail (30) | 20.27 / 24.36 | 20.16 / 24.39 | 1.01× |
| Cached thumbnail (30) | 0.75 / 0.99 | 0.82 / 1.01 | 0.91× |
| Original preview bytes (30) | 3.03 / 3.49 | 3.03 / 3.37 | 1.00× |

One committed 2560×1600 PNG, fresh profile and copied state per launch. HTTP timing ends on the full response, not browser paint. The two thumbnail responses must match; original bytes must match the input. Xvfb 1440×960, X11 and private D-Bus: sample the visible window every 10 ms plus capture overhead. First content requires >34 colors and ≥9 dark pixels in a 160×100 downsample. It is not proof that input or thumbnails are ready. The 3 ms desktop median change is smaller than the sampling interval; the baseline includes first-session initialization. A separate first launch of the installed candidate in a fresh D-Bus session took 1,238 ms to content. **No reliable GUI acceleration is established.**

| Memory or size | Before | Current | PicGo |
| --- | ---: | ---: | ---: |
| Desktop process-tree PSS, MiB (P50 / P95) | 337.97 / 341.05 | 343.24 / 348.17 | 339.52 / 342.95 |
| Browser service PSS, MiB (no browser process) | 19.43 / 21.44 | 19.55 / 19.58 | — |
| Desktop executable, bytes | 32,579,847 | 32,510,215 | 151,736,800 (AppImage) |
| Browser executable, bytes | 22,778,119 | 22,737,159 | — |
| CLI executable, bytes | 30,228,743 | 30,204,167 | — |

PicGo 3.1.0: the complete official AppImage matched the SHA-256 below. The extracted AppRun mapped a **64×64 floating uploader** in 712.92 / 1,188.44 ms (5); no comparable gallery frame appeared. PSS sums `/proc/*/smaps_rollup` across descendants 1.1 s after that mapping or TOUKO content, not peak. The AppImage bundles Electron; TOUKO executables exclude system GTK/WebKit. Neither memory nor package size represents equivalent functionality. PicGo Core 3.3.4 `--version` took 181.86 / 190.56 ms vs TOUKO 3.75 / 4.2 ms in the separate upload harness (3).

### Local Git end to end

Deterministic 256×192 PNGs. Fresh CLI per operation; `find bench` includes JSON output for every match. Browser timing here starts the server and fetches `/api/state` directly. `add --hash` runs against a copied workspace and checks staged count before resetting. `verify` and `reindex` validate every referenced object. The main gain comes from streaming Git blobs through one bounded batch reader rather than spawning a process per object. Staging no longer rewrites unchanged committed rows.

| Operation | 1,000 before (5) | 1,000 current (5) | Speedup | 10,000 before → current (one observation each) |
| --- | ---: | ---: | ---: | ---: |
| Gallery state | 17.34 / 23.14 | 15.08 / 16.14 | 1.15× | 135.91 → 96.11 |
| Search | 18.55 / 18.89 | 14.95 / 15.78 | 1.24× | 146.89 → 95.26 |
| Verify | 1197.80 / 1208.88 | 55.85 / 58.27 | 21.45× | 11427.56 → 368.72 |
| Rebuild index | 1212.77 / 1225.91 | 56.66 / 73.06 | 21.40× | 12163.82 → 386.91 |
| Stage one | 21.70 / 28.70 | 12.19 / 12.89 | 1.78× | 177.79 → 67.29 |
| Stage ten | 26.66 / 28.46 | 13.59 / 14.23 | 1.96× | 182.23 → 69.47 |

10,000-image service PSS rose from 38.83 to 41.51 MiB. No tail estimate from a single observation. The separate `benchmark.py` chart uses three current samples per size: at 1,000 assets a ten-image local commit took 79.68 ms (old single observation 243.68 ms). Small, compressible fixtures favor metadata-heavy improvements; larger images and physical disk flushes can dominate.

### Isolated upload comparison, not WAN performance

Real CLI processes, **simulated endpoints** in a loopback-only network namespace. Each cell below gives **P50 / P95 ms (images/s at P50)**. One warm-up then three samples, linear interpolation at `(n−1)p`. Identical deterministic PNGs (seed 20261018), 1,598 bytes for one and 16,016 bytes for ten. The delay is applied per HTTP request, not per file; no bandwidth cap, congestion, CDN propagation, retries or public GitHub/Cloudflare latency is modeled.

| Route / images / delay | Before | Current | Speedup | PicGo Core 3.3.4 |
| --- | ---: | ---: | ---: | ---: |
| GitHub / 1 / 0 ms | 35.4 / 39.6 (28.3) | 36.7 / 37.3 (27.3) | 0.96× | 223.6 / 224.9 (4.5) |
| GitHub / 10 / 0 ms | 42.4 / 46.4 (235.8) | 45.1 / 47.2 (221.6) | 0.94× | 249.9 / 250.8 (40.0) |
| GitHub / 1 / 50 ms | 286.1 / 289.0 (3.5) | 289.9 / 290.3 (3.4) | 0.99× | 270.3 / 284.7 (3.7) |
| GitHub / 10 / 50 ms | 400.2 / 406.3 (25.0) | 395.2 / 395.9 (25.3) | 1.01× | 757.6 / 767.1 (13.2) |
| R2 / 1 / 0 ms | 50.5 / 56.1 (19.8) | 39.8 / 41.7 (25.1) | 1.27× | 258.7 / 264.6 (3.9) |
| R2 / 10 / 0 ms | 77.6 / 78.9 (128.9) | 52.9 / 54.7 (188.9) | 1.47× | 270.3 / 271.2 (37.0) |
| R2 / 1 / 50 ms | 551.6 / 566.3 (1.8) | 493.8 / 494.9 (2.0) | 1.12× | 307.5 / 313.9 (3.3) |
| R2 / 10 / 50 ms | 1175.6 / 1180.8 (8.5) | 1011.3 / 1016.1 (9.9) | 1.16× | 308.8 / 317.2 (32.4) |

TOUKO runs `add` then `commit`, one atomic publication with parallel blobs. PicGo starts once and uses one Contents PUT/commit per image. The R2 rows compare **GitHub plus R2** with **R2 only** via `@tianlelyd/picgo-plugin-cloudflare-r2@1.0.1`. Both Git tree blobs and mirrored SHA-256 values are checked where applicable. Ten new mirrors required 30 instead of 40 S3 HEADs: reconciliation now performs the strict post-write check once. GitHub still needs blob, tree, commit, branch check and ref update; one image is slower with 50 ms delay. Neither a GitHub-only speedup nor a universal 10× improvement is demonstrated. No public repository push, live R2 write or user gallery was used.

## Reproduce the paired measurements

Use the same host, toolchain and build flags for both source snapshots. `OLD` and `NEW` below contain all three executables, not source files. The pre-change baseline was a working tree, not a released tag: `f1fc6f7` is the common build stamp, not an identifier for the uncommitted changes. Its CLI SHA-256 was `8af27cea7ea0d9a96e441191fcbd8617c92fae3c5f98f2c5e6163e1adc527373`.

```bash
# In each respective source directory:
# make -j3 COMMIT=f1fc6f7 all BIN_DIR=/tmp/touko-before
# make -j3 COMMIT=f1fc6f7 all BIN_DIR=/tmp/touko-after
OLD=/tmp/touko-before NEW=/tmp/touko-after
W=$(mktemp -d)
python3 scripts/benchmark-paired.py "$OLD" "$NEW" --repeat 30 > "$W/start.json"
python3 scripts/benchmark.py --root "$W/data" --binary "$OLD/touko" \
  --counts 1000,10000 --batch 10 --repeat 1 --prepare-only
for n in 1000 10000; do
  runs=5; if [ "$n" = 10000 ]; then runs=1; fi
  python3 scripts/benchmark-paired.py "$OLD" "$NEW" --repeat "$runs" \
    --dataset "$W/data/datasets/$n" --deep > "$W/$n.json"
done
python3 scripts/benchmark.py --root "$W/cli" --binary "$NEW/touko" \
  --counts 0,100,1000 --repeat 3 --batch 10
python3 scripts/plot-benchmark.py --benchmark "$W/cli/benchmark.json" --out-dir "$W"
```

For desktop measurements install Pillow, python-xlib, Xvfb and D-Bus. Download the [official PicGo 3.1.0 Linux x86-64 AppImage](https://github.com/Molunerfinn/PicGo/releases/tag/v3.1.0) as `$W/PicGo.AppImage`. The extracted AppDir runs the bundled Electron; this omits FUSE mount/decompression, not an estimate of those costs. Do **not** run the desktop harness on your normal display.

```bash
(cd "$W" && echo 'b747027f7fdcea415840cf0e27317f5abe99f65727a2bd6cf1940f32cabbc135  PicGo.AppImage' | sha256sum -c - &&
 chmod +x PicGo.AppImage && ./PicGo.AppImage --appimage-extract)
env -u WAYLAND_DISPLAY GDK_BACKEND=x11 GTK_A11Y=none \
  xvfb-run -a -s '-screen 0 1440x960x24 -noreset -nolisten tcp' \
  dbus-run-session -- sh -c 'out=$1; shift; python3 scripts/benchmark-paired.py "$@" > "$out"' \
  sh "$W/desktop.json" "$OLD" "$NEW" --desktop --picgo "$W/squashfs-root" --repeat 5
```

Upload comparisons require Linux user, mount and network namespaces, OpenSSL, Git, Node and the two npm packages. Install dependencies outside the timed run. No personal credentials, remote repository or bucket are required.

```bash
npm install --prefix "$W/core" --no-save picgo@3.3.4 @tianlelyd/picgo-plugin-cloudflare-r2@1.0.1
for build in "$OLD" "$NEW"; do
  python3 scripts/picgo_benchmark.py --binary "$build/touko" \
    --picgo-dir "$W/core/node_modules" --repeat 3 --latencies 0,50 \
    --output "$W/$(basename "$build").json"
done
```

The sections below document earlier releases and other workloads. Do not combine their speedups with the paired results.

## Linux comparison with v0.3.0

![Linux desktop and local Git performance against v0.3.0](images/linux-v0.3.0-comparison.svg)

The reference is the installed Linux x86-64 v0.3.0 release (`463e4ce`,
Go 1.27.4); the candidate is a local stripped, trimpath build (Go 1.27.5,
CGO disabled, `mygo_noinspector` for desktop). Sizes are executable bytes,
not archive sizes or system GTK/WebKit dependencies. Both executables embed
the same Web assets separately. The two Chinese WOFF2 files went from
12,013,848 to 3,139,116 bytes combined. Subsetting retained each source
font's GB2312 coverage plus interface text, with system font fallback.

- GUI: i5-13500H, Xvfb 1440×950, isolated home directories, one warm-up
  excluded, five alternating process launches per build and scenario. No OS
  cache flush. Sample the mapped window every ~14 ms plus capture overhead;
  the first 160×100 downsample with more than 34 colors and at least 9 dark
  pixels (all channels below 150) is a content-frame proxy, **not** time to
  interactive or complete image decoding. Sample the actual descendant tree
  about 1.1 s later using `smaps_rollup`. The ten-image case uses 960×600
  JPEGs in one local Git gallery. Xvfb graphics drivers and shared libraries
  make absolute PSS machine-specific.
- CLI/HTTP: `scripts/benchmark.py --counts 100 --repeat 3 --batch 3` with
  separate fresh roots and `--binary` pointing at each build. Each
  `image_bytes` sample is one full, hash-checked image GET. Small differences
  in CLI startup and staging are not evidence of a stable speedup.
- This comparison is independent of PicGo, Cloudflare and WAN performance.
  Do not label the candidate with a release tag until measured on that build.

`scripts/benchmark.py` measures the real `touko` binary against new local Git
galleries. It answers a narrow question: how long do local startup, state,
original-image, find, reindex, batch-add and commit operations take at a few
known gallery sizes?

It does not measure the browser UI or GitHub. HTTP samples cover the loopback
request, response body and origin byte read only. JavaScript, layout, paint,
image decode and remote publication are outside this harness.

The script uses only the Python standard library, refuses to reuse an existing
gallery or state directory, and retains every generated fixture, gallery, state
and timing for inspection. It creates files only under the caller-supplied root;
choose a root outside the repository (or an ignored path) and never commit that
output.

## Requirements

- Linux (the HTTP and RSS workflows use Linux loopback and `/proc`).
- Go, Git and Python 3 available on `PATH`.
- Go module dependencies already cached: the build is forced offline with
  `GOPROXY=off` and `GOTOOLCHAIN=local`, matching `examples/demo.sh`.
- A fresh root directory. An empty temporary directory is the intended choice.

The child environment used for every Go, Git, CLI and server process has
`GITHUB_TOKEN`, `GH_TOKEN` and `TOUKO_HOME` removed. Every TOUKO invocation gets
an explicit `--state-dir`, so an ambient workspace cannot be selected.

## Full default run

From the repository root:

```bash
ROOT=$(mktemp -d "${TMPDIR:-/tmp}/touko-benchmark.XXXXXXXX")
python3 scripts/benchmark.py --root "$ROOT"
```

Defaults:

| Option | Default | Meaning |
| --- | --- | --- |
| `--counts` | `0,100,1000` | Committed gallery cardinalities |
| `--repeat` | `3` | Independent samples per metric and per cardinality |
| `--batch` | `10` | Images staged and committed per mutating repetition |
| `--binary` | build | Build `touko` into `ROOT/bin/touko` |
| `--prepare-only` | off | Build fixtures and committed galleries, then stop |

`--root` must not exist or must be an empty directory. A symlink or nonempty
directory is refused before any file is created. The root is retained after
success or failure; the script never deletes it.

An existing binary can be measured instead of building one:

```bash
ROOT=$(mktemp -d "${TMPDIR:-/tmp}/touko-benchmark.XXXXXXXX")
python3 scripts/benchmark.py --root "$ROOT" \
  --binary /absolute/path/to/touko \
  --counts 0,100,1000 --repeat 3 --batch 10
```

Generate fixtures and desktop-ready committed states without timing:

```bash
ROOT=$(mktemp -d "${TMPDIR:-/tmp}/touko-fixtures.XXXXXXXX")
python3 scripts/benchmark.py --root "$ROOT" --counts 1000 --prepare-only
```

The machine-readable manifest is always `ROOT/benchmark.json`. On success the
script prints the manifest path, fixture paths, desktop state paths and medians.
With `--prepare-only`, stdout lists each dataset's `images/` and `batch/` paths
and each baseline state/gallery path. On failure it prints the error and the
retained root; no partial manifest is written.

## Deterministic fixtures and fresh galleries

Fixtures are 8-bit RGB PNGs generated with Python's `struct`, `zlib` and
`hashlib` only. The fixed seed is `20261018`; dimensions are `256x192`. Use the
same zlib version when comparing byte-for-byte corpus hashes; both build-time
and runtime zlib versions are recorded. Every fixture index has distinct bytes,
and the script refuses to continue if it generates duplicate image hashes.

For each cardinality `N`, the script builds, outside all timed sections:

1. `datasets/N/images/bench-000001.png` through `bench-N.png`.
2. `datasets/N/batch/` with `--batch` further distinct images, indexed after the
   baseline images.
3. `datasets/N/gallery.git`, a fresh bare local repository.
4. `datasets/N/state`, initialized, committed and verified at exactly `N`
   assets with no staged changes.
5. `datasets/N/verify-state`, an independent state recovered by `repo use` and
   `sync` from that gallery, used to check Asset identity recovery.

The script also records an aggregate SHA-256 over every fixture's name, digest
and size. Re-running with the same seed, dimensions, counts and batch size
should reproduce the same per-dataset aggregates.

Baseline construction uses one `repo init`, chunked `add` calls, one `commit`
when `N > 0`, `verify`, and a fresh-state `sync`. None of this setup, validation
or gallery copying is inside a timing sample.

## Retained layout

```text
ROOT/
  benchmark.json                     manifest and all raw samples
  bin/touko                          built CLI unless --binary was used
  datasets/N/images/                 deterministic fixture images
  datasets/N/batch/                  distinct images for mutating repetitions
  datasets/N/state/                  committed state, clean, profiling-ready
  datasets/N/gallery.git             committed baseline gallery
  datasets/N/verify-state/           independent sync/recovery state
  runs/N/rep-XX/read-state/          fresh state for read-only samples
  runs/N/rep-XX/gallery.git          independent clone for add + commit
  runs/N/rep-XX/mutate-state/        state for that clone
  runs/N/rep-XX/verifier-state/      fresh state after the mutation commit
```

`--prepare-only` creates `benchmark.json` and the `datasets/` tree, but no
`runs/` directories and no measurements. Full runs create one `runs/N/rep-XX`
directory per repetition.

## Metrics

All timing values are seconds from `time.perf_counter()`. Each metric keeps
every raw sample plus `median_seconds`, `min_seconds` and `max_seconds`.

| Key | Operation | Timed section |
| --- | --- | --- |
| `startup_state` | New `touko serve --port 0 --no-open` process | Spawn through complete `/api/state` response body |
| `http_state` | Same server process, second `/api/state` | Request through complete response body |
| `image_bytes` | `GET /api/assets/UUID/image` for a committed Asset | Request through complete origin-image body |
| `find` | Fresh CLI process: `find bench --json` | Process spawn through exit |
| `reindex` | Fresh CLI process: `reindex --json` | Process spawn through exit |
| `batch_add` | Fresh CLI process: `add` of the batch files | Process spawn through exit |
| `commit` | Fresh CLI process: `commit -m ... --json` | Process spawn through exit |

The startup sample uses the real service banner
(`TOUKO Webview: http://127.0.0.1:PORT` and `State: ...`), verifies that the
printed state is the explicit benchmark state, and uses port `0` with
`--no-open`. The process is stopped with `SIGTERM` and a bounded wait in a
`finally` block; a process needing `SIGKILL` fails the benchmark.

HTTP state samples run on the server that just completed startup, so they
measure warm state loading rather than another cold process. Image bytes are
checked after the clock stops: status, `Content-Type`, size and full SHA-256
must match the Asset. Browser loading is never inferred from these samples.

The `image_bytes` samples intentionally do not send `If-None-Match`; they measure
the first origin read. The live server uses the staged identity, legacy digest
or Git blob ID as its preview ETag and requests private revalidation. A matching
`If-None-Match` returns `304` without streaming the image again. This saving is
a UI behavior, not part of the first-read number; measure it separately.

At cardinality `0` there is no committed Asset to request, so `image_bytes`
has no samples and carries a `skipped` reason.

Add and commit run against a separate clone of the same `N` baseline in every
repetition. They are not cumulative: each repetition begins at `N`, stages the
same batch size, and commits once. Find and reindex use a fresh state per
repetition; reindex runs after the find sample.

## Semantic checks

The benchmark fails immediately on a subprocess, HTTP, JSON or invariant error.
Checks performed outside timed sections include:

- `/api/state` reports `initialized: true`, exactly `N` committed Assets, an
  empty change list and a nonempty HEAD.
- `find bench` returns exactly `N` committed Assets.
- `reindex` reports the baseline HEAD and `N` Assets, and leaves staging clean.
- Baseline `verify` finds `N` Assets and `N` distinct object placements; a fresh
  baseline sync recovers the same Asset identities.
- Batch `add` stages exactly `--batch` additions and does not move HEAD or change
  the staging base.
- `commit` publishes exactly `--batch` changes for `N + batch` Assets, moves
  HEAD once, and leaves the change list empty.
- An independent fresh state `sync` and `verify` after the commit recover
  `N + batch` Assets and object placements.
- Fixture image bytes are distinct; generated image bytes returned over HTTP
  match the Asset content hash exactly.

## Reading the manifest

```bash
python3 -m json.tool "$ROOT/benchmark.json"
```

Main fields:

- `parameters`: counts, repeat, batch, seed, dimensions, prepare-only flag.
- `environment`: OS, kernel, CPU model and count, memory, Go/Git/Python
  versions (including zlib), source revision and a tree dirty flag. The flag
  covers tracked and untracked changes; file names are deliberately not recorded.
- `binary`: path, size, SHA-256, whether the benchmark built it, and build time.
- `fixtures.datasets.N`: exact image/batch paths, counts, aggregate SHA-256 and
  total bytes.
- `baselines.N`: exact state, gallery and verify-state paths, HEAD and counts.
- `runs.N`: exact per-repetition paths and HEAD before/after each commit.
- `measurements.N.metrics.M`: raw `samples` and their medians for cardinality
  `N`.
- `measurements.N.checks`: observed cardinalities and invariant summaries.
- `desktop_profiling`: build, launch and profiler commands for the prepared
  states.

Observed values below come from local smoke runs, not CI performance thresholds.
Keep the retained `benchmark.json` with any comparison; the source checkout's
revision may differ from an explicitly supplied `--binary`, whose hash is recorded.

### Charts

`scripts/plot-benchmark.py` renders retained measurements as dependency-free SVG.
It reads `benchmark.json` and optional RSS JSONL files:

```bash
python3 scripts/plot-benchmark.py \
  --benchmark "$ROOT/benchmark.json" \
  --rss "0=$ROOT/profiles/0.jsonl" \
  --rss "1000=$ROOT/profiles/1000.jsonl" \
  --out-dir docs/images
```

The script writes `benchmark-cli.svg` and, when RSS inputs are supplied,
`benchmark-memory.svg`. It omits a metric with no measurement instead of
inventing a point, and the memory chart uses the per-process RSS values directly.
Keep the source JSON with any published chart.

### Observed `v0.3.0` acceleration and local CLI/HTTP baseline (`463e4ce` vs `3ae909e`)

Measured on one machine (`13th Gen Intel Core i5-13500H`, 16 logical CPUs, 16 GB RAM, Linux `7.3.8-1-cachyos`, `go1.27.4`, `git 2.56.1`, Python `3.14.10`; clean tree `463e4ce` vs pre-v0.3.0 baseline `3ae909e`, medians of 3 independent runs unless noted). Values are descriptive of this machine and corpus, not hard thresholds.

#### 1. Local CLI/HTTP baseline (`scripts/benchmark.py`, batch 10)

The README chart is regenerated from the current three-run CLI/HTTP manifest, not from the historical `v0.3.0` table below.

| Assets | Build | startup_state | http_state | image_bytes (20 GETs) | find | reindex | batch_add (10) | commit (10) |
| ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 0 | `3ae909e` | 5.3 ms | 0.7 ms | n/a | 5.7 ms | 12.4 ms | 6.0 ms | 43.4 ms |
| 0 | **`v0.3.0`** | 5.9 ms | 0.7 ms | n/a | 5.4 ms | 12.6 ms | 6.3 ms | **24.5 ms** |
| 100 | `3ae909e` | 7.9 ms | 2.2 ms | 4.6 ms | 8.3 ms | 141.8 ms | 8.7 ms | 71.9 ms |
| 100 | **`v0.3.0`** | 7.4 ms | 2.2 ms | 4.9 ms | 7.5 ms | 143.8 ms | 9.4 ms | **51.2 ms** |
| 1000 | `3ae909e` | 18.4 ms | 12.4 ms | 13.9 ms | 17.2 ms | 1,264.7 ms | 26.3 ms | 277.4 ms |
| 1000 | **`v0.3.0`** | 18.6 ms | 12.2 ms | 14.4 ms | 19.7 ms | 1,256.1 ms | 31.3 ms | **266.4 ms** |

#### 2. WebP + SHA-256 staging reuse and parallel batch ingest (loopback Webview)

Measured through real `touko serve` HTTP endpoints (`POST /api/webp/estimate` → `POST /api/upload`, `convert_webp=true`, `webp_quality=82`, `compute_hash=true`) on deterministic `1920×1080` ~6.4 MB PNGs (medians of 3 independent runs):

| Scenario | Pre-v0.3.0 (`3ae909e`) | `v0.3.0` (`463e4ce`) | Speedup |
| --- | ---: | ---: | ---: |
| 1-image `/api/upload` after `/api/webp/estimate` | 106.5 ms | **10.4 ms** | **10.2×** |
| 10-image batch `/api/upload` after `/api/webp/estimate` | 1,043.7 ms | **90.5 ms** | **11.5×** |
| 10-image cold `/api/upload` (no prior estimate, parallel ingest) | 1,063.1 ms | **416.6 ms** | **2.55×** |

In-process microbenchmark (`go test -bench=BenchmarkWebPEstimateHit -benchmem ./internal/webview/...`): **`32,012 ns/op` (`32.0 µs/op`)**, `47,047 B/op`, `77 allocs/op` on cache hit.

#### 3. 10-image publish with 100 ms injected latency per remote call

Using the same 100 ms-per-call injected-latency methodology as the historical remote-path fixture below (Go `internal/app` test fixture over real bare Git + `fakeMirror`, 10 staged images per commit, medians of 3 runs):

| Publish path (10 images, 100 ms / remote HTTP call) | Pre-v0.3.0 (`3ae909e`) | `v0.3.0` (`463e4ce`) | Speedup |
| --- | ---: | ---: | ---: |
| Time to usable Cloudflare R2 public URL | 3,555.9 ms | **201.8 ms** *(R2-first 8-way `PutObject(If-None-Match: *)`)* | **17.6×** |
| GitHub REST API commit only | 2,652.8 ms | **922.8 ms** *(8-worker parallel blob pool)* | **2.87×** |
| GitHub REST API + R2 full sync (CLI `commit`) | 3,555.9 ms | **1,825.3 ms** *(parallel blobs + conditional PUT)* | **1.95×** |

In addition, when a managed local clone is ready, `v0.3.0` archives GitHub changes with a single fast-forward `git push` packfile (`pack.compression=1`, `pack.window=0`) instead of `N + 3` GitHub REST API round-trips. In operational checks on the same release line, Linux MyGo tray shutdown measured **`~28 ms`** (D-Bus smoke) and the 5-platform GitHub Actions Release workflow dropped from **`7m 37s`** (`v0.2.0`) to **`2m 15s`** (`v0.3.0`, Run `48970886258`).

### Historical observed local CLI/HTTP baseline (pre-v0.3.0)

One machine only: Intel 20-logical-CPU host, 32 GB RAM, Linux 7.2.9, Go 1.27.1,
Git 2.56.0, Python 3.14.7, local Git backend, 3 repetitions, batch 10. Values are
medians in milliseconds from a retained `benchmark.json`; they are descriptive,
not thresholds. Warm page cache and this synthetic corpus apply.

| Assets | startup_state | http_state | image_bytes | find | reindex | batch_add | commit |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 0 | 3.5 | 0.5 | n/a | 2.7 | 9.6 | 4.0 | 91.3 |
| 100 | 4.6 | 1.4 | 7.5 | 4.4 | 189.7 | 6.1 | 371.2 |
| 1000 | 11.8 | 8.0 | 22.5 | 12.1 | 1791.6 | 16.3 | 2844.9 |

`reindex` and `commit` grow faster than the read-only paths because they walk and
rewrite repository metadata. This baseline records that shape; it does not make
those operations targets for speculative optimization.

### Local preview when the clone lags the indexed HEAD

A real 202-image gallery was served read-only from `serve --no-open` on the same
host. Its GitHub clone was one commit behind the indexed HEAD, so the old code
could not read the indexed Git objects and fell back to GitHub API blob reads.
After the local working-tree verification fix, 20 sequential
`GET /api/assets/<id>/image` requests took **0.227 s** total, one cold request
took **8 ms**, and an `If-None-Match` revalidation returned 304 in **2 ms**.
The same 20-image sequence took **98.4 s** before the fix. These are local clone,
hash verification and loopback HTTP measurements; they exclude GitHub/R2
transfer latency and browser rendering.

### Remote-path comparison with injected latency

Four behaviours cannot be measured by the local CLI harness, so they were
measured with Go test fixtures on a 100-Asset gallery: an in-process Git Data
API serving a real bare repository, a real local clone, and 100 ms charged per
HTTP request or mirror call. The clone's GitHub URL was rewritten to the local
bare repository, so the production Git path ran without network. Numbers are
single-run descriptions of this machine, not thresholds.

| Path | Requests / calls | Wall time |
| --- | ---: | ---: |
| Capacity preview through GitHub API | 103 HTTP | 1.63 s |
| Capacity preview through local Git objects | 0 HTTP | 26 ms |
| Candidate metadata reads without reuse | 102 blob reads | 305 ms |
| Candidate metadata reads reusing the base | 1 blob read | 25 ms |
| R2 sync of 100 objects (4 at a time) | 300 mirror ops | 11.8 s |

The last row is not directly comparable to a serial implementation that was not
run; its serial floor is 300 × 100 ms = 30 s, so the measured wall time shows
that batches really overlap. The R2 row also made 204 API requests because a
full sync reads the metadata snapshot and every image blob not available
locally; an automatic post-commit mirror of new adds reads the staged payload
instead.

These fixtures establish request counts and proportional cost. They do not
measure real GitHub or R2 latency, rate limits, browser rendering, image
encoding, or a complete five-second publish; an isolated writable remote was
not available, so no end-to-end remote timing is claimed here.

### Remote upload comparison

`scripts/benchmark-upload.py` measures an old and a new build with R2 off and
on, three repetitions per group. It builds temporary instrumented copies of the
specified source checkouts; normal TOUKO builds and CLI output are unchanged.
Each cell uses a separate branch, state directory and R2 namespace. Both builds
receive the same ordered corpus and WebP setting. The run stops a cell on its
first failed add or commit instead of mixing staged images into later samples.
An R2-on cell is successful only when the commit reports a Cloudflare result
with status `synced` and zero failed/pending items; TOUKO treats mirror errors
as non-fatal to the commit, so exit code alone is not proof that R2 ran.

There are two R2 modes.

**Private mode (default).** Use a private, disposable GitHub repository and a
private, dedicated R2 bucket, especially when the input images contain
screenshots. The script requires `--r2-bucket-private`, refuses the repository
and bucket in the default workspace config when it can read that config, and
requires a `https://*.invalid` `--r2-public-base` placeholder. That placeholder
is benchmark metadata only: it does not make objects in a public bucket private.
The script probes access but cannot verify a bucket's public-access settings or
identify other production repositories or buckets.

**Published mode (`--published-mapping`).** This mode exists only for a corpus
whose bytes are already public. It reads the default workspace
`cloudflare.endpoint`, `cloudflare.bucket` and `cloudflare.public_base_url`;
`--r2-bucket`/`--r2-endpoint` may be omitted, and when supplied they must equal
the configured values. `--r2-public-base` and `--r2-bucket-private` are
rejected. The script then loads the real migration `url-mapping.json` and,
before creating any branch or writing to GitHub/R2:

1. requires every input file's SHA-256 and byte size to match a `migrated` row;
2. requires that row's `new_r2_url` to be HTTPS on the exact configured origin
   and below the exact configured base path, with no userinfo, query, fragment
   or dot segments;
3. fetches each unique content from that public URL outside all timed sections,
   with no credentials or `Authorization` header, refuses redirects, requires
   HTTP 200, and verifies both returned body size and SHA-256.

Missing rows, byte mismatches, redirects, non-200 responses and network errors
fail closed before the benchmark touches the repository or bucket. Transient
timeouts and 5xx GETs get a bounded retry only during this untimed proof. The
proof artifact is written under `benchmarks/results/` and its path, mapping
SHA-256 and counts are recorded in the matrix metadata.

Published mode always generates its own 128-bit random namespace prefix
(`b` plus 32 lowercase hex characters, from `secrets.token_hex(16)`) and
rejects `--r2-prefix`, so the benchmark cannot reuse or collide with a
predictable production prefix. The generated prefix is printed and stored in
metadata; pass it to any later exact-path cleanup. Private mode keeps the
`benchmark-<stamp>` default or an explicit lowercase slug.

Use a **private, disposable GitHub repository** in both modes. The default
workspace's GitHub repository is always refused. The production R2 bucket is
never used implicitly: it is reachable only through the proof above.

```sh
# Private dedicated bucket (default mode)
python3 scripts/benchmark-upload.py \
  --source old="$OLD_SOURCE" --binary old="$OLD_BINARY" \
  --source new="$NEW_SOURCE" --binary new="$NEW_BINARY" \
  --repo "$PRIVATE_TEST_REPO" --images "$IMAGE_DIRECTORY" \
  --r2-endpoint "$R2_ENDPOINT" --r2-bucket "$PRIVATE_R2_BUCKET" \
  --credentials "$R2_CREDENTIALS_JSON" --r2-bucket-private \
  --expect-images 200 --repetitions 3 --hash-bench

# Production bucket for a corpus already public (per-file proof required)
python3 scripts/benchmark-upload.py \
  --source old="$OLD_SOURCE" --binary old="$OLD_BINARY" \
  --source new="$NEW_SOURCE" --binary new="$NEW_BINARY" \
  --repo "$PRIVATE_TEST_REPO" --images "$IMAGE_DIRECTORY" \
  --published-mapping "$STATE/migration/url-mapping.json" \
  --credentials "$R2_CREDENTIALS_JSON" \
  --expect-images 200 --repetitions 3 --hash-bench
```

Build each binary from the matching source checkout. `--webp` enables conversion
for both versions; without it, conversion is disabled for both and its phase is
reported as unavailable. `--expect-bytes` can pin the corpus size. The script
records individual samples, phase definitions, source and binary metadata,
group summaries and a run-specific R2 inventory under `benchmarks/results/`.
Nested timing spans overlap their parent and are not additive. Incomplete
repetitions are retained but excluded from pooled comparisons.

`verify_hash` sums SHA-256 writes during add staging read-back and commit
reused-object verification; `upload_hash` covers re-reading staged image bytes
for the Git blob upload; `total_hash` sums add `ingest.hash`, add/commit
`verify.hash`, commit `upload.hash` and commit `ingest.hash`. All are nested and
non-additive. They count measured image-byte hash writes only: `sha256.New`,
`sha256.Sum`, metadata hashing and SDK signing are excluded.

The driver retains its temporary root, branches and R2 objects so failed runs
can be inspected. It never deletes R2 objects and never lists a bucket for
prefix deletion. In private mode, delete the whole dedicated test bucket only
and confirm ownership first. In published mode, never delete the bucket; remove
only the exact object paths listed in the run's inventory, after confirming each
one's ownership metadata. There is deliberately no built-in prefix deleter and
no automated cleanup step: R2 conditional DELETE cannot guarantee atomicity, so
treat deletion as an explicit manual operation. Never delete a shared bucket or
a generic prefix. The GitHub token needs permission to delete the disposable
repository if the repository itself should be removed.

If a cell fails, rerun the complete four-group matrix with a new run root,
output directory and (in published mode) generated prefix. Each invocation is
one statistical unit: do not splice records from two invocations into one cell,
and do not compare a recovered partial cell with a complete one. The retained
partial output stays evidence only.

The earlier complete four-group comparison remains unmeasured: the configured
R2 key was denied `CreateBucket` on 2026-10-29, and no verified private bucket
was available. That earlier run did not use the production bucket. R2 overhead
and UUID speedup cannot be calculated from those partial samples.

The separate `--hash-only` mode needs source and images but no remote
resources. In a run on the same 200 images (49,518,825 bytes per pass), one
warmup and three timed in-memory passes yielded:

| Source | Mean ms/image | Median ms/image | P95 ms/image |
| --- | ---: | ---: | ---: |
| Old | 0.106835 | 0.023075 | 0.192422 |
| New | 0.106051 | 0.022571 | 0.192381 |

Individual results are in
`benchmarks/results/hash-microbenchmark-20261029T135534Z-{old,new}.{json,csv,md}`.
File reads were outside the timer. This is one SHA-256 pass, not the complete
upload hashing or R2 overhead.

### SHA-256 cost on 200 real images

On 2026-10-29, Go's monotonic `time.Since` measured an in-memory
`sha256.Sum256` over the same 200-image corpus, 49,518,825 input bytes per
pass. After one untimed warmup, three passes produced 600 image measurements:

| Metric | Milliseconds per image |
| --- | ---: |
| Mean | 0.111020 |
| Median | 0.023384 |
| P95 | 0.181539 |

The ignored files `benchmarks/results/hash-microbenchmark-20261029T120203Z.{json,csv,md}`
contain the individual measurements. This measures hashing cached bytes only:
it excludes disk I/O, WebP conversion, staging, GitHub and R2, and is not an
upload benchmark. It shows the scale of one SHA-256 pass on this machine, not
the exact total hashing overhead of an upload.

The attempted remote comparison is incomplete. The old Git-only run recorded
196 successful images and one failure; the new Git-only run was stopped after
193 records, including 10 failures. Its script continued after failed commits,
so later successful commits could include previously staged images. The other
samples used different datasets. These records are retained under
`benchmarks/results/`, but cannot establish the requested four-group comparison.

The old-run figures below exclude the failed attempt; they are not a
three-repeat estimate.

| Group | Result | Mean per image | Total measured time | Throughput |
| --- | --- | ---: | ---: | ---: |
| Old / GitHub only | 196 successful, 1 failed; one attempt | 8,796.2 ms | 1,724,064.4 ms | 0.012 MB/s |
| Old / GitHub + R2 | Same-corpus run incomplete | — | — | — |
| New / GitHub only | 193 records, 10 failures, then stopped; later records may contain multiple images | Invalid | Invalid | Invalid |
| New / GitHub + R2 | Same-corpus run incomplete | — | — | — |

### Public delivery check for one existing image

On 2026-10-29, Go `time.Since` measured GETs for the same existing legacy-path
image through this machine's configured proxy and, separately, with proxy use
disabled. Every successful response was HTTP 200, contained 135,294 bytes and
matched the SHA-256 in its old path. One warmup preceded each set of three:

| Provider | Proxy GET times (ms) | Direct GET times (ms) |
| --- | --- | --- |
| GitHub Raw | 1,291.4; 734.1; 402.3 | timeout; timeout; timeout |
| jsDelivr | 8,322.3; 617.2; 209.2 | 948.3; 1,058.0; 1,113.3 |
| Cloudflare R2 public URL | 418.7; 817.8; 330.9 | 180.5; 183.1; 175.5 |

The proxied GitHub and jsDelivr warmups failed with EOF; direct GitHub timed
out after 20 seconds on every attempt, including warmup. These checks use an
existing URL, not a migrated URL. Network conditions changed between runs, and
three requests for one image are not representative upload or CDN benchmarks.

The authenticated R2 API was measured separately using read-only HEAD requests
for a benchmark-owned key. All requests confirmed the recorded ownership:

| Route | HEAD times after one warmup (ms) |
| --- | --- |
| Proxy | 306.2; 404.0; 219.4 |
| Direct | 347.1; 423.6; 336.7 |

In these samples, bypassing the proxy helped the public R2 URL but did not
improve R2 API HEAD latency. Do not infer PUT performance or change proxy
settings from these samples alone. Raw records are retained in
`benchmarks/results/cdn-probe-20261029T121547Z.json`,
`cdn-direct-probe-20261029T123630Z.json` and
`r2-route-probe-20261029T123702Z.json`.

### Single-image publication against a real gallery

The same machine, a 200-Asset public gallery, one 57 KB PNG, and Cloudflare R2
enabled. Requests are counted from the GitHub core rate-limit counter before and
after the command; wall time is `/usr/bin/time`. The network path ran through a
local HTTP proxy at roughly 0.3–0.9 s per GitHub request, so these numbers
describe that link, not GitHub's best case.

| Operation | Build | API requests | Wall |
| --- | --- | ---: | ---: |
| `add` (staging only) | any | 0 | 0.05 s |
| commit one new image, R2 on | API metadata reads | 212 | 25.8 s |
| commit one new image, R2 on | local object reads | 11 | 13.6 s |
| commit one deletion, R2 on | local object reads | 10 | 12.1 s |
| commit one new image, R2 off | local object reads | 9 | 9.3 s |
| commit one new image, R2 on | final | 5 + 5 R2 | 7.0 s |
| commit one deletion, R2 on | final | 4 + 2 R2 | 5.6 s |
| commit one new image, R2 off | final | 5 | 6.0 s |

The observed fast path plans against the staged base and uses a non-forced ref
update; one traced image commit made five API writes: image and metadata blobs,
tree, commit and ref. A deletion made three writes (tree, commit, ref), plus an
authoritative HEAD read when the R2 mirror needed to confirm the object was
unreferenced. A format upgrade, missing local snapshot, recovery, reset or sync
can require additional requests.
The current client has since restored one pre-publication HEAD read to detect
an already-rewound branch, so the historical request counts above are not the
current complete request counts.


GitHub's non-forced update rejects non-fast-forward changes, but it is not an
expected-old compare-and-swap. In particular, an external force reset to an
ancestor of the staged base can still permit a fast-forward to the candidate.
Protect the branch against external force pushes; the staged base alone is not
proof of strict compare-and-swap.

Network round trips are a likely contributor to these single observations; they
do not split time by stage. PicGo's GitHub uploader issues one
`PUT /repos/{owner}/{repo}/contents/{path}` and lets GitHub create the commit;
it does not maintain TOUKO's multi-file atomic batch and manifest.

Two network observations from the same session, neither caused by the client: one
tree read hit the 45 s HTTP timeout, and for several minutes every request body
above roughly 20 KB failed (a `400 malformed request` through the proxy, a
dropped connection without it) while the same body sent chunked succeeded. The
same uploads succeeded before and after that window, so the client was unchanged.

### Large-gallery rendering check

The gallery mounts at most 60 cards first and appends another batch when the
sentinel approaches the viewport; `content-visibility: auto` avoids laying out
cards that are offscreen. A Chromium 1440×900 run against 1010 committed Assets
observed:

- 60 mounted `.asset-card` nodes and 2779 total DOM nodes after initial load;
- clicking "显示更多" mounted 120; scrolling mounted 180, then 1010 over the run;
- 120 programmatic scroll steps: p95 frame interval 18 ms, max 20 ms, zero
  intervals over 100 ms;
- selecting a card kept the same node identity and did not rebuild the gallery;
- a `bench-0009` query debounced to 100 matches and restarted the window at 60.

The native WebKit window remained responsive while 40 synthetic PageDown presses
completed in 4.84 s. Frame timing is from Chromium, not WebKit; treat the native
result as a smoke check rather than a frame-rate benchmark.

### Observed native desktop RSS (Linux only)

Fresh local-Git state, `scripts/desktop-memory.py`, 5 snapshots per phase, the
snapshot with the highest tree RSS selected. Whole-tree values add RSS across
processes, so shared pages are counted repeatedly.

| State / phase | touko-desktop MiB | WebKitWebProcess MiB | WebKitNetworkProcess MiB | other MiB | tree MiB |
| --- | ---: | ---: | ---: | ---: | ---: |
| empty gallery, startup | 328.2 | 302.8 | 75.4 | 10.3 | 716.7 |
| 1000 assets, startup | 351.5 | 341.7 | 70.2 | 10.3 | 773.7 |
| 1000 assets, loaded | 325.5 | 341.5 | 67.6 | 10.3 | 744.9 |
| 1000 assets, browsed | 335.8 | 503.6 | 67.9 | 10.3 | 917.7 |
| 1000 assets, committed | 323.1 | 532.8 | 67.9 | 0.0 | 923.8 |

In the `committed` row the 10-image upload and commit were issued through the
desktop process's loopback API (the same Service and commit path the page uses),
then sampled; the native page was not re-rendered by that automation. No PSS/USS
or true peak was captured, and helper processes vary between snapshots, so the
`other` column is not a stable product cost.

## Native desktop memory on Linux

RSS is measured separately from the CLI/HTTP baseline. Prepare the committed
states first, then build the desktop binary from the repository root:

```bash
ROOT=$(mktemp -d "${TMPDIR:-/tmp}/touko-memory.XXXXXXXX")
python3 scripts/benchmark.py --root "$ROOT" --counts 0,100,1000 --prepare-only
go build -trimpath -buildvcs=false -o "$ROOT/bin/touko-desktop" ./apps/desktop
```

Launch the desktop app against one prepared state and keep its PID:

```bash
"$ROOT/bin/touko-desktop" --state-dir "$ROOT/datasets/1000/state" --port 0 &
PID=$!
```

The app prints `TOUKO MyGo: http://127.0.0.1:PORT` and `State: ...`. Keep the
same PID for all four phases. Perform the phase's user action, then sample:

```bash
python3 scripts/desktop-memory.py --pid "$PID" --phase startup \
  --output "$ROOT/profiles/1000.jsonl" --samples 5 --interval 0.2
python3 scripts/desktop-memory.py --pid "$PID" --phase loaded \
  --output "$ROOT/profiles/1000.jsonl" --samples 5 --interval 0.2
python3 scripts/desktop-memory.py --pid "$PID" --phase browsed \
  --output "$ROOT/profiles/1000.jsonl" --samples 5 --interval 0.2
python3 scripts/desktop-memory.py --pid "$PID" --phase committed \
  --output "$ROOT/profiles/1000.jsonl" --samples 5 --interval 0.2
```

Phase boundaries should be recorded consistently:

- `startup`: immediately after the app process starts, with the prepared state
  selected.
- `loaded`: after the gallery state and representative images are visible.
- `browsed`: after scrolling through a repeatable, documented portion of the
  gallery.
- `committed`: after staging and committing the prepared batch images from
  `datasets/N/batch/` through the UI.

The profiler appends one JSONL row per invocation, with one `phase` field per
row; invoking it for all four phases writes four rows. It snapshots the verified
`touko-desktop` process tree, keeps every snapshot's aggregate in
`tree_rss_kib_observed`, and selects the snapshot with the highest aggregate
tree RSS for the per-process `processes` list and `aggregates`. The selected
snapshot is not a true peak. A missing WebKit renderer or network process is
reported as an explicit zero count, but that absence must not be reported as
zero memory use.

### Whole-tree RSS caveat

New Linux samples also include `pss_kib` per process and aggregate, plus
`tree_pss_kib_observed` for all snapshots. `/proc/PID/smaps_rollup` apportions
shared pages across processes. If a process disappears or its PSS cannot be
read, the affected sums are `null`, not partial totals. Selection remains by
highest sampled RSS, not peak PSS. The historical table above is RSS only.

`aggregates.tree.rss_kib` adds RSS across processes. Shared pages, especially
WebKit mappings, are counted once per process, so the tree total is not
additional physical memory and is not PSS/USS. Use `aggregates.tree.pss_kib` and the per-process rows when
shared mappings matter, compare like phases and like process sets, and state
that RSS is resident set size rather than unique memory.

Do not infer renderer memory from the CLI/HTTP benchmark, and do not subtract a
missing renderer as if it were zero. If a renderer is absent, say it was absent
and only report the processes that actually existed.

## Historical renderer experiment

The earlier `app.asar` plus system Electron approximation is superseded by the verified AppDir measurement above. The following renderer tests used an earlier TOUKO build (two runs each):
baseline PSS ~322–340 MiB; `GSK_RENDERER=cairo` ~371–379 MiB;
`GSK_RENDERER=cairo WEBKIT_DISABLE_COMPOSITING_MODE=1` ~373–375 MiB;
`GDK_DISABLE=vulkan` ~450–460 MiB. Software-rendering environment flags are
not a memory fix on this host. Mapping breakdown for one baseline run: main
process ~172 MiB (heap ~21 MiB, Nvidia/LLVM mapped libraries ~43 MiB),
WebKitWebProcess ~141 MiB (WKFastMalloc ~43 MiB, WebKit/JSC libraries ~40
MiB, heap ~24.5 MiB), WebKitNetworkProcess ~36 MiB. Pure Go `touko serve`
idle PSS was ~11.5 MiB (RSS ~13.5 MiB) before a browser is opened.

## Limitations

- Timings use the host page cache. This harness does not drop caches or isolate
  CPUs, so absolute values depend on machine state.
- HTTP samples are loopback and storage measurements, not full frontend load
  measurements.
- Repository operations use local Git. GitHub API, clone, push and network
  publication latency are out of scope.
- Fixtures are synthetic deterministic color-pattern PNGs, not photographs.
  Image decode and compression behavior differs from real galleries.
- Medians over a small `--repeat` are descriptive. Do not present them as
  confidence intervals or regression proof without repeated runs.
- The script measures what the supplied binary does. Record its SHA-256 and the
  source revision/dirty flag from `benchmark.json` with any result.

## Cleanup

Generated roots are disposable but deliberately retained on failure. Remove a
root only after copying its `benchmark.json` and profile output:

```bash
rm -rf "$ROOT"
```

Never point `--root` at an existing TOUKO state, gallery, `logo/` directory or
another user data directory. The emptiness check is a safety gate, not a
migration tool.
