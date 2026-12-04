# AuDesk 三端发版

Linux 发布件为 AMD64 服务端，Windows 发布件包含宿主服务、Apollo 钩子、Wails 托盘和 Inno 安装器。Android 发布件为 Artemis AU 通用 ARM64 APK。所有发布件使用同一份 SHA256SUMS.txt。

## 在 Windows 上构建与发布

准备 go.mod 指定的 Go、支持 Go race detector 的 AMD64 C 编译器、Node.js、与 host/ui/go.mod 对应的 Wails CLI、Inno Setup 6、WireGuard for Windows、JDK 17 或更高版本、Android SDK 36 和 NDK 28.2.13676358。将 Go、Node 和 Wails 加入 PATH。用户级 Inno Setup 或系统默认路径可自动发现，也可传入 -IsccPath。

~~~powershell
.\scripts\publish-release.ps1 -Tag v0.2.0
~~~

脚本执行 Go 和 Wails 测试、构建 Linux 和 Windows、验证官方 WireGuard 签名、编译 Inno 安装器，并调用现有 Android 脚本完成全量单测、签名和 APK 检查。发布签名由用户受保护目录中的现有 PKCS12 密钥提供。构建产物与统一校验文件写到 dist/。可用 -OutputDirectory 指定独立的发版暂存目录。

审计 Git 全历史、暂存区、工作区和发版件。通过后在发版提交上创建附注 tag，推送 main 和 tag。现有已验证产物可用以下命令发布。

~~~powershell
.\scripts\publish-release.ps1 -Tag v0.2.0 -ReuseArtifacts -Publish -NotesFile <release-notes-path>
~~~

发布脚本校验私有仓可见性、干净工作区以及远端附注 tag，上传草稿并在上传成功后发布。中断后可重跑来补齐草稿。Windows 安装器使用已有 Apollo 和 WebView2 Runtime。全新安装可选择配置 Apollo 钩子。覆盖安装和默认卸载保留宿主设置与凭据。

## GitHub Actions

推送 v* tag 自动构建并测试三端。手动运行支持分支验证，选定 tag 且开启 publish 输入时可发布。首次 v0.2.0 的发布由本地签名流程完成，CI 只构建并保存工作流产物。后续 tag 将通过草稿发布并生成统一校验文件。

在仓库 Settings → Secrets and variables → Actions 中配置以下两个 Secret。持续使用同一签名身份可覆盖升级既有安装。

- ARTEMIS_KEYSTORE_BASE64 保存 PKCS12 密钥库的 Base64，密钥别名为 touchpad-test。
- ARTEMIS_KEYSTORE_PASSWORD 保存密钥库和密钥的密码。

两项均留空时生成带 -unsigned.apk 后缀的通用产物。安装前需要签名。仅设置一项会中止 Android job。

后续发版更新 Windows 托盘产品版本、Android versionCode 和后缀，使工作流与本地脚本参数一致。使用 Linux 的 **sha256sum -c SHA256SUMS.txt** 或 Windows 的 **Get-FileHash -Algorithm SHA256** 核验下载文件。

## Maintenance in English

The workflow tests and builds Linux AMD64, Windows AMD64 and Android ARM64. Windows uses Inno Setup and the signed WireGuard runtime. On a Windows build machine, run **scripts/publish-release.ps1** to test, build, and verify all six binaries. After a history and artifact audit, push the annotated tag, then use **-ReuseArtifacts -Publish -NotesFile** with the signed artifacts. The first release, v0.2.0, uses that local signing flow. Later tag builds publish from CI. Set both Android signing secrets for an upgrade-compatible signed APK. CI marks builds without signing secrets as unsigned.

The Windows installer expects Apollo and WebView2 Runtime. Upgrades and default uninstall preserve the AuDesk Host settings and credentials. An isolated Windows machine is suitable for validating installation and uninstall before shipping installer changes.
