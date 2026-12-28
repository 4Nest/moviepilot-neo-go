#!/usr/bin/env bash
# 统一推导 MoviePilot-Neo-Go 核心构建版本号（供 .github/workflows/build-custom.yml 与 Makefile 共用）。
#
# 规则优先级：
# 1. Tag 构建（GITHUB_REF=refs/tags/v*）：直接返回 ${GITHUB_REF#refs/tags/}（如 v1.0.16）。
# 2. 手动指定 release_tag（GITHUB_EVENT_NAME=workflow_dispatch 且 INPUT_RELEASE_TAG 非空）：直接返回 release_tag。
# 3. 非 tag 构建：
#    - 若无可用 git 提交信息（无 git 命令 / 非 git 仓库 / 空仓库），回退输出 dev。
#    - 若 HEAD 恰好位于正式版 tag（v[0-9]* 且不含 -）且非强制 beta 预发布通道，直接输出该精确正式 tag。
#    - 否则从最近正式版 tag（如 v1.0.15）递增 patch 段得到下一目标版本 vX.Y.(Z+1)（如 v1.0.16）：
#        * beta 通道 -> v1.0.16-beta.<short_sha>
#        * 其他非 tag 通道（main / latest / sha-only / Makefile 本地构建） -> v1.0.16-dev.<short_sha>
#    - 若仓库无任何正式版 v* tag（如浅克隆或全新仓库），按通道回退 v0.0.0-beta.<short_sha> / v0.0.0-dev.<short_sha>。
set -euo pipefail

REPO_DIR="${RESOLVE_VERSION_REPO_DIR:-.}"
CHANNEL_OVERRIDE="${RESOLVE_VERSION_CHANNEL:-}"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --repo-dir)
      if [[ $# -lt 2 ]]; then
        echo "resolve_version.sh: --repo-dir requires a value" >&2
        exit 2
      fi
      REPO_DIR="$2"
      shift 2
      ;;
    --channel)
      if [[ $# -lt 2 ]]; then
        echo "resolve_version.sh: --channel requires a value" >&2
        exit 2
      fi
      CHANNEL_OVERRIDE="$2"
      shift 2
      ;;
    *)
      echo "resolve_version.sh: unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

trim() {
  local s="$1"
  s="${s#"${s%%[![:space:]]*}"}"
  s="${s%"${s##*[![:space:]]}"}"
  printf '%s' "$s"
}

GITHUB_REF="$(trim "${GITHUB_REF:-}")"
GITHUB_EVENT_NAME="$(trim "${GITHUB_EVENT_NAME:-}")"
INPUT_RELEASE_TAG="$(trim "${INPUT_RELEASE_TAG:-}")"
INPUT_PUBLISH_CHANNEL="$(trim "${INPUT_PUBLISH_CHANNEL:-}")"
CHANNEL_OVERRIDE="$(trim "${CHANNEL_OVERRIDE}")"

# 1. Tag 构建（refs/tags/v*）
if [[ "${GITHUB_REF}" == refs/tags/v* ]]; then
  printf '%s\n' "${GITHUB_REF#refs/tags/}"
  exit 0
fi

# 2. workflow_dispatch 手动指定 release_tag
if [[ "${GITHUB_EVENT_NAME}" == "workflow_dispatch" && -n "${INPUT_RELEASE_TAG}" ]]; then
  printf '%s\n' "${INPUT_RELEASE_TAG}"
  exit 0
fi

# 3. 非 tag 构建：校验 git 环境与 HEAD commit
if ! command -v git >/dev/null 2>&1; then
  printf 'dev\n'
  exit 0
fi

short_sha="$(git -C "${REPO_DIR}" rev-parse --short HEAD 2>/dev/null || true)"
short_sha="$(trim "${short_sha}")"
if [[ -z "${short_sha}" ]]; then
  printf 'dev\n'
  exit 0
fi

# SemVer 2.0.0 禁止纯数字预发布段带前导零（如 0123456）；命中时追加 g 前缀保证解析合法且兼容 Docker tag 字符集
pre_sha="${short_sha}"
if [[ "${pre_sha}" =~ ^0[0-9]+$ ]]; then
  pre_sha="g${pre_sha}"
fi

# 判断是否属于 beta 预发布通道
is_beta=0
if [[ -n "${CHANNEL_OVERRIDE}" ]]; then
  if [[ "${CHANNEL_OVERRIDE}" == "beta" ]]; then
    is_beta=1
  fi
elif [[ "${GITHUB_REF}" == "refs/heads/beta" ]] \
  || [[ "${GITHUB_EVENT_NAME}" == "workflow_dispatch" && "${INPUT_PUBLISH_CHANNEL}" == "beta" ]]; then
  is_beta=1
elif [[ -z "${GITHUB_REF}" && -z "${GITHUB_EVENT_NAME}" ]]; then
  cur_branch="$(git -C "${REPO_DIR}" symbolic-ref --short HEAD 2>/dev/null || true)"
  if [[ "${cur_branch}" == "beta" ]]; then
    is_beta=1
  fi
fi

# 先检查 HEAD 是否恰好处于某个正式版 tag 上（非强制 beta 预发布通道时直接返回该精确正式 tag）
exact_tag="$(git -C "${REPO_DIR}" describe --tags --exact-match --match 'v[0-9]*' --exclude '*-*' 2>/dev/null || true)"
exact_tag="$(trim "${exact_tag}")"
if [[ -n "${exact_tag}" && "${is_beta}" -eq 0 ]]; then
  printf '%s\n' "${exact_tag}"
  exit 0
fi

# 从最近正式版 tag 递增 patch 段得到下一目标版本；若无正式版 tag 则回退 v0.0.0
latest_tag="$(git -C "${REPO_DIR}" describe --tags --match 'v[0-9]*' --exclude '*-*' --abbrev=0 2>/dev/null || true)"
latest_tag="$(trim "${latest_tag}")"

next_ver="v0.0.0"
if [[ "${latest_tag}" =~ ^v([0-9]+)\.([0-9]+)\.([0-9]+)$ ]]; then
  major=$((10#${BASH_REMATCH[1]}))
  minor=$((10#${BASH_REMATCH[2]}))
  patch=$((10#${BASH_REMATCH[3]} + 1))
  next_ver="v${major}.${minor}.${patch}"
elif [[ "${latest_tag}" =~ ^v([0-9]+)\.([0-9]+)$ ]]; then
  major=$((10#${BASH_REMATCH[1]}))
  minor=$((10#${BASH_REMATCH[2]}))
  next_ver="v${major}.${minor}.1"
fi

if [[ "${is_beta}" -eq 1 ]]; then
  printf '%s-beta.%s\n' "${next_ver}" "${pre_sha}"
else
  printf '%s-dev.%s\n' "${next_ver}" "${pre_sha}"
fi
