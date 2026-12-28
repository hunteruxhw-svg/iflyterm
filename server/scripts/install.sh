#!/usr/bin/env bash
set -euo pipefail

# iFlyTerm macOS / Linux Installer
# Usage:
#   ./scripts/install.sh [--bin-dir ~/.local/bin] [--port 7681] [--bind 127.0.0.1] [--with-auth|--no-auth] [--no-hooks] [--no-service] [--pair]

BIN_DIR="${HOME}/.local/bin"
PORT="7681"
BIND_ADDR="127.0.0.1"
NO_AUTH="0"
INSTALL_HOOKS="1"
INSTALL_SERVICE="1"
RUN_PAIR="0"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --bin-dir)
      if [[ $# -lt 2 ]]; then echo "错误：--bin-dir 缺少参数" >&2; exit 1; fi
      BIN_DIR="$2"; shift 2 ;;
    --port|-p)
      if [[ $# -lt 2 ]]; then echo "错误：--port 缺少参数" >&2; exit 1; fi
      PORT="$2"; shift 2 ;;
    --bind|-b)
      if [[ $# -lt 2 ]]; then echo "错误：--bind 缺少参数" >&2; exit 1; fi
      BIND_ADDR="$2"; shift 2 ;;
    --with-auth)
      NO_AUTH="0"; shift ;;
    --no-auth)
      NO_AUTH="1"; shift ;;
    --no-hooks)
      INSTALL_HOOKS="0"; shift ;;
    --no-service)
      INSTALL_SERVICE="0"; shift ;;
    --pair)
      RUN_PAIR="1"; shift ;;
    -h|--help)
      echo "Usage: $0 [--bin-dir DIR] [--port 7681] [--bind 127.0.0.1|auto] [--with-auth|--no-auth] [--no-hooks] [--no-service] [--pair]"
      exit 0 ;;
    *)
      echo "Unknown option: $1" >&2
      exit 1 ;;
  esac
done

if ! [[ "${PORT}" =~ ^[0-9]+$ ]] || (( PORT < 1 || PORT > 65535 )); then
  echo "错误：--port 必须为 1..65535 之间的数字（当前值: ${PORT}）" >&2
  exit 1
fi
if [[ "${BIND_ADDR}" != "auto" && "${BIND_ADDR}" != "" ]] && ! [[ "${BIND_ADDR}" =~ ^[0-9A-Za-z:][0-9A-Za-z._:-]*$ ]]; then
  echo "错误：--bind 参数包含非法字符（当前值: ${BIND_ADDR}）" >&2
  exit 1
fi
if [[ -z "${BIN_DIR}" ]] || [[ "${BIN_DIR}" == *[$'"\047`$\r\n']* ]] || [[ "${BIN_DIR}" =~ [[:cntrl:]] ]]; then
  echo "错误：--bin-dir 包含不安全字符（禁止引号、反引号、\$ 或控制字符）" >&2
  exit 1
fi

xml_escape() {
  local s="$1"
  s="${s//&/&amp;}"
  s="${s//</&lt;}"
  s="${s//>/&gt;}"
  s="${s//\"/&quot;}"
  s="${s//\'/&apos;}"
  printf '%s' "$s"
}

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
BUNDLE_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
OS="$(uname -s)"
ARCH="$(uname -m)"

echo "=========================================="
echo "  iFlyTerm 安装向导 (${OS}/${ARCH})"
echo "=========================================="

SRC_BIN=""
if [[ -f "${BUNDLE_DIR}/iflyterm" ]]; then
  SRC_BIN="${BUNDLE_DIR}/iflyterm"
elif [[ -f "${SCRIPT_DIR}/iflyterm" ]]; then
  SRC_BIN="${SCRIPT_DIR}/iflyterm"
elif [[ -f "${BUNDLE_DIR}/tailterm" ]]; then
  SRC_BIN="${BUNDLE_DIR}/tailterm"
elif [[ -f "${SCRIPT_DIR}/tailterm" ]]; then
  SRC_BIN="${SCRIPT_DIR}/tailterm"
elif command -v iflyterm >/dev/null 2>&1; then
  SRC_BIN="$(command -v iflyterm)"
elif command -v tailterm >/dev/null 2>&1; then
  SRC_BIN="$(command -v tailterm)"
else
  echo "错误：未在 ${BUNDLE_DIR} 找到 iflyterm 可执行文件。" >&2
  exit 1
fi

mkdir -p "${BIN_DIR}"
BIN_DIR="$(cd "${BIN_DIR}" && pwd)"
TARGET_BIN="${BIN_DIR}/iflyterm"
SRC_REAL="$(cd "$(dirname "${SRC_BIN}")" && pwd)/$(basename "${SRC_BIN}")"
if [[ "${SRC_REAL}" != "${TARGET_BIN}" ]]; then
  cp "${SRC_BIN}" "${TARGET_BIN}.tmp.$$"
  chmod 755 "${TARGET_BIN}.tmp.$$"
  mv -f "${TARGET_BIN}.tmp.$$" "${TARGET_BIN}"
else
  chmod 755 "${TARGET_BIN}"
fi
# Keep legacy `tailterm` symlink if missing, already a symlink, or an older iFlyTerm/TailTerm binary.
LEGACY_BIN="${BIN_DIR}/tailterm"
if [[ ! -e "${LEGACY_BIN}" || -L "${LEGACY_BIN}" ]]; then
  ln -sfn "${TARGET_BIN}" "${LEGACY_BIN}"
elif [[ -f "${LEGACY_BIN}" && -x "${LEGACY_BIN}" ]]; then
  if "${LEGACY_BIN}" --help 2>&1 | grep -qiE 'iFlyTerm|TailTerm|wt-mirror'; then
    ln -sfn "${TARGET_BIN}" "${LEGACY_BIN}"
    echo "      已将旧版 ${LEGACY_BIN} 迁移为指向 ${TARGET_BIN} 的软链接"
  fi
fi
echo "[1/4] 已安装可执行文件: ${TARGET_BIN}"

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
mkdir -p "${STATE_DIR}"
chmod 700 "${STATE_DIR}"

# PATH check & $SHELL-aware idempotent PATH injection (tagged # iFlyTerm PATH for clean uninstall)
case ":${PATH}:" in
  *":${BIN_DIR}:"*) ;;
  *)
    SHELL_NAME="$(basename "${SHELL:-}")"
    RC_FILE=""
    case "${SHELL_NAME}" in
      zsh)
        RC_FILE="${HOME}/.zshrc"
        ;;
      bash)
        if [[ "${OS}" == "Darwin" && ! -f "${HOME}/.bashrc" ]]; then
          RC_FILE="${HOME}/.bash_profile"
        else
          RC_FILE="${HOME}/.bashrc"
        fi
        ;;
    esac
    if [[ -n "${RC_FILE}" ]]; then
      DESIRED_PATH_LINE="export PATH=\"${BIN_DIR}:\$PATH\" # iFlyTerm PATH"
      if grep -Fq '# iFlyTerm PATH' "${RC_FILE}" 2>/dev/null; then
        if ! grep -Fqx "${DESIRED_PATH_LINE}" "${RC_FILE}" 2>/dev/null; then
          tmp_rc="${RC_FILE}.iflyterm.tmp.$$"
          (grep -Fv '# iFlyTerm PATH' "${RC_FILE}" || true) > "${tmp_rc}"
          printf '%s\n' "${DESIRED_PATH_LINE}" >> "${tmp_rc}"
          cat "${tmp_rc}" > "${RC_FILE}" && rm -f "${tmp_rc}"
          echo "      已更新 ${RC_FILE} 中的 iFlyTerm PATH 为 ${BIN_DIR}"
        fi
      else
        printf '\n%s\n' "${DESIRED_PATH_LINE}" >> "${RC_FILE}"
        echo "      已自动将 ${BIN_DIR} 写入 ${RC_FILE}（新开终端生效）"
      fi
    else
      echo "[提示] ${BIN_DIR} 尚未在当前 PATH 中，建议加入您的 shell 配置："
      echo "       export PATH=\"${BIN_DIR}:\$PATH\""
    fi
    export PATH="${BIN_DIR}:${PATH}"
    ;;
esac

# Optional hook installation (passing configured --port)
if [[ "${INSTALL_HOOKS}" == "1" ]]; then
  echo "[2/4] 配置 AI CLI 会话感知 Hook (port=${PORT})..."
  "${TARGET_BIN}" hook install --port "${PORT}" || echo "[警告] Hook 安装跳过或部分失败，可稍后手动运行: ${TARGET_BIN} hook install --port ${PORT}"
else
  echo "[2/4] 跳过 Hook 安装 (--no-hooks)"
fi

if [[ "${INSTALL_SERVICE}" == "1" ]]; then
  if [[ "${OS}" == "Darwin" ]]; then
    echo "[3/4] 注册 macOS LaunchAgent 后台服务..."
    PLIST_DIR="${HOME}/Library/LaunchAgents"
    PLIST_PATH="${PLIST_DIR}/io.qzz.ifly.term.plist"
    mkdir -p "${PLIST_DIR}"
    UID_NUM="$(id -u)"

    XML_BIN="$(xml_escape "${TARGET_BIN}")"
    XML_BIN_DIR="$(xml_escape "${BIN_DIR}")"
    XML_LOG="$(xml_escape "${STATE_DIR}/web-daemon.log")"
    EXTRA_ARGS_XML=""
    if [[ -n "${BIND_ADDR}" && "${BIND_ADDR}" != "auto" ]]; then
      XML_BIND="$(xml_escape "${BIND_ADDR}")"
      EXTRA_ARGS_XML="${EXTRA_ARGS_XML}
    <string>--bind</string>
    <string>${XML_BIND}</string>"
    fi
    if [[ "${NO_AUTH}" == "1" ]]; then
      EXTRA_ARGS_XML="${EXTRA_ARGS_XML}
    <string>--no-auth</string>"
    fi

    cat > "${PLIST_PATH}" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>io.qzz.ifly.term</string>
  <key>ProgramArguments</key>
  <array>
    <string>${XML_BIN}</string>
    <string>web</string>
    <string>--port</string>
    <string>${PORT}</string>${EXTRA_ARGS_XML}
  </array>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>AbandonProcessGroup</key>
  <true/>
  <key>ProcessType</key>
  <string>Interactive</string>
  <key>EnvironmentVariables</key>
  <dict>
    <key>PATH</key>
    <string>${XML_BIN_DIR}:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>
    <key>LANG</key>
    <string>en_US.UTF-8</string>
  </dict>
  <key>StandardOutPath</key>
  <string>${XML_LOG}</string>
  <key>StandardErrorPath</key>
  <string>${XML_LOG}</string>
</dict>
</plist>
EOF
    launchctl bootout "gui/${UID_NUM}/io.qzz.ifly.term" 2>/dev/null || true
    launchctl bootstrap "gui/${UID_NUM}" "${PLIST_PATH}"
    launchctl kickstart -k "gui/${UID_NUM}/io.qzz.ifly.term" 2>/dev/null || true
    echo "      已启动 LaunchAgent: ${PLIST_PATH}"

  elif [[ "${OS}" == "Linux" ]]; then
    if command -v systemctl >/dev/null 2>&1 && systemctl --user show-environment >/dev/null 2>&1; then
      echo "[3/4] 注册 Linux systemd --user 后台服务..."
      UNIT_DIR="${XDG_CONFIG_HOME:-${HOME}/.config}/systemd/user"
      UNIT_PATH="${UNIT_DIR}/iflyterm.service"
      mkdir -p "${UNIT_DIR}"

      SD_BIN="${TARGET_BIN//\\/\\\\}"
      SD_BIN="${SD_BIN//\"/\\\"}"
      SD_BIN="${SD_BIN//%/%%}"
      SD_BIN_DIR="${BIN_DIR//\\/\\\\}"
      SD_BIN_DIR="${SD_BIN_DIR//\"/\\\"}"
      SD_BIN_DIR="${SD_BIN_DIR//%/%%}"
      EXEC_LINE="\"${SD_BIN}\" web --port ${PORT}"
      if [[ -n "${BIND_ADDR}" && "${BIND_ADDR}" != "auto" ]]; then
        EXEC_LINE="${EXEC_LINE} --bind ${BIND_ADDR}"
      fi
      if [[ "${NO_AUTH}" == "1" ]]; then
        EXEC_LINE="${EXEC_LINE} --no-auth"
      fi

      cat > "${UNIT_PATH}" <<EOF
[Unit]
Description=iFlyTerm Remote Terminal & AI Chat Daemon
After=network-online.target

[Service]
Type=simple
ExecStart=${EXEC_LINE}
Restart=on-failure
RestartSec=3
KillMode=process
Environment="PATH=${SD_BIN_DIR}:/usr/local/bin:/usr/bin:/bin"
Environment="LANG=C.UTF-8"

[Install]
WantedBy=default.target
EOF
      systemctl --user daemon-reload
      systemctl --user enable iflyterm.service
      systemctl --user restart iflyterm.service
      CUR_USER="${USER:-$(id -un)}"
      if command -v loginctl >/dev/null 2>&1; then
        loginctl enable-linger "${CUR_USER}" 2>/dev/null || \
          echo "      [提示] 未开启 linger（无权或未配置）。如需 SSH 注销后仍保持在线，可由管理员执行: sudo loginctl enable-linger ${CUR_USER}"
      fi
      echo "      已启动/重启 systemd 用户服务: ${UNIT_PATH}"
    else
      echo "[3/4] 未检测到活跃的 systemd --user，改用内建后台守护模式启动..."
      "${TARGET_BIN}" web-daemon stop 2>/dev/null || true
      DAEMON_ARGS=("web-daemon" "start" "--port" "${PORT}")
      if [[ -n "${BIND_ADDR}" && "${BIND_ADDR}" != "auto" ]]; then
        DAEMON_ARGS+=("--bind" "${BIND_ADDR}")
      fi
      if [[ "${NO_AUTH}" == "1" ]]; then
        DAEMON_ARGS+=("--no-auth")
      fi
      "${TARGET_BIN}" "${DAEMON_ARGS[@]}"
    fi
  else
    echo "[3/4] 未知系统 ${OS}，尝试内建后台守护模式启动..."
    "${TARGET_BIN}" web-daemon stop 2>/dev/null || true
    DAEMON_ARGS=("web-daemon" "start" "--port" "${PORT}")
    if [[ -n "${BIND_ADDR}" && "${BIND_ADDR}" != "auto" ]]; then
      DAEMON_ARGS+=("--bind" "${BIND_ADDR}")
    fi
    if [[ "${NO_AUTH}" == "1" ]]; then
      DAEMON_ARGS+=("--no-auth")
    fi
    "${TARGET_BIN}" "${DAEMON_ARGS[@]}"
  fi
  # Wait up to 5s for local admin interface to become reachable before exiting or pairing.
  READY="0"
  for _ in $(seq 1 20); do
    st="$("${TARGET_BIN}" relay status --json 2>/dev/null || true)"
    if [[ -n "${st}" && "${st}" != *"web daemon not running"* ]]; then
      READY="1"
      break
    fi
    sleep 0.25
  done
  if [[ "${READY}" == "1" ]]; then
    echo "      后台守护管理面已就绪"
  else
    echo "      [警告] 等待后台守护就绪超时（5s），如配对失败可稍后重试 ${TARGET_BIN} pair --relay --wait"
  fi
else
  echo "[3/4] 跳过后台服务注册 (--no-service)"
fi

echo "[4/4] 安装完成！"
echo
if [[ "${RUN_PAIR}" == "1" ]]; then
  echo "正在启动官方公网加密中转配对向导..."
  exec "${TARGET_BIN}" pair --relay --wait
fi
echo "下一步（手机配对，开箱即用）："
echo "  1) 官方公网加密中转（推荐，跨网即用，首次按提示点 Star 或输入邀请码）："
echo "     ${TARGET_BIN} pair --relay --wait"
echo "  2) 局域网 / 自建中转："
echo "     ${TARGET_BIN} pair --relay --relay-url wss://<your-relay>/v1 --relay-token-file <token-file> --wait"
echo "     本地服务已监听 http://127.0.0.1:${PORT}/"
echo
echo "常用管理命令："
echo "  ${TARGET_BIN} relay login / hosts / unbind / transfer  # 官方中转通行证与主机名额管理"
echo "  ${TARGET_BIN} devices list / devices revoke <id>       # 查看或吊销已授权手机"
echo "  ${TARGET_BIN} upgrade --check / upgrade                # 检查或升级服务端"
echo
echo "日常在终端中启动可镜像的会话："
echo "  ${TARGET_BIN} run                  # 启动并镜像当前终端"
echo "  ${TARGET_BIN} run --headless       # 后台无头终端，手机可直接接管"
echo "  ${TARGET_BIN} attach               # 随时从本机/SSH 接管手机打开的会话"
echo "=========================================="
