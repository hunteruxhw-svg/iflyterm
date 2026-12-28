#!/usr/bin/env bash
set -euo pipefail

# iFlyTerm macOS / Linux Uninstaller
# Usage: ./scripts/uninstall.sh [--bin-dir ~/.local/bin] [--purge]

BIN_DIR="${HOME}/.local/bin"
PURGE="0"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --bin-dir)
      if [[ $# -lt 2 ]]; then echo "错误：--bin-dir 缺少参数" >&2; exit 1; fi
      BIN_DIR="$2"; shift 2 ;;
    --purge)
      PURGE="1"; shift ;;
    -h|--help)
      echo "Usage: $0 [--bin-dir DIR] [--purge]"
      exit 0 ;;
    *)
      echo "Unknown option: $1" >&2
      exit 1 ;;
  esac
done

OS="$(uname -s)"
TARGET_BIN="${BIN_DIR}/iflyterm"
LEGACY_BIN="${BIN_DIR}/tailterm"

# Strictly match Go server/fs_unix.go stateRootDir()
if [[ -n "${IFLYTERM_STATE_DIR:-}" ]]; then
  STATE_DIR="${IFLYTERM_STATE_DIR}"
elif [[ -n "${WT_MIRROR_STATE_DIR:-}" ]]; then
  STATE_DIR="${WT_MIRROR_STATE_DIR}"
elif [[ "${OS}" == "Darwin" ]]; then
  STATE_DIR="${HOME}/Library/Application Support/iFlyTerm"
else
  if [[ -n "${XDG_STATE_HOME:-}" && "${XDG_STATE_HOME}" == /* ]]; then
    STATE_DIR="${XDG_STATE_HOME}/iflyterm"
  else
    STATE_DIR="${HOME}/.local/state/iflyterm"
  fi
fi

echo "正在卸载 iFlyTerm..."

if [[ "${OS}" == "Darwin" ]]; then
  PLIST_PATH="${HOME}/Library/LaunchAgents/io.qzz.ifly.term.plist"
  UID_NUM="$(id -u)"
  launchctl bootout "gui/${UID_NUM}/io.qzz.ifly.term" 2>/dev/null || true
  rm -f "${PLIST_PATH}"
  echo "[1/3] 已停止并移除 macOS LaunchAgent"
elif [[ "${OS}" == "Linux" ]]; then
  UNIT_PATH="${XDG_CONFIG_HOME:-${HOME}/.config}/systemd/user/iflyterm.service"
  if command -v systemctl >/dev/null 2>&1 && systemctl --user show-environment >/dev/null 2>&1; then
    systemctl --user disable --now iflyterm.service 2>/dev/null || true
    rm -f "${UNIT_PATH}"
    systemctl --user daemon-reload 2>/dev/null || true
  else
    rm -f "${UNIT_PATH}"
  fi
  echo "[1/3] 已停止并移除 Linux systemd 用户服务"
fi

REMOVED_ANY="0"
if [[ -x "${TARGET_BIN}" ]]; then
  "${TARGET_BIN}" web-daemon stop 2>/dev/null || true
  "${TARGET_BIN}" hook uninstall 2>/dev/null || true
  rm -f "${TARGET_BIN}"
  REMOVED_ANY="1"
fi
if [[ -L "${LEGACY_BIN}" ]]; then
  rm -f "${LEGACY_BIN}"
  REMOVED_ANY="1"
elif [[ -x "${LEGACY_BIN}" ]]; then
  "${LEGACY_BIN}" web-daemon stop 2>/dev/null || true
  "${LEGACY_BIN}" hook uninstall 2>/dev/null || true
  rm -f "${LEGACY_BIN}"
  REMOVED_ANY="1"
fi
if [[ "${REMOVED_ANY}" == "1" ]]; then
  echo "[2/3] 已移除 Hook 与二进制 ${TARGET_BIN}"
else
  echo "[2/3] 未找到 ${TARGET_BIN}，跳过二进制移除"
fi

# Clean # iFlyTerm PATH entries added by install.sh
for rc in "${HOME}/.zshrc" "${HOME}/.bashrc" "${HOME}/.bash_profile"; do
  if [[ -f "${rc}" ]] && grep -Fq '# iFlyTerm PATH' "${rc}" 2>/dev/null; then
    tmp_rc="${rc}.iflyterm.tmp.$$"
    (grep -Fv '# iFlyTerm PATH' "${rc}" || true) > "${tmp_rc}"
    cat "${tmp_rc}" > "${rc}" && rm -f "${tmp_rc}"
    echo "      已从 ${rc} 移除 iFlyTerm PATH 配置"
  fi
done

if [[ "${PURGE}" == "1" ]]; then
  CLEAN_STATE="${STATE_DIR%/}"
  CLEAN_HOME="${HOME%/}"
  if [[ -z "${CLEAN_STATE}" || "${CLEAN_STATE}" != /* || "${CLEAN_STATE}" == "/" || "${CLEAN_STATE}" == "${CLEAN_HOME}" || "${CLEAN_STATE}" == "/tmp" || "${CLEAN_STATE}" == "/var" || "${CLEAN_STATE}" == "/Users" || "${CLEAN_STATE}" == "/home" || "${CLEAN_STATE}" == *".."* ]]; then
    echo "[3/3] 拒绝执行危险清理：STATE_DIR=${STATE_DIR} 不安全，请手动删除。" >&2
    exit 1
  fi
  rm -rf "${CLEAN_STATE}"
  echo "[3/3] 已彻底删除状态与配置目录: ${CLEAN_STATE}"
else
  echo "[3/3] 已保留状态与授权目录: ${STATE_DIR}（如需一并清除请追加 --purge）"
fi

echo "卸载完成。"
