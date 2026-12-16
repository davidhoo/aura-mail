#!/usr/bin/env bash
set -euo pipefail

# 生成规范的中文 GitHub Release 更新日志：
# 1. 优先从 CHANGELOG.md 提取当前版本（## [x.y.z]）的手写说明；
# 2. 若 CHANGELOG.md 中无对应版本节，则按上一个 Tag 至当前 Tag 的提交记录自动分类生成；
# 3. 底部统一附加安装方式、代码签名说明与 SHA256 校验指引。

TAG="${1:?用法: $0 <tag> [sign_mode] [include_intel]}"
SIGN_MODE="${2:-ad-hoc}"
INCLUDE_INTEL="${3:-auto}"
VERSION="${TAG#v}"

if [[ "$INCLUDE_INTEL" == "auto" ]]; then
  if [[ -f "release/aura-mail-${VERSION}-amd64.dmg" || -f "release/aura-mail-${VERSION}-amd64.zip" ]]; then
    INCLUDE_INTEL="true"
  else
    INCLUDE_INTEL="false"
  fi
fi

extract_from_changelog() {
  local ver="$1"
  if [[ ! -f CHANGELOG.md ]]; then
    return 1
  fi
  awk -v ver="$ver" '
    BEGIN { in_sec = 0; found = 0 }
    /^## \[/ {
      if (in_sec) { exit }
      if ($0 ~ "^## \\[" ver "\\]") {
        in_sec = 1
        found = 1
        next
      }
    }
    in_sec { print }
    END { if (!found) exit 1 }
  ' CHANGELOG.md
}

generate_from_git() {
  local prev_tag
  prev_tag="$(git describe --tags --abbrev=0 "${TAG}^" 2>/dev/null || true)"
  local range="${TAG}"
  if [[ -n "$prev_tag" ]]; then
    range="${prev_tag}..${TAG}"
    echo "本版本包含自 \`${prev_tag}\` 以来的全部更新："
  else
    echo "本版本为 **Aura Mail ${TAG}** 首次公开发布。"
  fi
  echo ""

  local feats fixes styles docs chores others
  feats="$(git log "$range" --no-merges --pretty=format:'- %s (`%h`)' --grep='^feat' || true)"
  fixes="$(git log "$range" --no-merges --pretty=format:'- %s (`%h`)' --grep='^fix' || true)"
  styles="$(git log "$range" --no-merges --pretty=format:'- %s (`%h`)' --grep='^style\|^refactor\|^perf' || true)"
  docs="$(git log "$range" --no-merges --pretty=format:'- %s (`%h`)' --grep='^docs' || true)"
  chores="$(git log "$range" --no-merges --pretty=format:'- %s (`%h`)' --grep='^chore\|^ci\|^build\|^test' || true)"
  others="$(git log "$range" --no-merges --pretty=format:'- %s (`%h`)' | grep -Ev '^- (feat|fix|style|refactor|perf|docs|chore|ci|build|test)(\(|:)' || true)"

  if [[ -n "$feats" ]]; then
    echo "### ✨ 新增功能"
    echo "$feats"
    echo ""
  fi
  if [[ -n "$fixes" ]]; then
    echo "### 🐛 问题修复"
    echo "$fixes"
    echo ""
  fi
  if [[ -n "$styles" ]]; then
    echo "### 🎨 体验与优化"
    echo "$styles"
    echo ""
  fi
  if [[ -n "$docs" ]]; then
    echo "### 📝 文档更新"
    echo "$docs"
    echo ""
  fi
  if [[ -n "$chores" ]]; then
    echo "### 🔧 构建与工程"
    echo "$chores"
    echo ""
  fi
  if [[ -n "$others" ]]; then
    echo "### 📌 其他变更"
    echo "$others"
    echo ""
  fi
}

echo "## Aura Mail ${TAG}"
echo ""

BODY=""
if BODY="$(extract_from_changelog "$VERSION" 2>/dev/null)" && [[ -n "${BODY//[[:space:]]/}" ]]; then
  printf '%s\n' "$BODY"
else
  generate_from_git
fi

cat <<EOF

---

### 📦 下载说明

| 架构 | 适用机型 | 推荐安装包 |
| :--- | :--- | :--- |
| **Apple Silicon (\`arm64\`)** | M1–M6 等 Apple Silicon 系列 Mac | \`aura-mail-${VERSION}-arm64.dmg\`（或 \`.zip\`） |
EOF

if [[ "$INCLUDE_INTEL" == "true" ]]; then
  cat <<EOF
| **Intel (\`amd64\`)** | x86_64 Intel Mac | \`aura-mail-${VERSION}-amd64.dmg\`（或 \`.zip\`） |
EOF
fi

cat <<EOF

- 安装方式：双击 \`.dmg\` 并将 **Aura Mail.app** 拖入 **Applications（应用程序）** 目录即可。
- 校验文件完整性：下载 \`SHA256SUMS.txt\` 后运行 \`shasum -a 256 -c SHA256SUMS.txt\`。
EOF

if [[ "$INCLUDE_INTEL" != "true" ]]; then
  cat <<'EOF'
- **Intel Mac（x86_64）说明**：为节省开源 CI 免费额度，默认 Tag 发布仅预构建 Apple Silicon（`arm64`）；如需 Intel 安装包，可在 GitHub Actions 手动运行 `Release macOS` 并勾选 `include_intel`，或按 README 在本地源码构建。
EOF
fi

cat <<EOF

### 🔐 签名与首次打开提示

EOF

if [[ "$SIGN_MODE" == "fixed-cert" ]]; then
  cat <<'EOF'
本版本使用仓库固定的自签名代码签名证书构建（Bundle ID：`net.liuweifeng.auramail`），**跨版本升级时 macOS Keychain 授权保持一致**，无需每次升级重新授权。

由于未经过 Apple Developer 付费公证，首次从浏览器下载打开时 Gatekeeper 可能提示「无法验证开发者」，按以下任一方式放行一次即可：
1. 在访达中 **右键点击** `Aura Mail.app` → 点击「打开」→ 在弹窗中确认打开；
2. 或在终端执行：
   ```bash
   xattr -dr com.apple.quarantine "/Applications/Aura Mail.app"
   ```
EOF
else
  cat <<'EOF'
本版本使用 macOS Ad-Hoc 签名构建（未配置固定签名证书 Secrets）。首次从浏览器下载打开时，请在访达中右键点击 `Aura Mail.app` 选择「打开」，或在终端执行：
```bash
xattr -dr com.apple.quarantine "/Applications/Aura Mail.app"
```
EOF
fi
