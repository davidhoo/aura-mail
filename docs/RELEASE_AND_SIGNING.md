# 发布流程与 macOS 代码签名说明

本文档说明 Aura Mail 的标准化 Tag 发布流程以及 macOS 代码签名方案。

---

## 一、标准发布流程

每次发布新版本仅需 3 步：

1. 在 [`CHANGELOG.md`](../CHANGELOG.md) 顶部添加新版本节（如 `## [0.2.0] - YYYY-MM-DD`），并同步更新 [`mygo.config.ts`](../mygo.config.ts) 与 [`package.json`](../package.json) 中的 `version`。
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
4. 生成 `SHA256SUMS.txt` 校验清单；
5. 通过 [`scripts/generate-release-notes.sh`](../scripts/generate-release-notes.sh) 生成中文更新日志（优先读取 `CHANGELOG.md` 对应版本，若缺失则自动按上一 Tag 至今的提交记录分类汇总）；
6. 创建（或幂等更新）GitHub Release 并上传全部产物。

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
