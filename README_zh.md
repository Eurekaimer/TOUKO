<p align="center">
  <img src="logo/touko-logo.png" alt="TOUKO" width="96" />
</p>

<h1 align="center">TOUKO</h1>

<p align="center">
  基于 Git 的本地优先个人图床与图片库 —— 提供 CLI、浏览器 Webview 与原生桌面 GUI。
</p>

<p align="center">
  <a href="https://github.com/Eurekaimer/TOUKO/actions/workflows/ci.yml"><img src="https://github.com/Eurekaimer/TOUKO/actions/workflows/ci.yml/badge.svg" alt="CI" /></a>
  <a href="https://github.com/Eurekaimer/TOUKO/releases"><img src="https://img.shields.io/github/v/release/Eurekaimer/TOUKO?display_name=tag" alt="Release" /></a>
  <img src="https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&logoColor=white" alt="Go 1.27+" />
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-MIT-blue.svg" alt="MIT License" /></a>
  <a href="https://github.com/egoist/mygo?tab=readme-ov-file#awesome-mygo"><img src="https://img.shields.io/badge/Awesome-MyGo-00ADD8" alt="Awesome MyGo" /></a>
</p>

<p align="center">
  <a href="README.md">English</a> · <strong>简体中文</strong>
</p>

---

**TOUKO**（**T**ransactional **O**bject **U**ploader, **K**eeper, **O**rganizer）将原图与元数据直接保存在你自己的 Git 仓库中。所有修改先在本地暂存（`暂存 → 提交 → 同步`），再以一次原子 Git Commit 发布，可选配 **Cloudflare R2** 自定义域名加速分发，无需自建数据库或外部 CDN。

<p align="center">
  <img src="docs/images/webview-gallery.png" alt="TOUKO 图库界面" width="100%" />
</p>

## 核心特性

- **Git 即唯一事实来源** — 原图（`objects/...`）与 JSON 元数据（`meta/assets/<id>.json`）全部存放在个人仓库中；本地索引可随时通过 `touko reindex` 重建，并通过 `touko verify` 校验完整性。
- **多仓库统一图库** — 在同一界面连接多个 Git 仓库或分支，支持容量感知路由与聚合浏览，无平台锁定。
- **原生桌面 GUI 与 Webview 同源体验** — 基于 [MyGo 1.0](https://github.com/egoist/mygo)（Linux GTK 4 / WebKitGTK 6、Windows WebView2、macOS WKWebView），桌面端与浏览器端共享同一套内嵌界面与自托管字体（首页标题 `Kalam`、拉丁/数字 `Monaspace Xenon`、中文 `LXGW WenKai`、字标 `Quicksand`）。支持单实例唤起已有窗口、窗口位置/尺寸记忆、Linux 托盘 ~28 ms 快速退出、原生文件选择器、大图上传预览网格与灯箱、调用系统默认程序打开原图，以及详情页自动展示公开外链。
- **Cloudflare R2 优先极速发布** — 在 GUI / Webview 中，点击“提交并发布”时会优先以 8 路并发条件写入（`PutObject` + `If-None-Match: *`）直传 R2，使自定义域名外链瞬间可用并可直接复制；同时在后台通过本地 Git 单次 fast-forward `git push` packfile 异步完成 GitHub 归档，并提供每张图的圆形进度环、预估剩余时间（ETA）与后台重试控制。
- **WebP 预估结果复用与跨设备 R2 密钥共享** — 勾选 WebP 转换后，前端预估体积的结果会写入有界缓存，点击加入暂存区直接复用而无需二次编码，且多图批量并发入库；R2 密钥按存储桶本地共享，并可选通过 GitHub Secret Gist 跨设备自动恢复（*注意：Secret Gist 为不公开列表而非加密存储，请勿泄露 Gist 链接*）。

## 性能表现（`v0.3.0`）

以下数据均在同一台机器实测（`Intel Core i5-13500H`，16 逻辑核心，Linux 7.3.8，Go 1.27.4，Git 2.56.1；每项取 3 次独立运行中位数）。完整测试方法、边界说明与复现命令见 [docs/benchmark.md](docs/benchmark.md)。

| 测试场景 | 优化前（`3ae909e`） | `v0.3.0`（`463e4ce`） | 加速倍数 |
| --- | ---: | ---: | ---: |
| **10 张图片发布 → R2 外链可用耗时** *（100 ms/HTTP 延迟夹具）* | 3.56 s | **0.20 s** | **17.6×** |
| **10 张图片 GitHub REST API 提交** *（100 ms/HTTP 延迟夹具）* | 2.65 s | **0.92 s** | **2.9×** |
| **单图 WebP + SHA-256 暂存（预估后命中缓存）** *（1920×1080 PNG, q=82）* | 106.5 ms | **10.4 ms** | **10.2×** |
| **10 图批量 WebP + SHA-256 暂存（预估后命中缓存）** *（1920×1080 PNG, q=82）* | 1,043.7 ms | **90.5 ms** | **11.5×** |
| **10 图批量 WebP + SHA-256 冷暂存** *（无预估缓存，并发入库）* | 1,063.1 ms | **416.6 ms** | **2.6×** |
| **本地 CLI/HTTP 1,000 图库基线**（`scripts/benchmark.py`） | `commit` 277.4 ms | `commit` **266.4 ms**，`http_state` **12.2 ms**，20 图 `image_bytes` **14.4 ms** | — |
| **5 平台 GitHub Actions Release 耗时** | 7m 37s（`v0.2.0`） | **2m 15s**（`v0.3.0`） | **3.4×** |

<details>
<summary>本地 CLI/HTTP 规模扩展曲线（0 / 100 / 1,000 已提交图片）</summary>
<p align="center">
  <img src="docs/images/benchmark-cli.svg" alt="TOUKO 本地 CLI/HTTP 基线曲线" width="100%" />
</p>
</details>

## 快速开始

### 安装

- **预编译包** — 前往 [GitHub Releases](https://github.com/Eurekaimer/TOUKO/releases) 下载（包含 Linux、macOS、Windows 平台的 `touko` CLI 与 `touko-desktop` 原生桌面端）。
- **Arch Linux** — 使用 [packaging/PKGBUILD](packaging/PKGBUILD) 本地构建安装（`makepkg -si`）。
- **源码构建** — 需要 Go 1.27.3+、Git（支持 `show-ref --exists`）；Linux 桌面端需要 GTK 4.14+、WebKitGTK 6.0 与 `libwebp`（详见 [docs/webview.md](docs/webview.md)）：

```bash
go build -o touko ./cmd/touko
go build -o touko-desktop ./cmd/touko-desktop
```

### 运行

```bash
# 启动原生桌面客户端（MyGo GUI，单实例唤起，支持系统托盘）
touko-desktop

# 启动本地浏览器 Webview（仅监听 127.0.0.1）
touko serve --port 7788

# CLI 工作流（本地离线 Git 示例）
touko repo init --local /tmp/my-gallery.git
touko add --webp --hash --tag 旅行 --collection 2026 ./photo.png
touko commit -m "add photo"
touko url <asset-id>
```

连接 GitHub 仓库时，可直接在桌面端 / Webview 的设置中登录，或使用 `touko auth login`（支持 GitHub Device Flow / OAuth / `GITHUB_TOKEN`）。

## 存储结构与分发通道

- **Git 仓库目录**：原图存放在 `objects/<namespace>/<timestamp>-<shortid>.<ext>`（可选子目录或保留原文件名），元数据存放在 `meta/assets/<id>.json` 与 `meta/repository.json`。
- **分发通道**：
  - **GitHub Raw** 与 **jsDelivr** — 公开 GitHub 仓库开箱可用（`raw.githubusercontent.com` / `cdn.jsdelivr.net`）。
  - **Cloudflare R2** — 可选 S3 兼容镜像，绑定自定义域名（`public_base_url`）分发，支持使用私有 GitHub 仓库作为归档源。
- **Release 附件保留策略**：Stable、Alpha、Beta 三个通道各自保留最新版本的完整安装包附件；历史 Git Tag、Commit、Release Notes 与源码压缩包永久保留，可随时按 Tag 重新编译（详见 [docs/release.md](docs/release.md)）。

## 文档导航

- [Webview 与桌面端指南](docs/webview.md) — 浏览器界面、MyGo 原生桌面端、多仓库统一图库与常用流程
- [CLI 使用指南](docs/usage.md) — 完整命令行参数、暂存发布流程与 JSON 输出约定
- [GitHub 与 Cloudflare R2 配置](docs/github.md) — GitHub 认证、仓库连接与 R2 自定义域名分发
- [发布与原子性设计](docs/publication.md) — 事务发布日志、冲突恢复与不变式说明
- [仓库结构规范](docs/repository-format.md) — Git 对象路径、元数据与索引格式
- [本地状态与迁移](docs/local-state.md) — 本地缓存结构；另见 [旧图库 / PicGo 迁移指南](docs/migration.md)
- [性能基准报告](docs/benchmark.md) — 可复现压测脚本、`v0.3.0` 实测加速数据与桌面内存分析
- [发布与自动清理](docs/release.md) — 分通道 Release 附件保留策略、dry-run 验证与历史 Tag 构建
- [代码导览](docs/code-guide.md) — 包结构与模块说明（[函数参考](docs/function-reference.md)）

## 致谢与协议

项目名来自《终将成为你》的七海灯子（Touko Nanami）。内嵌字体 **Kalam**（首页标题）、**Monaspace Xenon**、**霞鹜文楷（LXGW WenKai）** 与 **Quicksand**（字标）均采用 SIL OFL 开源协议；原生桌面窗口由 [MyGo](https://github.com/egoist/mygo) 驱动。

本项目基于 [MIT License](LICENSE) 开源。
