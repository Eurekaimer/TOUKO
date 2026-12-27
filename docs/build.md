# 构建与前端分层

TOUKO 的核心逻辑只有一份，位于 `internal/`：图库业务（`app`、`domain`、`staging`、`index`）、GitHub/R2/本地 Git 后端、图片处理、回环 HTTP API 与内嵌界面（`webview`）。`apps/` 与 `cmd/` 只放很薄的入口，不复制业务逻辑。

## 目录与产物

| 目录 | 入口 | 产物 | 运行依赖 |
| --- | --- | --- | --- |
| `apps/desktop` | `desktop.Run`（MyGo 原生窗口） | `bin/touko-desktop` | 系统 WebView：Linux GTK 4.14+ / WebKitGTK 6.0、Windows WebView2、macOS WKWebView；托盘可选 |
| `apps/browser` | `webserver.Run`（本机回环服务 + 默认浏览器） | `bin/touko-browser` | 仅需系统浏览器和 Go 二进制本身；不链接 GTK/WebKit，`CGO_ENABLED=0` |
| `cmd/touko` | 完整 CLI（保留 `touko serve`） | `bin/touko` | 命令行；其中 `serve` 调用同一个 `internal/webserver.Run` |

共享关系：

```text
apps/desktop  ──► internal/desktop ──► internal/webview ──► internal/app
apps/browser  ──► internal/webserver ──► internal/webview ──► internal/app
cmd/touko     ──► internal/cli ──────► internal/webserver / internal/app
```

- `apps/desktop` 额外提供系统托盘、剪贴板、原生文件选择器和窗口状态，不另建图库状态机。
- `apps/browser` 不依赖 `internal/cli` 或 Cobra；它只启动 `internal/webserver`，适合只想要浏览器模式、或希望裁剪掉桌面依赖的构建。
- `touko serve` 与 `touko-browser` 使用相同的 `internal/webserver.Run`，输出相同的 `TOUKO Webview: http://127.0.0.1:PORT`、状态目录和浏览器打开/失败提示。
- 两个模式共用 `workspace.json`、SQLite 索引、暂存目录和发布日志；切换前端不需要导出或复制状态。
- 前端静态资源也按功能拆分，避免单体文件：样式为 `base/shell/controls/gallery/dialogs/repository/responsive/library/settings.css`；脚本为 `core/settings-sections/settings/ui/api/state/gallery/preview/upload/auth/repo/delivery/operations/events/bootstrap.js`；`static/index.html` 只保留壳，其余 HTML 片段在 `static/partials/`，由 `internal/webview/static.go` 拼装首页。拆分后的每个文件目标不超过 1000 行。

## 本地构建

桌面依赖版本以 `go.mod` 为准（MyGo `v1.0.0-beta.12`）。图标已经生成，普通构建无需 Pillow。更换 `logo/touko-logo.png` 后先运行 `python3 packaging/make-icons.py`，再重新构建三个入口；CLI 也嵌入了 `serve` 的网页资源。

需要 Go 1.27.3+（以 `go.mod` 为准）和 Git。简单方式使用根目录 `Makefile`：

```bash
make desktop      # bin/touko-desktop，本机 GUI 默认使用这个
make browser      # bin/touko-browser
make cli          # bin/touko
make all          # 三个产物
make clean
```

等价的手动命令：

```bash
# 桌面 GUI（Linux）
CGO_ENABLED=0 go build -trimpath -buildvcs=false -tags mygo_noinspector \
  -ldflags '-s -w -X github.com/egoist/mygo.production=1 -X github.com/egoist/mygo.packageName=TOUKO -X github.com/egoist/mygo.packageIdentifier=com.eurekaimer.touko' \
  -o bin/touko-desktop ./apps/desktop

# 浏览器模式：没有 MyGo/GTK/WebKit 导入
CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags '-s -w' \
  -o bin/touko-browser ./apps/browser

# CLI
CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags '-s -w' \
  -o bin/touko ./cmd/touko
```

Windows 桌面构建额外加 `-ldflags "-H=windowsgui"`（仍需要 WebView2）。macOS 桌面使用同一 `apps/desktop` 包，发布脚本会把产物放进 `TOUKO.app/Contents/MacOS/touko-desktop`。发布脚本 `scripts/release.sh` 会同时构建 `bin/touko`、`bin/touko-browser` 和桌面端，并注入版本/commit 元数据。

## 运行

```bash
# 本机 GUI
./bin/touko-desktop --state-dir "$HOME/.local/share/touko"

# 浏览器模式（默认自动打开浏览器）
./bin/touko-browser --state-dir "$HOME/.local/share/touko" --port 7788

# 不自动打开浏览器
./bin/touko-browser --state-dir "$HOME/.local/share/touko" --port 0 --no-open

# 兼容入口：CLI 的 serve 使用同一个 webserver 核心
./bin/touko --state-dir "$HOME/.local/share/touko" serve --port 7788
```

`touko-browser` 只监听 `127.0.0.1`，其他限制和 `touko serve` 相同：不把 state 目录暴露为静态文件，不通过网页回显 GitHub token；GitHub 登录沿用 `GITHUB_TOKEN` → `GH_TOKEN` → gh 凭据。

## 对照构建

保留两个源码快照，分别在其根目录执行 `make -j3 all BIN_DIR=/tmp/touko-before` 和 `make -j3 all BIN_DIR=/tmp/touko-after`。使用相同的 Go、构建标志与版本注入，不要用开发版窗口对比关闭 inspector 的发布版。运行 `python3 scripts/benchmark-paired.py /tmp/touko-before /tmp/touko-after --repeat 10` 可在 Linux 上对比独立 CLI、浏览器就绪和预览；[桌面首帧、万图与上传基准](benchmark.md)另有依赖。三份可执行文件均包含各自需要的资源，文件大小不含系统 WebView。

## 按需裁剪

- **只要浏览器模式**：只构建 `./apps/browser`；可以删除/不打包 `apps/desktop`、`internal/desktop` 及其图标资源，发布包也不再需要 GTK/WebKit 运行库。Go 模块中不再被引用的 `github.com/egoist/mygo` 可一并移除。
- **只要桌面 GUI**：只构建 `./apps/desktop`；可跳过 `apps/browser`。`cmd/touko` 的 CLI 和 `touko serve` 不是桌面窗口的运行依赖，但保留 CLI 更方便脚本工作流。
- **浏览器模式不需要 WebKitGTK**，因此启动内存主要是 Go 进程本身；页面内存由用户现有浏览器承担。桌面模式使用系统 WebView，内存按完整进程树计算，详见 [benchmark.md](benchmark.md)。

## 验证

```bash
go test ./...
go vet ./...
bash -n scripts/release.sh
```

手工冒烟：

```bash
./bin/touko-browser --state-dir "$(mktemp -d)" --port 0 --no-open
# 用输出的 127.0.0.1 URL 在浏览器访问；Ctrl+C 退出

./bin/touko-desktop --version
./bin/touko-desktop --state-dir "$HOME/.local/share/touko"
```

在无显示器的 CI 中只能用 `--version` 验证桌面入口；浏览器模式可用 `--no-open` + HTTP 请求验证，不把无显示环境当作 GUI 可用的证明。
