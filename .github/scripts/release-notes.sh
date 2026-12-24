#!/usr/bin/env bash
# 生成 Release 正文：上一个 tag 到当前 tag 之间的提交，按 Conventional Commits 前缀分组。
# 用法：release-notes.sh <tag> [<commit>]
# 正式版（tag 不含 -）只与上一个正式版比较，跳过预发布/测试 tag；预发布与任意上一个 tag 比较。
set -euo pipefail

TAG="$1"
SHA="${2:-$TAG}"
REPO="${GITHUB_REPOSITORY:-JokeenZhang/yunge}"

git rev-parse --verify --quiet "$SHA^{commit}" >/dev/null || { echo "invalid commit: $SHA" >&2; exit 1; }

# versionsort.suffix=- 让 v1.0.0-rc.1 排在 v1.0.0 之前
candidates=$(git -c versionsort.suffix=- tag -l 'v*' --sort=-v:refname --merged "$SHA" | grep -vxF "$TAG" || true)
if [[ "$TAG" != *-* ]]; then
  candidates=$(grep -v -- '-' <<<"$candidates" || true)
fi
prev=$(head -n1 <<<"$candidates")

range="$SHA"
[[ -n "$prev" ]] && range="$prev..$SHA"

feat=""; fix=""; other=""
while IFS=$'\t' read -r subject hash; do
  [[ -z "$subject" ]] && continue
  if [[ "$subject" =~ ^feat(\(([^\)]*)\))?!?:[[:space:]]*(.*)$ ]]; then
    feat+="- ${BASH_REMATCH[2]:+**${BASH_REMATCH[2]}**：}${BASH_REMATCH[3]} ($hash)"$'\n'
  elif [[ "$subject" =~ ^fix(\(([^\)]*)\))?!?:[[:space:]]*(.*)$ ]]; then
    fix+="- ${BASH_REMATCH[2]:+**${BASH_REMATCH[2]}**：}${BASH_REMATCH[3]} ($hash)"$'\n'
  else
    other+="- $subject ($hash)"$'\n'
  fi
done < <(git log --no-merges --pretty='%s%x09%h' "$range")

[[ -n "$feat" ]] && printf '## 新功能\n\n%s\n' "$feat"
[[ -n "$fix" ]] && printf '## 修复\n\n%s\n' "$fix"
[[ -n "$other" ]] && printf '## 其他\n\n%s\n' "$other"
[[ -z "$feat$fix$other" ]] && printf '本版本无新提交。\n\n'

if [[ -n "$prev" ]]; then
  printf '**完整对比**：https://github.com/%s/compare/%s...%s\n\n' "$REPO" "$prev" "$TAG"
fi

printf -- '---\n\n'
printf '二进制包（未签名）：macOS 首次运行如遇 Gatekeeper 提示，可执行 `xattr -d com.apple.quarantine ./yunge` 或在「系统设置 → 隐私与安全性」中允许；Windows 如遇 SmartScreen 请选择「仍要运行」。\n\n'
printf 'Docker：`ghcr.io/%s:%s`\n' "$(tr '[:upper:]' '[:lower:]' <<<"$REPO")" "${TAG#v}"
