#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
STAGE_SCRIPT="${ROOT}/.github/scripts/stage-windows-quickstart.sh"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT

COMMIT_SHA=0123456789abcdef0123456789abcdef01234567

check_case() {
  local channel="$1"
  local stage="${TMP}/${channel}"

  bash "${STAGE_SCRIPT}" "${stage}" test-version "${COMMIT_SHA}" "${channel}"

  local quickstart="${stage}/快速开始.txt"
  local launcher_cmd="${stage}/启动服务器.cmd"
  [[ -f "${quickstart}" ]]
  [[ -f "${launcher_cmd}" ]]

  grep -Fq "rf4_server_simulator test-version 快速开始" "${quickstart}"
  grep -Fq "Commit: ${COMMIT_SHA}" "${quickstart}"
  grep -Fq "服主在后台给你建的玩家账号" "${quickstart}"
  grep -Fq "发布包必需，勿删" "${quickstart}"
  grep -Fq "不要分享 data" "${quickstart}"
  grep -Fq "先复制再启动新版" "${quickstart}"
  grep -Fq "bin\join.exe" "${quickstart}"
  grep -Fq "http://127.0.0.1:9500/admin/" "${quickstart}"
  grep -Fq "rf4_x64.exe" "${quickstart}"
  grep -Fq 'if not exist "bin\launcher.exe"' "${launcher_cmd}"
  grep -Fq 'start "" "bin\launcher.exe"' "${launcher_cmd}"

  # 启动脚本必须是 CRLF：Windows 双击 cmd 时，LF-only 的批处理在部分版本上会
  # 被逐行误解析。用 tr 数字节而不用 awk 的 /\r$/——POSIX awk 不认 \r 转义，
  # Windows 上的 gawk 会把它当字面量 r，断言会永远失败（假红）。
  local lines cr
  lines="$(tr -cd '\n' < "${launcher_cmd}" | wc -c | tr -d ' ')"
  cr="$(tr -cd '\r' < "${launcher_cmd}" | wc -c | tr -d ' ')"
  [[ "${lines}" -eq "${cr}" ]]

  if [[ "${channel}" == "preview" ]]; then
    grep -Fq "这是 Preview 包" "${quickstart}"
  else
    ! grep -Fq "这是 Preview 包" "${quickstart}"
  fi
}

check_case stable
check_case preview
echo "stage-windows-quickstart: stable/preview ok"
