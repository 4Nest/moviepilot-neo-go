#!/usr/bin/env bash
# 将仓库内 docs/wiki/*.md 一键同步推送至 GitHub Wiki（4Nest/moviepilot-neo-go.wiki.git）。
# 前置条件：首次使用前请在 GitHub 仓库网页的 Wiki 标签页点击一次「Create the first page」初始化 Wiki 仓库。
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
WIKI_SRC="${REPO_ROOT}/docs/wiki"
WIKI_URL="${WIKI_URL:-https://github.com/4Nest/moviepilot-neo-go.wiki.git}"

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

echo "[sync-wiki] Cloning ${WIKI_URL}..."
git clone "$WIKI_URL" "$TMP_DIR/wiki"

rm -f "$TMP_DIR/wiki/"*.md
cp "$WIKI_SRC/"*.md "$TMP_DIR/wiki/"

cd "$TMP_DIR/wiki"
git add -A
if git diff --cached --quiet; then
  echo "[sync-wiki] Wiki 已是最新，无需推送。"
  exit 0
fi

git commit -m "docs(wiki): sync wiki pages from docs/wiki"
git push origin HEAD
echo "[sync-wiki] 同步推送完成！"
