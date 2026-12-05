# AuDesk 三端发版与维护指南

每次正式 Release 只提供三个核心安装包及一份统一校验清单，保持简洁明了：

| 平台 | 发布文件 | 说明 |
| --- | --- | --- |
| Linux 服务端 | `audesk-server-linux-amd64` | 供 VPS 一键脚本自动下载与校验 |
| Windows 被控端 | `AuDesk-Host-Setup.exe` | 一体化安装程序，内置宿主服务、Apollo 钩子、托盘控制中心及官方签名 WireGuard；空白机可选在线下载并校验官方 Apollo v0.4.6 |
| Android 控制端 | `Artemis-AU-<版本>-generic-arm64.apk` | 通用 ARM64 客户端安装包 |
| 完整性校验 | `SHA256SUMS.txt` | 以上三项发布文件的 SHA-256 校验清单 |

## 本地构建与发布（Windows）

Windows 被控端通过「设置 → 应用更新」检查和安装正式版本，通用 ARM64 版 Artemis AU 控制端通过「设置 → 检查应用更新」操作。两端都先查询 CNB 的公开 Release，CNB 不可用或尚未同步时查询 GitHub。应用按固定发布标签下载安装包并核验 `SHA256SUMS.txt`，切换下载源时沿用同一版本和摘要。两端均无需配置 CNB 令牌。

发布 Windows 更新时，使用递增的 `v主版本.次版本.修订版本` 标签，并在同一正式 Release 中提供 `AuDesk-Host-Setup.exe` 和 `SHA256SUMS.txt`。构建脚本将安装包版本传给控制中心。安装通过现有 Windows 安装向导完成，宿主服务确认 Apollo 空闲后才能启动向导。

每次发布可安装的 Android 更新前，递增 `client-android/release-version.json` 中的 `versionCode` 和 `versionSuffix`，并保留既有的应用包名与签名证书。Artemis AU 安装前核对 APK SHA-256、包名、签名和版本号，之后由用户在 Android 系统安装器中确认。Android 8 或更新的系统可能会要求先允许 Artemis AU 安装应用。

### 环境准备

- Go（版本见 `go.mod`）、支持 race detector 的 AMD64 C 编译器、Node.js、Wails CLI（与 `host/ui/go.mod` 一致）
- Inno Setup 6（可自动探测默认安装路径，或通过 `-IsccPath` 指定）与 WireGuard for Windows
- JDK 17+、Android SDK 36 与 NDK 28.2.13676358

### 一键构建并校验

```powershell
.\scripts\publish-release.ps1 -Tag v0.2.0
```

脚本会依次完成 Go / Wails 测试、Linux 服务端编译、Windows 宿主与 Inno 安装包编译、WireGuard 签名校验、Android 全量单测与签名构建，并在 `dist/` 下生成统一 `SHA256SUMS.txt`。

### 推送并发布 Release

确认全历史脱敏审计通过、工作区干净，且附注 tag 已推送至远端后，复用已校验产物发布：

```powershell
.\scripts\publish-release.ps1 -Tag v0.2.0 -ReuseArtifacts -Publish -NotesFile <release-notes.md>
```

脚本会先创建草稿并上传全部文件，校验无误后自动转为正式发布；若中途网络中断，可直接重试补齐。

## GitHub Actions 自动发版

推送 `v*` 标签会自动触发 [.github/workflows/release.yml](../.github/workflows/release.yml)，并行测试并构建三端发布包，自动汇总生成 `SHA256SUMS.txt` 并发布 Release。也可在 Actions 页面手动触发分支验证。

### Android 签名 Secrets 配置

在仓库 **Settings → Secrets and variables → Actions** 中配置以下两项后，CI 可直接产出可覆盖升级的签名 APK：

- `ARTEMIS_KEYSTORE_BASE64`：PKCS12 签名密钥库的 Base64 编码（密钥别名 `touchpad-test`）
- `ARTEMIS_KEYSTORE_PASSWORD`：密钥库及密钥密码

两项均未配置时，CI 会生成带 `-unsigned.apk` 后缀的测试产物。正式 Release 要求签名 APK。仅配置其中一项时会中止构建。

### CNB 中国大陆镜像自动同步

仓库配置了 [.github/workflows/sync-cnb.yml](../.github/workflows/sync-cnb.yml) 与 [scripts/sync-cnb-release.py](../scripts/sync-cnb-release.py)。在仓库 Actions Secrets 中配置 `CNB_TOKEN`（拥有 `repo-code:rw`、`repo-contents:rw` 权限）后：

- 推送 `main` 分支或 `v*` 标签会自动同步代码到 `https://cnb.cool/doubleauu/AuDesk`；
- GitHub Release 发布或编辑时会自动将三端发布包与 `SHA256SUMS.txt` 同步至 CNB 对应 Release；
- CI 使用默认 `GITHUB_TOKEN` 发布成功后，显式调用镜像工作流并传入本次标签。这样即使 GitHub 不派发 Release 工作流事件，也会同步代码与对应发布资产。未配置 `CNB_TOKEN` 时会跳过同步；
- 第三方固定依赖（`gost_3.3.3_linux_amd64.tar.gz` 与 `Apollo-0.4.6.exe`）托管在 CNB `deps-v1` 预发布标签中，VPS 脚本与 Windows 安装器均内置官方 SHA-256 强制校验。

Windows 自定义 Apollo 镜像使用签名 URL 时，可在向导中输入，或通过 `AUDESK_APOLLO_URL` 环境变量传给静默安装。Inno 启用 `/LOG` 后会在脚本运行前记录原始命令行，因此 `/APOLLOURL` 参数适合公开 URL。

VPS 部署脚本始终从 GitHub 解析 `latest` 并读取权威 `SHA256SUMS.txt`。`--mirror cnb` 优先从 CNB 下载二进制，并使用可信摘要校验。GitHub 不可达时，需同时提供已独立核验的 `--version <tag> --server-sha256 <sha256>`。

若 VPS 的 `8080` 已被其他服务占用，部署时可指定空闲的 `--http-port 18081`。该参数统一设置回环监听、健康检查、Caddy 上游和 `--https proxy` 生成的配置片段。升级时省略该参数会沿用已保存的端口。部署在安装依赖前检查端口归属。

## 下载校验

- **Linux**：`sha256sum -c SHA256SUMS.txt`
- **Windows PowerShell**：`Get-FileHash -Algorithm SHA256 <文件名>`
