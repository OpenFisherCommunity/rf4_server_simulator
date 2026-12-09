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
  grep -Fq "不要分享 config.yaml、certs" "${quickstart}"
  grep -Fq "先复制再启动新版" "${quickstart}"
  grep -Fq "bin\join.exe" "${quickstart}"
  grep -Fq "http://127.0.0.1:9500/admin/" "${quickstart}"
  grep -Fq "rf4_x64.exe" "${quickstart}"
  grep -Fq 'if not exist "bin\launcher.exe"' "${launcher_cmd}"
  grep -Fq 'start "" "bin\launcher.exe"' "${launcher_cmd}"

  local lines crlf
  lines="$(awk 'END { print NR }' "${launcher_cmd}")"
  crlf="$(awk 'sub(/\r$/, "") { n++ } END { print n + 0 }' "${launcher_cmd}")"
  [[ "${lines}" -eq "${crlf}" ]]

  if [[ "${channel}" == "preview" ]]; then
    grep -Fq "这是 Preview 包" "${quickstart}"
  else
    ! grep -Fq "这是 Preview 包" "${quickstart}"
  fi
}

check_case stable
check_case preview
echo "stage-windows-quickstart: stable/preview ok"
