# 006 — 应用内自动更新（从 GitHub 检测 / 下载 / 安装 / 展示更新日志）

关联 Issue：[#30 应用内自动更新（从 GitHub 检测 / 下载 / 安装 / 展示更新日志）](https://github.com/liuweifeng/aura-mail/issues/30)

## 目标

- 应用内从 `liuweifeng/aura-mail` 的 GitHub Releases 检查、下载、校验并安装新版本，重启后生效。
- 展示中文更新日志（来源于 `CHANGELOG.md` 对应版本段落），启动后静默检查可关闭，设置与原生菜单都有「检查更新」入口。
- 更新包必须通过签名与完整性校验；任何下载、校验、解包或替换失败都给出清晰中文错误，旧版本保持可运行，启动失败可自动回滚。
- 发布流程继续产出 dmg/zip，并新增签名更新包、增量包与更新清单；签名私钥只放在 GitHub Actions Secrets。

## 范围

- `mygo.config.ts`：新增 `updates`（`publicKey` / `github` / `tagPrefix` / `changelog` / `deltas`）。
- Go：`update_service.go`（绑定 `UpdaterService` 与 `update:progress` 事件）、`main.go`（绑定服务与菜单「检查更新…」）、`main_test.go` / `update_service_test.go`。
- 前端：`src/services/updater.ts`、`src/hooks/useUpdater.ts`、`src/components/UpdateSettingsPanel.tsx`、`src/components/SettingsModal.tsx`、`src/components/MailSidebar.tsx`、`src/App.tsx`、生成的 `mygo.ts`。
- 发布：`.github/workflows/release.yml`、`scripts/package-macos.sh`、`docs/RELEASE_AND_SIGNING.md`。

## 决策

### A. 直接使用 mygo 自带的签名更新机制（`mygo.Updater`）

- mygo v1.0.0-beta.13 已提供完整能力：`mygo keygen` 生成 Ed25519 密钥；`mygo.config.ts` 的 `updates` 把更新源（`github: "liuweifeng/aura-mail"`、`tagPrefix: "v"`）与公钥编进 App；`mygo build` 在提供 `MYGO_UPDATER_PRIVATE_KEY` 时生成 `aura-mail-<version>-darwin-<arch>.tar.gz`、增量包与 `update-darwin-<arch>.json`；`mygo.Updater.Check/Install/Relaunch` 完成清单拉取、版本比较、签名校验、解包、macOS 退出后替换 bundle 与启动失败自动回滚。
- `updates.changelog: "CHANGELOG.md"` 让 `mygo build` 读取 `## [x.y.z]` 段落写入清单 `notes`（并携带最近 20 个版本的 `changelog` 历史），`Update.Notes` 已是中文 Markdown，可直接展示。
- 更新清单与更新包均由 Ed25519 私钥签名：`signature2` 绑定应用 `identifier`、平台、目标版本，防止重放旧版本或跨应用/跨平台替换；清单缺失签名时 `Check` 直接拒绝，下载包大小或签名不符时 `Install` 在解包前拒绝。
- 安全约束由 mygo 内建：固定 HTTPS 更新源、重定向仅允许 HTTPS、清单与包体大小上限、下载前校验签名、解包限制在应用目录内、macOS 替换在应用退出后由 helper 完成，旧版本保留到新版本首次成功启动。
- 应用侧不使用 `plugins/updater` 的原生窗口，而是通过绑定服务自定义 React 设置面板，保持现有 Apple 原生通透视觉与全键盘体验，同时可自定义中文错误提示与「启动时自动检查」偏好。

### B. 更新包发布方式

- 继续沿用现有 `.github/workflows/release.yml` 的构建、代码签名、dmg/zip、校验清单与中文 Release Notes 流程。
- `package-macos.sh` 调用 `mygo build` 时继承 `MYGO_UPDATER_PRIVATE_KEY` 与 `GH_TOKEN`，把构建目录中的更新归档、增量包与更新清单复制到 `release/`；若缺失更新产物则直接失败，避免发布无法自动更新的版本。
- 上传顺序：先上传 dmg/zip/更新归档/增量包/SHA256SUMS（新 Release 先建为草稿），最后上传 `update-<target>.json`，再发布 Release，确保 App 读到清单时所有被引用文件均已就绪。
- 私钥只通过 GitHub Secret `MYGO_UPDATER_PRIVATE_KEY` 注入构建步骤，不写入仓库、日志或提交；公钥提交在 `mygo.config.ts`。

### C. 失败处理与回滚

- `UpdaterService` 把 mygo 的英文技术错误映射为清晰中文错误（网络、签名失败、大小不符、无写入权限、更新包无效等），下载/安装失败不清空待更新信息，可重试。
- 安装成功后才允许重启；`mygo.Updater` 在新版本首次成功启动前保留旧版本，若新版本启动即崩溃会自动恢复旧版本，并通过 `RolledBack` 告知界面一次。

## 步骤

1. 用 `mygo keygen` 生成 Ed25519 密钥对：公钥写入 `mygo.config.ts`，私钥通过 `gh secret set MYGO_UPDATER_PRIVATE_KEY` 写入仓库 Secrets（不落盘、不打印）。
2. 新增 Go 侧 `UpdaterService`（`GetStatus` / `Check` / `DownloadAndInstall` / `RestartToUpdate`）、进度事件与中文错误映射，注册菜单「检查更新…」并补单元测试。
3. 运行 `pnpm mygo:generate` 更新 `mygo.ts`；实现前端偏好存储、`useUpdater` Hook（启动静默检查、进度订阅、安装后自动重启）、设置页「软件更新」面板与菜单联动。
4. 更新 `release.yml`、`package-macos.sh` 与 `docs/RELEASE_AND_SIGNING.md`。
5. 运行完整校验并用临时私钥生成一次签名更新产物，核对清单签名、更新日志与归档内容。

## 验证

- `go vet ./...`
- `go test -race -count=1 ./...`
- `pnpm build`
- `pnpm mygo:generate` 后工作区无额外 diff；有私钥时 `pnpm mygo:build` 产出签名更新包、清单与中文更新日志
- 解析 `.github/workflows/release.yml` YAML 合法性
- 脱敏检查：仓库不出现私钥/真实邮箱/公司信息
