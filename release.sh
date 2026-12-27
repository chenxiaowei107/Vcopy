#!/usr/bin/env bash
# Vcopy 一键发布到 Gitee 发行版 · © 小巍工作室
#
# 用法：./release.sh 1.1 [说明.md]      正式发布 v1.1
#       ./release.sh 1.1 --dry-run      只检查和编译，不打标签、不上传
#
# 令牌从系统钥匙环读取（只需存一次）：
#   secret-tool store --label="Gitee Vcopy 发版令牌" service gitee user vicent107
# 令牌只通过标准输入交给 curl，不会出现在命令行参数、日志或文件里。
set -euo pipefail
cd "$(dirname "$0")"

OWNER=vicent107
REPO=Vcopy
API="https://gitee.com/api/v5/repos/$OWNER/$REPO"

die() { echo "✗ $*" >&2; exit 1; }
step() { echo "▶ $*"; }

VERSION="${1:-}"
[[ "$VERSION" =~ ^[0-9]+(\.[0-9]+){1,2}$ ]] || die "用法：./release.sh 版本号 [说明.md | --dry-run]，例如 ./release.sh 1.1"
TAG="v$VERSION"
DRY=0
NOTES_FILE=""
case "${2:-}" in
  --dry-run) DRY=1 ;;
  "") ;;
  *) NOTES_FILE="$2"; [ -f "$NOTES_FILE" ] || die "找不到说明文件 $NOTES_FILE" ;;
esac

# ---------- 1. 检查 ----------
step "检查代码状态"
[ "$(git rev-parse --abbrev-ref HEAD)" = master ] || die "请先切换到 master 分支"
[ -z "$(git status --porcelain)" ] || die "还有没提交的改动，请先提交"
git fetch -q origin
[ "$(git rev-parse HEAD)" = "$(git rev-parse origin/master)" ] || \
  [ "$(git merge-base HEAD origin/master)" = "$(git rev-parse origin/master)" ] || die "Gitee 上有本地没有的提交，请先 git pull"
git rev-parse -q --verify "refs/tags/$TAG" >/dev/null && die "标签 $TAG 已经存在"
git ls-remote --exit-code --tags origin "refs/tags/$TAG" >/dev/null 2>&1 && die "Gitee 上已经有标签 $TAG"

if [ "$DRY" = 0 ]; then
  command -v secret-tool >/dev/null || die "没有 secret-tool（sudo apt install libsecret-tools）"
  TOKEN="$(secret-tool lookup service gitee user "$OWNER" | tr -d '\n')" || true
  [ -n "${TOKEN:-}" ] || die "钥匙环里没有 Gitee 令牌，请先执行：secret-tool store --label=\"Gitee Vcopy 发版令牌\" service gitee user $OWNER"
  code=$(printf '%s' "$TOKEN" | curl -s -G -o /dev/null -w '%{http_code}' --data-urlencode "access_token@-" "$API/collaborators")
  [ "$code" = 200 ] || die "令牌无效或已被删除（Gitee 返回 $code），请在 Gitee 重新生成后再存一次"
fi

step "运行测试"
go vet ./...
go test -count=1 ./... >/dev/null || die "测试没通过，先修好再发布"

# ---------- 2. 编译 ----------
step "编译 4 个平台"
VERSION="$VERSION" ./build.sh >/dev/null
FILES=(Vcopy-amd64 Vcopy-arm64 Vcopy-windows-amd64.exe Vcopy-windows-386.exe)
(cd dist && sha256sum "${FILES[@]}" > SHA256SUMS.txt)
FILES+=(SHA256SUMS.txt)
(cd dist && ls -lh "${FILES[@]}")

# ---------- 3. 发行说明 ----------
BODY="$(mktemp)"
trap 'rm -f "$BODY"' EXIT
PREV="$(git describe --tags --abbrev=0 2>/dev/null || true)"
{
  if [ -n "$NOTES_FILE" ]; then
    cat "$NOTES_FILE"
  else
    echo "## 更新内容"
    echo
    if [ -n "$PREV" ]; then
      git log --no-merges --format='- %s' "$PREV..HEAD"
    else
      git log --no-merges --format='- %s'
    fi
  fi
  cat <<'EOF'

## 下载哪个

| 文件 | 适用 |
| --- | --- |
| `Vcopy-amd64` | 麒麟 / Linux，x86_64（兆芯、海光、Intel、AMD） |
| `Vcopy-arm64` | 麒麟 / Linux，ARM64（飞腾、鲲鹏） |
| `Vcopy-windows-amd64.exe` | Windows 10 64 位 |
| `Vcopy-windows-386.exe` | Windows 10 32 位 |

麒麟上下载后要先允许执行：右键 → 属性 → 权限，勾选“允许作为程序执行”，或在终端执行 `chmod +x Vcopy-amd64`。第一次运行时如果安全中心弹窗，点“允许”。更新版本时如果覆盖不了旧文件，先删掉旧文件再放新的。详细说明见仓库首页的 README。

`SHA256SUMS.txt` 用来核对下载的文件是否完整：`sha256sum -c SHA256SUMS.txt`。
EOF
} > "$BODY"

if [ "$DRY" = 1 ]; then
  echo
  echo "———— 发行说明预览 ————"
  cat "$BODY"
  echo "——————————————————————"
  echo "✓ 预检通过（--dry-run：没有打标签，也没有上传）"
  exit 0
fi

# ---------- 4. 标签 ----------
step "推送代码和标签 $TAG"
git push -q origin master
git tag -a "$TAG" -m "Vcopy $VERSION"
git push -q origin "$TAG"

# ---------- 5. 发行版 ----------
step "创建发行版 Vcopy $VERSION"
RESP=$(printf '%s' "$TOKEN" | curl -s -X POST "$API/releases" \
  -F "access_token=<-" --form-string "tag_name=$TAG" --form-string "name=Vcopy $VERSION" \
  --form-string "target_commitish=master" -F "body=<$BODY")
RID=$(printf '%s' "$RESP" | python3 -c 'import sys,json; print(json.load(sys.stdin).get("id") or "")' 2>/dev/null || true)
[ -n "$RID" ] || die "创建发行版失败：$RESP
（标签 $TAG 已推送，可以到 https://gitee.com/$OWNER/$REPO/releases 手动创建）"

for f in "${FILES[@]}"; do
  step "上传 $f"
  ok=""
  for attempt in 1 2 3; do
    R=$(printf '%s' "$TOKEN" | curl -s -X POST "$API/releases/$RID/attach_files" -F "access_token=<-" -F "file=@dist/$f")
    if printf '%s' "$R" | grep -q "\"name\":\"$f\""; then ok=1; break; fi
    sleep 3
  done
  [ -n "$ok" ] || die "上传 $f 失败：$R
（发行版已创建，可以到 https://gitee.com/$OWNER/$REPO/releases/tag/$TAG 手动补传）"
done
unset TOKEN

# ---------- 6. 核对 ----------
step "下载核对"
TMP="$(mktemp -d)"
curl -sfL -o "$TMP/SHA256SUMS.txt" "https://gitee.com/$OWNER/$REPO/releases/download/$TAG/SHA256SUMS.txt"
curl -sfL -o "$TMP/Vcopy-amd64" "https://gitee.com/$OWNER/$REPO/releases/download/$TAG/Vcopy-amd64"
(cd "$TMP" && sha256sum -c --ignore-missing --quiet SHA256SUMS.txt) || die "下载下来的文件和本地不一致，请到网页上检查"
rm -rf "$TMP"

echo "✓ 发布完成：https://gitee.com/$OWNER/$REPO/releases/tag/$TAG"
