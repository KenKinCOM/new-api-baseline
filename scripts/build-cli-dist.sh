#!/usr/bin/env bash
# 交叉编译 newapi-cli 的 5 个平台并打包。
#
#   bash scripts/build-cli-dist.sh                 # 版本自动取 cli/v* tag 或短 commit
#   bash scripts/build-cli-dist.sh cli/v0.1.0      # 指定版本
#
# 产物落 dist/cli/：5 个裸二进制 + 5 个压缩包 + 1 个 deb + sha256sums.txt
set -euo pipefail

cd "$(dirname "$0")/.."

FULL_VER="${1:-$(git describe --tags --match 'cli/v*' --always --dirty 2>/dev/null || git rev-parse --short HEAD)}"
# 文件名与 deb 版本不能带 "/"，去掉 cli/ 前缀与开头的 v
SEMVER="$(printf '%s' "$FULL_VER" | sed -E 's#^cli/v?##; s#^v##')"
COMMIT="$(git rev-parse --short HEAD)"
DATE="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
LDFLAGS="-s -w -X main.version=${FULL_VER} -X main.commit=${COMMIT} -X main.buildDate=${DATE}"

OUT="dist/cli"
rm -rf "$OUT"
mkdir -p "$OUT"

TARGETS="linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64"

echo "version : $FULL_VER  (file tag $SEMVER)"
echo "commit  : $COMMIT"
echo "date    : $DATE"
echo

for t in $TARGETS; do
  os="${t%/*}"; arch="${t#*/}"
  bin="newapi-cli-${os}-${arch}"
  [ "$os" = "windows" ] && bin="${bin}.exe"

  GOWORK=off CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" \
    go build -trimpath -ldflags "$LDFLAGS" -o "$OUT/$bin" ./cmd/newapi-cli

  # 归档名带版本号
  case "$os" in
    linux)   tar -C "$OUT" -czf "$OUT/newapi-cli_${SEMVER}_${os}_${arch}.tar.gz" "$bin" ;;
    windows|darwin) (cd "$OUT" && zip -q "newapi-cli_${SEMVER}_${os}_${arch}.zip" "$bin") ;;
  esac
  printf "  %-22s %s B\n" "$bin" "$(stat -c%s "$OUT/$bin")"
done

# ---- deb（仅 amd64；没有 dpkg-deb 就跳过）----
if command -v dpkg-deb >/dev/null 2>&1; then
  root="$OUT/.deb-root"
  rm -rf "$root"
  mkdir -p "$root/DEBIAN" "$root/usr/bin"
  cp "$OUT/newapi-cli-linux-amd64" "$root/usr/bin/newapi-cli"
  chmod 755 "$root/usr/bin/newapi-cli"
  cat > "$root/DEBIAN/control" <<EOF
Package: newapi-cli
Version: ${SEMVER}
Section: utils
Priority: optional
Architecture: amd64
Maintainer: new-api-cli maintainers
Homepage: https://github.com/KenKinCOM/new-api-baseline
Description: CLI client for New API instances
 Command line client for a New API gateway: read-only queries over the
 management API plus dry-run guarded write commands.
EOF
  dpkg-deb --build --root-owner-group "$root" "$OUT/newapi-cli_${SEMVER}_amd64.deb" >/dev/null
  rm -rf "$root"
  printf "  %-22s %s B\n" "newapi-cli_${SEMVER}_amd64.deb" "$(stat -c%s "$OUT/newapi-cli_${SEMVER}_amd64.deb")"
else
  echo "  (skip deb: dpkg-deb not found)"
fi

# ---- 校验和 ----
# 只覆盖要发布的文件（压缩包 + deb）。裸二进制不进 release，写进 sums 会让
# 用户执行 `sha256sum -c` 时报 "No such file"。
(cd "$OUT" && sha256sum *.zip *.tar.gz *.deb 2>/dev/null > sha256sums.txt)
echo
echo "--- $OUT ---"
ls -1 "$OUT"
echo
echo "校验和行数: $(wc -l < "$OUT/sha256sums.txt")"
