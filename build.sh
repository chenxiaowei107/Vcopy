#!/usr/bin/env bash
# Vcopy 编译脚本 · © 小巍工作室
#
# 版本号：发版时由 release.sh 通过 VERSION=1.2 传入；平时编译取最近的标签（开发版会带上提交号）。
# 版本号、作者（小巍工作室）、版权年份会写进：
#   - 所有程序：窗口底部的版权行、Vcopy --version 的输出
#   - Windows 版：文件属性里的“文件版本 / 产品版本 / 版权 / 公司”
set -e
cd "$(dirname "$0")"
mkdir -p dist

AUTHOR="小巍工作室"
TAG_VER="$(git describe --tags --abbrev=0 2>/dev/null | sed 's/^v//')"
if [ -n "${VERSION:-}" ]; then
  SHOWVER="$VERSION"          # 正式发版：1.2
  NUMVER="$VERSION"
else
  SHOWVER="$(git describe --tags --dirty 2>/dev/null | sed 's/^v//')"  # 开发版：1.1-3-g2501bdd-dirty
  SHOWVER="${SHOWVER:-dev}"
  NUMVER="${TAG_VER:-1.0}"
fi
WINVER="$(echo "$NUMVER.0.0.0" | cut -d. -f1-4)"
YEAR="$(date +%Y)"
[ "$YEAR" = 2026 ] && CYEAR=2026 || CYEAR="2026-$YEAR"
COPYRIGHT="© $CYEAR $AUTHOR"
echo "版本 $SHOWVER（$WINVER）· $COPYRIGHT"

# 写进程序里的版本号
LDX="-X main.appVersion=$SHOWVER"
LDFLAGS="-s -w $LDX"

echo "正在编译 麒麟/Linux x86_64（兆芯、海光、Intel、AMD）..."
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="$LDFLAGS" -o dist/Vcopy-amd64 .

echo "正在编译 麒麟/Linux ARM64（飞腾、鲲鹏）..."
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="$LDFLAGS" -o dist/Vcopy-arm64 .

# Windows 版内嵌图标、版本号、作者和清单。没有这些的程序在 360 等杀毒软件眼里更像“来路不明”，容易误报。
# winres/winres.json 是模板：里面的 {{VERSION}}、{{COPYRIGHT}} 在这里替换成实际内容
echo "正在生成 Windows 图标和版本信息..."
WRDIR="$(mktemp -d)"
trap 'rm -rf "$WRDIR"' EXIT
sed -e "s/{{VERSION}}/$WINVER/g" -e "s/{{COPYRIGHT}}/$COPYRIGHT/g" -e "s/{{AUTHOR}}/$AUTHOR/g" \
  winres/winres.json > "$WRDIR/winres.json"
cp web/icon.png "$WRDIR/icon.png"
go run github.com/tc-hib/go-winres@v0.3.3 make --in "$WRDIR/winres.json" --out rsrc \
  --arch amd64,386 --product-version "$WINVER" --file-version "$WINVER"

# Windows 版不去掉符号表（不加 -s -w）：去掉符号的 Go 程序看起来像“加了壳、故意隐藏”的木马，
# 是杀毒软件启发式误报（如 Trojan.Win64.SilverFox 之类）最常见的诱因之一。代价是程序大 2~3MB
WINLDFLAGS="-H=windowsgui $LDX"

echo "正在编译 Windows 10 64 位..."
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="$WINLDFLAGS" -o dist/Vcopy-windows-amd64.exe .

echo "正在编译 Windows 10 32 位..."
CGO_ENABLED=0 GOOS=windows GOARCH=386 go build -trimpath -ldflags="$WINLDFLAGS" -o dist/Vcopy-windows-386.exe .

echo "完成，产物在 dist/："
ls -lh dist/
