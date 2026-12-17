# 发布流程与 macOS 代码签名说明

本文档说明 Aura Mail 的标准化 Tag 发布流程以及 macOS 代码签名方案。

---

## 一、标准发布流程

每次发布新版本仅需 3 步：

1. 在 [`CHANGELOG.md`](../CHANGELOG.md) 顶部添加新版本节（如 `## [0.2.0] - YYYY-MM-DD`），并同步更新 [`mygo.config.ts`](../mygo.config.ts) 与 [`package.json`](../package.json) 中的 `version`。
   > 该版本节同时会写入自动更新清单作为应用内展示的中文更新日志；缺失版本节会导致签名更新包构建失败。
2. 提交变更到 `main` 分支：
   ```bash
   git commit -m "chore(release): 发布 v0.2.0"
   git push origin main
   ```
3. 打上版本 Tag 并推送，自动触发 [`.github/workflows/release.yml`](../.github/workflows/release.yml)：
   ```bash
   git tag -a v0.2.0 -m "Aura Mail v0.2.0"
   git push origin v0.2.0
   ```

流水线会自动完成：
1. 在 `macos-15` Runner 运行 `go vet`、`go test` 与 `pnpm build`（日常 Push/PR 的 [`.github/workflows/ci.yml`](../.github/workflows/ci.yml) 已运行在 `ubuntu-latest`，以节省 macOS 10x 免费额度并避免排队）；
2. 导入固定代码签名证书（若未配置 Secrets 则优雅回退为 Ad-Hoc 签名）；
3. 默认构建 **Apple Silicon (`darwin/arm64`)** 架构的 `Aura Mail.app`，执行 `codesign --verify --deep --strict` 校验，并生成标准 `.dmg` 与 `.zip`（**Intel `darwin/amd64`** 默认不在 Tag 自动发布中构建，以节省免费额度；如需同时产出 Intel 安装包，可在 GitHub Actions 手动运行 `Release macOS` 并勾选 `include_intel`）；
4. 在注入 `MYGO_UPDATER_PRIVATE_KEY` Secret 的前提下生成签名更新归档、增量包与 `update-darwin-<arch>.json` 更新清单，并收集到 `release/`；
5. 生成 `SHA256SUMS.txt` 校验清单（包含 dmg / zip / 更新归档 / 增量包）；
6. 通过 [`scripts/generate-release-notes.sh`](../scripts/generate-release-notes.sh) 生成中文更新日志（优先读取 `CHANGELOG.md` 对应版本，若缺失则自动按上一 Tag 至今的提交记录分类汇总）；
7. 创建（草稿）或幂等更新 GitHub Release：先上传 dmg / zip / 更新归档 / 增量包 / SHA256SUMS，最后上传更新清单，再发布 Release。

---

## 二、macOS 一致性签名方案

### 为什么不使用每次随机的 Ad-Hoc 签名？
- macOS 对 Ad-Hoc 签名（`codesign -s -`）生成的是绑定单次二进制哈希的 CDHash；**每次更新版本重编后，macOS 会将其视为不同程序，导致 macOS Keychain 重复弹窗要求重新授权访问账号凭据**，通知权限也可能重置。
- 使用**固定自签名 Code Signing 证书**写入 GitHub Actions Secrets 后，每次 CI 构建均使用同一公钥身份 + 固定 Bundle ID（`net.liuweifeng.auramail`）签名，**跨版本覆盖安装时 macOS Keychain 授权与系统权限保持稳定一致**。

### 仓库 Secrets 配置

在 GitHub 仓库 **Settings → Secrets and variables → Actions** 配置以下 3 个 Secret：

| Secret 名称 | 说明 |
| :--- | :--- |
| `MACOS_CERT_P12_BASE64` | 经 `base64` 编码的 PKCS#12 代码签名证书文件（`.p12`） |
| `MACOS_CERT_PASSWORD` | 导入 `.p12` 证书时使用的保护密码 |
| `MACOS_SIGN_IDENTITY` | 证书 Subject CN（例如 `Aura Mail Self-Signed Code Signing`） |
| `MYGO_UPDATER_PRIVATE_KEY` | mygo 自动更新签名私钥（`mygo-update.key` 的内容），用于生成签名更新包与更新清单 |

> **无缝升级至 Apple Developer ID**：若后续加入 Apple Developer Program，只需把上述 3 个 Secret 替换为 `Developer ID Application: ...` 证书，并在 workflow 追加 `xcrun notarytool submit` 公证步骤即可消除 Gatekeeper 首次提示，无需改动构建脚本。

### 如需重新生成自签名证书（仅本地临时执行，切勿提交私钥）

```bash
TMPDIR="$(mktemp -d)"
cat > "$TMPDIR/openssl.cnf" <<'EOF'
[req]
distinguished_name = dn
x509_extensions = codesign
prompt = no

[dn]
CN = Aura Mail Self-Signed Code Signing
O = Aura Mail

[codesign]
basicConstraints = CA:FALSE
keyUsage = digitalSignature
extendedKeyUsage = codeSigning
EOF

openssl req -x509 -newkey rsa:4096 -nodes -days 3650 \
  -config "$TMPDIR/openssl.cnf" \
  -keyout "$TMPDIR/key.pem" \
  -out "$TMPDIR/cert.pem"

CERT_PASS="$(openssl rand -base64 24)"
openssl pkcs12 -export -legacy \
  -inkey "$TMPDIR/key.pem" \
  -in "$TMPDIR/cert.pem" \
  -out "$TMPDIR/cert.p12" \
  -passout "pass:${CERT_PASS}"

base64 -i "$TMPDIR/cert.p12" | gh secret set MACOS_CERT_P12_BASE64
printf '%s' "$CERT_PASS" | gh secret set MACOS_CERT_PASSWORD
printf '%s' "Aura Mail Self-Signed Code Signing" | gh secret set MACOS_SIGN_IDENTITY

rm -rf "$TMPDIR"
```

---

## 三、应用内自动更新与更新签名

### 机制

Aura Mail 使用 mygo 自带的 `mygo.Updater` 签名更新机制（纯 Go，无额外 npm 依赖）：

- 更新源固定为 `liuweifeng/aura-mail` 的 GitHub Releases（`mygo.config.ts` 的 `updates.github` / `tagPrefix: "v"`），应用会读取最新 Release 中的 `update-darwin-<arch>.json` 清单并比较语义化版本；
- 更新清单与归档/增量包由 Ed25519 私钥签名（`signature2` 绑定应用标识 `net.liuweifeng.auramail`、平台与目标版本，`signature` 兼容旧版校验），应用内置公钥（`updates.publicKey`）验证通过后才会安装；
- 应用内入口：菜单 **Aura Mail → 检查更新…** 与 **设置 → 软件更新**；启动后默认静默检查一次（可在设置中关闭）。有新版本时展示中文更新日志、下载进度，并在下载校验完成后自动重启到新版本；
- 更新失败（网络异常、签名不符、大小不一致、更新包损坏、无写入权限等）会给出中文错误提示，当前版本不受影响；macOS 在应用退出后才替换 `.app`，并保留旧版本直到新版本首次成功启动，若新版本启动即崩溃会自动回滚并提示。

### 签名密钥（一次性生成，妥善备份）

生成 Ed25519 密钥对（将私钥目录放在仓库外）：

```bash
KEYDIR="$(mktemp -d)"
go run github.com/egoist/mygo/cmd/mygo@v1.0.0-beta.13 keygen -o "$KEYDIR"
```

1. 把 `$KEYDIR/mygo-update.pub` 的内容填入 `mygo.config.ts` 的 `updates.publicKey` 并提交；
2. 把私钥写入 GitHub 仓库 Secrets（不要把私钥提交、打印或留在仓库目录）：
   ```bash
   gh secret set MYGO_UPDATER_PRIVATE_KEY --repo liuweifeng/aura-mail < "$KEYDIR/mygo-update.key"
   ```
3. 安全删除本地临时目录（并自行在密码管理器中备份私钥，丢失后将无法再为已安装用户推送更新）：
   ```bash
   rm -rf "$KEYDIR"
   ```

> 私钥只能由仓库维护者与 CI Secrets 持有；一旦泄露需要尽快换钥，并通过一个仍由旧公钥签名的新版本内置新公钥来迁移。

### 每次发布产生的自动更新产物

`mygo build` 在检测到 `MYGO_UPDATER_PRIVATE_KEY` 且 `CHANGELOG.md` 存在对应版本节时，会在构建目录生成并上传以下文件：

| 文件 | 说明 |
| :--- | :--- |
| `aura-mail-<version>-darwin-<arch>.tar.gz` | 已签名 `.app` 的更新归档（应用安装内容，含签名） |
| `aura-mail-<from>-to-<version>-darwin-<arch>.delta` | 从最多 3 个已发布旧版本升级的增量包（体积更小；首版自动更新发布时暂无） |
| `update-darwin-<arch>.json` | 更新清单：版本、构建日期、中文更新日志 `notes` 与历史版本 `changelog`（最多 20 个版本）、归档/增量包地址、大小与签名 |

说明：

- 更新日志取自 `CHANGELOG.md` 的 `## [<version>]` / `## [<version>] - 日期` 段落，应用会直接展示中文 Markdown；
- 增量包需要上一个已发布版本的 Release 中含有对应平台的清单与签名归档；首版带自动更新机制的版本（例如 v0.3.0）没有历史清单，因此只生成完整归档，后续版本会自动生成增量包；
- `release.yml` 会先上传安装包与更新归档/增量包，再上传更新清单并发布 Release，避免应用读到尚未就绪的清单；
- v0.2.x 等旧版本不包含自动更新能力，用户升级到首个带自动更新的版本需要手动下载一次安装包；从该版本起，后续版本可在应用内自动检测、下载、校验、安装并重启。

### 在应用内验证更新（可选）

本地手动构建带签名更新的安装包时，将私钥通过环境变量传给 `mygo build`（不要写进配置文件或提交）：

```bash
MYGO_UPDATER_PRIVATE_KEY="$(cat /path/to/mygo-update.key)" pnpm mygo:build
```

构建完成后可在 `build/darwin-arm64/` 检查 `aura-mail-<version>-darwin-arm64.tar.gz` 与 `update-darwin-arm64.json`，并在安装的应用中通过 **设置 → 软件更新 → 检查更新** 验证日志展示与更新流程。
