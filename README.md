<div align="center">

<img src="https://img.eurekaimer.icu/20261018103503-0000.webp" alt="TOUKO" width="220" />

# TOUKO

把自己的图片存进自己的 Git 仓库。

[![Go](https://img.shields.io/badge/Go-1.27.3%2B-00ADD8?logo=go&logoColor=white)](go.mod)
[![License](https://img.shields.io/badge/license-MIT-9c5238)](LICENSE)
[![Platform](https://img.shields.io/badge/platform-Linux%20%7C%20Windows%20%7C%20macOS-1b2a3d)](#安装)
[![Listed on Awesome MyGo](https://awesomemygo.dev/badge.svg)](https://awesomemygo.dev/apps/touko)

[简体中文](README.md) · [English](README_en.md)

</div>

TOUKO 是一个以 Git 仓库为数据源的图片库。图片字节和元数据都进仓库，GitHub 负责托管；默认用 jsDelivr 分发，也可以开启可选的 Cloudflare R2 镜像。本地 SQLite 只做读取缓存，删掉后能从仓库重建。

图片先进入暂存区，`commit` 才发布。默认以入暂存区时的 `YYYYMMDDHHMMSS-xxxx` 时间戳命名，同秒冲突自动递增后缀；上传时可关闭时间戳，保留原始文件名或填写自定义文件名。留空目录就在仓库根目录。Asset UUID 仍是记录身份。SHA-256 默认关闭，可在上传时打开，或在设置中开启后台归档和查重。

## 功能

- 默认时间戳文件名与稳定 Asset UUID，`commit` 是一次原子发布
- 暂存、提交、同步分离；`rm` 只从最新树移除，Git 历史保留
- 多仓库图库：每个仓库仍有自己的暂存和发布流程
- 网页与桌面界面：拖放或粘贴上传、搜索、按标签/分类/目录筛选、一键复制 Markdown
- 本地预览先校验 clone 工作树文件，未命中再读固定 Git 对象；设置中可查看并复制副本路径
- 可选 Cloudflare R2 镜像，发布成功后才上传，失败不影响 GitHub
- 设置面板：界面与字体缩放、本地读图副本、图片查重、Cloudflare 配置，R2 凭据保存在本机
- 分类和标签可以折叠，每页 12 条

## 安装

发布版覆盖 Linux（amd64/arm64）、Windows amd64 和 macOS（amd64/arm64）。从 [Releases](https://github.com/Eurekaimer/TOUKO/releases) 下载 `v0.2.0` 的归档和同名 `.sha256`，校验后解压。

Linux：

```sh
sha256sum -c touko_0.2.0_linux_amd64.sha256
tar -xzf touko_0.2.0_linux_amd64.tar.gz
sudo install -m755 touko_0.2.0_linux_amd64/bin/touko touko_0.2.0_linux_amd64/bin/touko-desktop /usr/local/bin/
sudo cp -R touko_0.2.0_linux_amd64/share/. /usr/local/share/
touko version
```

Windows 解压 `.zip` 后运行 `bin\touko-desktop.exe`，需要 WebView2 Runtime。macOS 把 `TOUKO.app` 拖进「应用程序」，首次打开若被 Gatekeeper 拦截，用右键「打开」放行。

从源码构建需要 Go 1.27.3+。Linux 桌面版（MyGo 1.0）需要 GTK 4.14+ 和 WebKitGTK 6.0；再次启动会激活已有窗口。托盘功能需要托盘宿主。图形化 GitHub 登录需要安装一次 [GitHub CLI](https://cli.github.com/)。CLI 和桌面都依赖 Git 2.46 或更高版本。

从源码构建：

```sh
git clone https://github.com/Eurekaimer/TOUKO.git
cd TOUKO
go build -trimpath -o touko ./cmd/touko
go build -trimpath -o touko-desktop ./cmd/touko-desktop
```

## 快速开始

```sh
touko repo use Eurekaimer/TOUKO-WEBP-01
touko sync
touko add photo.png --tag 旅行 --collection 示例
touko commit -m "images: add a photo"
touko find 旅行
touko url <UUID> --provider jsdelivr
```

`touko --help` 列出全部命令：`add`、`edit`、`rm`、`ls`、`find`、`show`、`status`、`commit`、`sync`、`verify`、`reindex`、`import`、`repo`、`auth`、`serve`、`url`、`cloudflare`、`reset`、`version`。命令都支持 `--json`。

不需要 GitHub 凭据的本地端到端验收：`bash examples/demo.sh`。它会构建 CLI、创建临时 bare 仓库并检查发布、同步、删除与缓存重建。

## 图形界面

```sh
touko serve --port 7788        # 浏览器，加 --no-open 不自动打开
touko-desktop                  # 原生窗口
```

![TOUKO 图片库界面：左侧分类与标签导航，右侧测试图片卡片](docs/images/webview-gallery.png)

服务只监听 `127.0.0.1`，校验 Host、Origin 和 CSRF。GitHub 凭据留在服务端进程内。

左下角齿轮打开设置：

- 显示与外观：界面缩放、字体缩放
- 本地读图副本：显示各仓库的绝对路径与可用状态，可复制路径；GitHub 副本可迁移位置
- 图片查重：后台归档 SHA-256 后比较已归档图片
- Cloudflare R2：启用开关、endpoint、bucket、公开访问地址、密钥
- 密钥写入工作区状态目录的 `cloudflare/credentials.json`（目录 0700，文件 0600），打开设置时按掩码回填，点「显示」才能看到明文

保存设置不会上传或同步图片。关闭开关会保留已填的地址，重新打开时不必再输。

## 可选 Cloudflare R2

默认分发仍是 jsDelivr。R2 是可选的镜像，需要在设置里填写，或直接写进工作区的 `config.json`：

```json
"cloudflare": {
  "enabled": true,
  "endpoint": "https://<ACCOUNT_ID>.r2.cloudflarestorage.com",
  "bucket": "touko-imgs",
  "public_base_url": "https://img.eurekaimer.icu"
}
```

`endpoint` 是不带路径的 HTTPS 地址，region 固定 `auto`。`public_base_url` 必须显式填写，TOUKO 不从 endpoint 推断域名。凭据只从设置面板或两个环境变量读取，不读 `.env`、AWS profile 或 gh 登录：

```sh
export TOUKO_R2_ACCESS_KEY_ID=...
export TOUKO_R2_SECRET_ACCESS_KEY=...
```

开启后，GitHub 发布确认完成才会上传本批新增图片。已有图库和失败任务用：

```sh
touko cloudflare sync --dry-run
touko cloudflare sync
touko url <UUID> --provider cloudflare
```

只有状态为已同步、且服务端实时 HEAD 校验通过的图片才返回 Cloudflare 链接。暂存中的图片不能复制。自定义域名的绑定、DNS 和缓存由 Cloudflare 管理，TOUKO 不代为配置。

## 性能

200 张真实图片的远端四组对比尚未完成。下表只列已观察到的数据；失败后继续运行的新版本记录可能把多张待发布图片并入同一次提交，因此不能计算有效的单图均值。

| 版本 / 镜像 | 已观察到的结果 | 平均每张 |
| --- | --- | ---: |
| 旧版 / 仅 GitHub | 196 张成功，1 张失败；单次尝试 | 8,796.2 ms |
| 旧版 / GitHub + R2 | 同批图片未完成 | — |
| 新版 / 仅 GitHub | 193 条记录、10 次失败，随后停止 | 无有效均值 |
| 新版 / GitHub + R2 | 同批图片未完成 | — |

同一批图片在内存中计算一次 SHA-256 的三轮实测平均为 **0.111 ms/张**，不包含磁盘、转换或网络。旧版单图请求数与计时、完整方法和限制见 [Benchmark](docs/benchmark.md)；当前发布前会额外读取一次 HEAD。

本地预览另有一组同机参考数据：202 张图的真实图库、clone 落后索引 HEAD 一个提交，冷却后顺序请求前 20 张共 **0.227 s**，单张 **8 ms**；带 `If-None-Match` 的 304 重校验为 **2 ms**。修复前同环境下 20 张顺序请求为 **98.4 s**。这组数据只说明本机 clone 与 HTTP 开销，不代表 GitHub 或 R2 的上传/下载速度。

**迁移安全提示：** 旧发布版本的 `migrate paths` / `--prune-old` 不具备当前的恢复和旧对象保护，不要使用旧版迁移。当前实现会先验证新对象再切换 metadata，并保留旧对象；迁移会升级仓库格式，所有设备需先升级并重启。操作前请阅读[迁移指南](docs/migration.md)。

## 文档

[CLI 用法](docs/usage.md) · [URL 迁移](docs/migration.md) · [Webview](docs/webview.md) · [架构](docs/code-guide.md) · [函数导航](docs/function-reference.md) · [仓库格式](docs/repository-format.md) · [本地状态](docs/local-state.md) · [发布协议](docs/publication.md) · [Release 清理](docs/release.md) · [Benchmark](docs/benchmark.md)

## 边界

图库按需加载本机磁盘缓存的缩略图，详情显示原图。双击详情图片，桌面版用系统默认程序打开原图，浏览器版在新窗口打开。上传前可点击预览卡片查看大图。

单张图片上限 100 MB。WebP 转换只在结果更小时替换原图，GIF 和已有 WebP 保持原样。本地仓库和私有 GitHub 默认不生成公开链接，私有仓库可以显式开启 Cloudflare 公开分发。Git 历史不会因为 `rm` 被删除。

Linux/Wayland 已做界面验收。Windows 与 macOS 由发布流程构建并通过 CLI 冒烟测试，GUI、托盘和剪贴板仍待实机确认。

## 致谢

名字来自《终将成为你》的七海灯子。字体 Monaspace Xenon、霞鹜文楷、Quicksand（字标）和 Kalam（首页标题）均为 SIL OFL。原生窗口由 [MyGo](https://github.com/egoist/mygo) 提供。

## License

[MIT](LICENSE)
