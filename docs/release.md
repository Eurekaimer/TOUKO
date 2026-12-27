# GitHub Release 发布与旧附件自动清理

TOUKO 复用 [`.github/workflows/release.yml`](../.github/workflows/release.yml) 统一管理构建、草稿发布与旧版本附件清理，脚本位于 [`scripts/cleanup-release-assets.py`](../scripts/cleanup-release-assets.py)（仅使用 Python 3.12+ 标准库与 `gh` CLI）。

## 1. 版本保留策略

清理按 **Stable / Alpha / Beta 三个独立通道** 分别计算语义化版本（SemVer 2.0.0，严禁字符串字典序排序），每个通道独立保留最新 1 个已发布版本的完整附件：

| 通道 | Tag 命名规范示例 | 保留策略 |
| --- | --- | --- |
| `stable` | `v0.2.0`、`v1.0.0` | 保留最新 1 个正式版本的全部上传附件 |
| `alpha` | `v1.0.0-alpha`、`v1.0.0-alpha.2`、`v1.0.0-alpha.10` | 保留最新 1 个 Alpha 版本的全部上传附件 |
| `beta` | `v1.0.0-beta`、`v1.0.0-beta.1`、`v1.0.0-beta.12` | 保留最新 1 个 Beta 版本的全部上传附件 |

- **只删除旧版本的上传附件**（`.tar.gz`、`.zip`、`.sha256` 等 Release Assets）。
- **绝不删除**：Git Tag、Git Commit、GitHub Release 本身、Release Notes 以及 GitHub 自动生成的源码压缩包。
- **自动跳过**：Draft Release、无法识别的非规范 Tag、以及不可变（`immutable`）Release。
- **通道隔离与完整性保护**：发布某个通道的新版本不会触碰其他通道；若该通道最新版本的构建产物缺失、上传状态不是 `uploaded`、文件大小为 0、或 `.sha256` / 平台目标不完整，将立即中止该通道的清理。

## 2. 自动清理触发条件

- 推送 Tag（`v*`）或手动触发 `build-release` 时，工作流仅构建 5 个平台的发行包并创建 **Draft Release**，**不会**立即清理旧附件。
- 仅当维护者完成验收并正式发布 Release（触发 GitHub `release: types: [published]`）后，才会自动运行 `cleanup-release-assets` Job，并仅清理**本次发布所属通道**的旧附件。
- `cleanup-release-assets` 配置了串行 `concurrency` 组（`cancel-in-progress: false`）防止并发发布竞态；若希望将自动触发也临时保持为只预览不删除，可在仓库 Variables 中设置 `RELEASE_CLEANUP_DRY_RUN=true`。

## 3. 手动执行清理与 Dry-run 验证

### 通过 GitHub Actions 手动触发

在仓库 **Actions → Release → Run workflow** 中选择：
- `action`: `cleanup-assets`
- `channel`: `all` / `stable` / `alpha` / `beta`
- `dry_run`: 默认 **`true`**（首次执行请保持勾选 `true`，仅输出清理计划，不执行任何远程删除；确认计划无误后再取消勾选正式清理）。

### 在本地使用 Dry-run 演练（只读，不删除远程附件）

```sh
# 默认就是 --dry-run，只调用只读 GET API 并输出计划
python3 scripts/cleanup-release-assets.py --repo Eurekaimer/TOUKO --dry-run

# 输出 JSON 报告或仅检查单个通道
python3 scripts/cleanup-release-assets.py --repo Eurekaimer/TOUKO --channel stable --dry-run --json
```

> 仅在明确传入 `--execute` 时脚本才会调用 `DELETE /repos/{owner}/{repo}/releases/assets/{asset_id}`，且内置路径正则护栏禁止对 Release 或 Tag 发起 DELETE 请求。

## 4. 通过历史 Tag 重新构建旧版本

因为所有历史 Git Tag、Commit 和源码压缩包均完整保留，任何时候都可以检出旧 Tag 重新构建对应版本：

```sh
git clone https://github.com/Eurekaimer/TOUKO.git
cd TOUKO
git checkout v0.2.0

# 方式一：仅编译当前平台的 CLI、浏览器模式与桌面端
go build -trimpath -o touko ./cmd/touko
go build -trimpath -o touko-browser ./apps/browser
go build -trimpath -o touko-desktop ./apps/desktop

# 方式二：使用官方打包脚本生成完整归档与 .sha256 校验文件
COMMIT=$(git rev-parse HEAD)
GOOS=linux GOARCH=amd64 bash scripts/release.sh v0.2.0 "$COMMIT" ./dist
```
