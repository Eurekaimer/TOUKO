<p align="center">
  <img src="logo/touko-logo.png" alt="TOUKO — 眨眼的七海灯子黑白线稿" width="96" />
</p>

<h1 align="center">TOUKO</h1>

<p align="center">
  基于 Git 的本地优先个人图床与图片库 —— 提供 CLI、独立浏览器模式与原生桌面 GUI。
</p>

<p align="center">
  <a href="https://github.com/Eurekaimer/TOUKO/actions/workflows/ci.yml"><img src="https://github.com/Eurekaimer/TOUKO/actions/workflows/ci.yml/badge.svg" alt="CI" /></a>
  <a href="https://github.com/Eurekaimer/TOUKO/releases"><img src="https://img.shields.io/github/v/release/Eurekaimer/TOUKO?display_name=tag" alt="Release" /></a>
  <img src="https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&logoColor=white" alt="Go 1.27+" />
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-MITNC--1.0-blue.svg" alt="MITNC-1.0 License" /></a>
  <a href="https://awesomemygo.dev/apps/touko"><img src="https://awesomemygo.dev/badge.svg" alt="Listed on Awesome MyGo" height="20" /></a>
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

- **Git 即唯一事实来源** — 图片与 `.touko/assets/<id>.json` 一起存放在个人仓库中。用 `touko reindex` 重建本地索引，用 `touko verify` 校验已提交图片的完整性。
- **多仓库统一图库** — 在同一界面连接多个 Git 仓库或分支，支持容量感知路由与聚合浏览，无平台锁定。
- **原生桌面与浏览器双前端** — 核心逻辑只保留一份，位于 `internal/`；`apps/desktop` 基于 [MyGo 1.0](https://github.com/egoist/mygo)（Linux GTK 4 / WebKitGTK 6、Windows WebView2、macOS WKWebView）提供原生窗口，`apps/browser` 提供不链接 GTK/WebKit 的纯 Go 浏览器模式，另保留 `touko serve` 兼容入口，三者共享同一套内嵌 UI、工作区和发布逻辑，可按需裁剪。界面采用黑白灰极简设计、可收起侧栏（按钮或 `Ctrl+B`）、居中图库与固定尺寸卡片，内嵌 `Monaspace Xenon`、GB2312 级 `LXGW WenKai` Web 子集与 `Quicksand` 字标；仓库连接对话框把技术说明收进圆形 `?` 悬停提示。支持单实例唤起、窗口记忆、Linux 托盘快速退出、原生文件选择器、上传预览、系统程序打开原图及公开外链展示。
- **Cloudflare R2 优先极速发布** — 在 GUI / Webview 中，点击“提交并发布”时会优先以 8 路并发条件写入（`PutObject` + `If-None-Match: *`）直传 R2，使自定义域名外链瞬间可用并可直接复制；同时在后台通过本地 Git 单次 fast-forward `git push` packfile 异步完成 GitHub 归档，并提供每张图的圆形进度环、预估剩余时间（ETA）与后台重试控制。
- **WebP 预估结果复用与跨设备 R2 密钥共享** — 勾选 WebP 转换后，前端预估体积的结果会写入有界缓存，点击加入暂存区直接复用而无需二次编码，且多图批量并发入库；R2 密钥按存储桶本地共享，并可选通过 GitHub Secret Gist 跨设备自动恢复（*注意：Secret Gist 为不公开列表而非加密存储，请勿泄露 Gist 链接*）。

## 性能表现

在 Linux（i5-13500H）上，用含 1,000 张合成 PNG 的本地 Git 图库做 5 轮配对测试。耗时包含启动 CLI，两个版本校验相同的图片内容。

| 操作 | 优化前中位数 | 当前中位数 | 倍数 |
| --- | ---: | ---: | ---: |
| 重建索引 | 1,213 ms | 56.7 ms | **21.4×** |
| 校验图库 | 1,198 ms | 55.9 ms | **21.4×** |
| 暂存 10 张图并计算 SHA-256 | 26.7 ms | 13.6 ms | 1.96× |

这些倍数**不代表公网上传速度**。本地 TLS 测试每次请求增加 50 ms 时，GitHub 路径发布 10 张图用时 395 ms，PicGo Core 用时 758 ms；单图则是 PicGo 更快（270 ms，TOUKO 为 290 ms）。[启动、P50/P95、内存、R2、PicGo 对照及复现命令](docs/benchmark.md)。

<details>
<summary>本地 CLI/HTTP 规模扩展曲线（0 / 100 / 1,000 已提交图片）</summary>
<p align="center">
  <img src="docs/images/benchmark-cli.svg" alt="TOUKO 本地 CLI/HTTP 基线曲线" width="100%" />
</p>
</details>

## 快速开始

![选图、暂存、发布与可选分发路径](docs/images/touko-flow.svg)

先连接 GitHub 图库，或初始化本地 Git 仓库。选图或拖入图片后，检查暂存列表，再一次提交整批图片。本地仓库可离线使用，不生成公网链接。公开 GitHub 仓库发布后即可复制 Raw 或 jsDelivr 链接。虚线表示可选路径：需要自定义域名时再启用 R2，用 `touko cloudflare sync` 补齐历史图片或修复镜像。如果 Git 发布中断，先用 `touko sync` 确认提交结果。

[操作图 Excalidraw 源文件](docs/images/touko-flow.excalidraw)

### 安装

- **预编译包** — 前往 [GitHub Releases](https://github.com/Eurekaimer/TOUKO/releases) 下载（包含 Linux、macOS、Windows 平台的 `touko` CLI、`touko-browser` 浏览器模式与 `touko-desktop` 原生桌面端）。
- **Arch Linux** — 使用 [packaging/PKGBUILD](packaging/PKGBUILD) 本地构建安装（`makepkg -si`）。
- **源码构建** — 需要 Go 1.27.3+、Git（支持 `show-ref --exists`）；Linux 桌面端需要 GTK 4.14+、WebKitGTK 6.0 与 `libwebp`；仅浏览器模式不需要 WebKit。目录、依赖与裁剪方式见 [docs/build.md](docs/build.md)：

```bash
make desktop   # bin/touko-desktop
make browser   # bin/touko-browser
make cli       # bin/touko
# 或一次构建全部
make all
```

### 运行

```bash
# 启动原生桌面客户端（MyGo GUI，单实例唤起，支持系统托盘）
touko-desktop

# 启动独立浏览器模式（仅监听 127.0.0.1）
touko-browser --port 7788

# 兼容入口：CLI 的 serve 使用同一个核心
touko serve --port 7788

# CLI 工作流（本地离线 Git 示例）
touko repo init --local /tmp/my-gallery.git
touko add --webp --hash --tag 旅行 --collection 2026 ./photo.png
touko commit -m "add photo"
touko ls
```

连接 GitHub 仓库时，可直接在桌面端 / 浏览器端的「连接 / 切换仓库」中登录，或使用 `touko auth login`（支持 GitHub Device Flow / OAuth / `GITHUB_TOKEN`）。

## 存储结构与分发通道

![桌面、浏览器与 CLI 共用的 Go 核心及存储架构](docs/images/touko-architecture.svg)

桌面和浏览器共用内嵌界面，CLI 直接调用同一套 Go 服务。Git 保存已发布图库，SQLite 索引可以重建，但未发布图片和发布日志需要保留在工作区。[架构图 Excalidraw 源文件](docs/images/touko-architecture.excalidraw)

- **Git 仓库目录**：新图默认按 UTC 时间命名为 `YYYYMMDDHHMMSS-NNNN.ext`（可选子目录或保留原文件名），元数据位于 `.touko/assets/<id>.json` 与 `.touko/repository.json`。
- **分发通道**：
  - **GitHub Raw** 与 **jsDelivr** — 公开 GitHub 仓库开箱可用（`raw.githubusercontent.com` / `cdn.jsdelivr.net`）。
  - **Cloudflare R2** — 可选 S3 兼容镜像，绑定自定义域名（`public_base_url`）分发，支持使用私有 GitHub 仓库作为归档源。
- **Release 附件保留策略**：Stable、Alpha、Beta 三个通道各自保留最新版本的完整安装包附件；历史 Git Tag、Commit、Release Notes 与源码压缩包永久保留，可随时按 Tag 重新编译（详见 [docs/release.md](docs/release.md)）。

## 文档导航

- [Webview 与桌面端指南](docs/webview.md) — 浏览器界面、MyGo 原生桌面端、多仓库统一图库与常用流程
- [构建与前端分层](docs/build.md) — `apps/desktop`、`apps/browser`、`cmd/touko` 的产物、构建命令与裁剪方式
- [CLI 使用指南](docs/usage.md) — 完整命令行参数、暂存发布流程与 JSON 输出约定
- [GitHub 与 Cloudflare R2 配置](docs/github.md) — GitHub 认证、仓库连接与 R2 自定义域名分发
- [发布与原子性设计](docs/publication.md) — 事务发布日志、冲突恢复与不变式说明
- [仓库结构规范](docs/repository-format.md) — Git 对象路径、元数据与索引格式
- [本地状态与迁移](docs/local-state.md) — 本地缓存结构；另见 [旧图库 / PicGo 迁移指南](docs/migration.md)
- [性能基准报告](docs/benchmark.md) — 可复现压测脚本、优化前后配对数据、PicGo 对比与桌面内存分析
- [发布与自动清理](docs/release.md) — 分通道 Release 附件保留策略、dry-run 验证与历史 Tag 构建
- [代码导览](docs/code-guide.md) — 包结构与模块说明（[函数参考](docs/function-reference.md)）

## 致谢与协议

[项目标识](logo/touko-logo.png)是由 GPT Image 2 绘制的七海灯子眨眼头像。侧栏、浏览器标签、托盘和桌面图标共用这张黑白线稿。[图标生成方式](docs/webview.md#7-视觉资源与设计)。

项目名来自《终将成为你》的七海灯子（Touko Nanami）。内嵌字体 **Monaspace Xenon**、**霞鹜文楷（LXGW WenKai，GB2312 级 Web 子集）** 与 **Quicksand**（字标）均采用 SIL OFL 开源协议；原生桌面窗口由 [MyGo](https://github.com/egoist/mygo) 驱动。

本项目基于 [MIT + NO CLAUDE License (MITNC-1.0)](LICENSE) 发布；非 OSI 开源许可，Anthropic、Claude 及相关自动化系统不在授权范围内。
