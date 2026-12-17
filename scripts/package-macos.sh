#!/usr/bin/env bash
set -euo pipefail

# 在 macOS 上构建指定架构的 Aura Mail.app，校验签名，并产出标准 .dmg 与 .zip。
# 使用纯命令行 hdiutil（零 Finder GUI 依赖），保证在无头 CI Runner 上稳定执行。

ARCH="${1:?用法: $0 <arm64|amd64> <version> [sign_identity] [out_dir]}"
VERSION="${2:?缺少版本号}"
SIGN_IDENTITY="${3:--}"
OUT_DIR="${4:-release}"

PLATFORM="darwin/${ARCH}"
BUILD_DIR="build/darwin-${ARCH}"
APP_PATH="${BUILD_DIR}/Aura Mail.app"
DMG_NAME="aura-mail-${VERSION}-${ARCH}.dmg"
ZIP_NAME="aura-mail-${VERSION}-${ARCH}.zip"

mkdir -p "${OUT_DIR}"

echo "==> [1/5] 构建 ${PLATFORM} (version=${VERSION}, sign=${SIGN_IDENTITY})"
go run github.com/egoist/mygo/cmd/mygo@v1.0.0-beta.13 build \
  -platform "${PLATFORM}" \
  -version "${VERSION}" \
  -sign "${SIGN_IDENTITY}" \
  -skip-build-command \
  -skip-dmg

if [[ ! -d "${APP_PATH}" ]]; then
  echo "错误：未找到构建产物 ${APP_PATH}" >&2
  exit 1
fi

echo "==> [2/5] 校验代码签名 (${APP_PATH})"
codesign --verify --deep --strict --verbose=2 "${APP_PATH}"
codesign -dvv "${APP_PATH}" 2>&1 | grep -E 'Identifier=|Authority=|Signature=|TeamIdentifier=' || true

echo "==> [3/5] 打包 ZIP (${OUT_DIR}/${ZIP_NAME})"
rm -f "${OUT_DIR}/${ZIP_NAME}"
ditto -c -k --sequesterRsrc --keepParent "${APP_PATH}" "${OUT_DIR}/${ZIP_NAME}"

echo "==> [4/5] 生成 DMG (${OUT_DIR}/${DMG_NAME})"
STAGE_DIR="$(mktemp -d)"
trap 'rm -rf "${STAGE_DIR}"' EXIT
cp -R "${APP_PATH}" "${STAGE_DIR}/Aura Mail.app"
ln -s /Applications "${STAGE_DIR}/Applications"

rm -f "${OUT_DIR}/${DMG_NAME}"
hdiutil create \
  -volname "Aura Mail ${VERSION}" \
  -srcfolder "${STAGE_DIR}" \
  -ov \
  -format UDZO \
  "${OUT_DIR}/${DMG_NAME}"

if [[ "${SIGN_IDENTITY}" != "-" ]]; then
  codesign --force --sign "${SIGN_IDENTITY}" "${OUT_DIR}/${DMG_NAME}"
fi

echo "==> [5/5] 收集签名自动更新产物（归档 / 增量包 / 更新清单）"
UPDATE_ARCHIVE="${BUILD_DIR}/aura-mail-${VERSION}-darwin-${ARCH}.tar.gz"
UPDATE_MANIFEST="${BUILD_DIR}/update-darwin-${ARCH}.json"
if [[ ! -f "${UPDATE_ARCHIVE}" || ! -f "${UPDATE_MANIFEST}" ]]; then
  echo "错误：未找到签名自动更新产物（${UPDATE_ARCHIVE} / ${UPDATE_MANIFEST}）" >&2
  echo "请确认构建环境已提供 MYGO_UPDATER_PRIVATE_KEY Secret，且 CHANGELOG.md 包含 ## [${VERSION}] 版本节。" >&2
  exit 1
fi
cp -f "${UPDATE_ARCHIVE}" "${OUT_DIR}/"
shopt -s nullglob
for delta in "${BUILD_DIR}"/aura-mail-*-to-"${VERSION}"-darwin-"${ARCH}".delta; do
  cp -f "${delta}" "${OUT_DIR}/"
done
shopt -u nullglob
cp -f "${UPDATE_MANIFEST}" "${OUT_DIR}/"

echo "✅ 完成 ${PLATFORM} 打包：${OUT_DIR}/${DMG_NAME}、${OUT_DIR}/${ZIP_NAME} 与 ${OUT_DIR}/update-darwin-${ARCH}.json"
