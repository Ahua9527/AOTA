#!/bin/sh
set -eu

# AOTA one-shot installer for macOS and Linux.
# Auto-detects OS/architecture, verifies SHA-256, installs the aota CLI,
# installs the embedded Agent Skill (--target auto), and optionally logs in
# when AOTA_SERVER and AOTA_TOKEN are set in the environment.

REPO="${AOTA_REPO:-Ahua9527/AOTA}"
INSTALL_DIR="${AOTA_INSTALL_DIR:-$HOME/.local/bin}"
VERSION="${AOTA_VERSION:-latest}"
SKILL_TARGET="${AOTA_SKILL_TARGET:-auto}"

if [ "$VERSION" = "latest" ]; then
  BASE_URL="https://github.com/${REPO}/releases/latest/download"
else
  BASE_URL="https://github.com/${REPO}/releases/download/${VERSION}"
fi

detect_os() {
  case "$(uname -s)" in
    Darwin) echo "darwin" ;;
    Linux) echo "linux" ;;
    *)
      echo "Unsupported OS: $(uname -s). Use install.ps1 on Windows." >&2
      exit 1
      ;;
  esac
}

detect_arch() {
  case "$(uname -m)" in
    x86_64|amd64) echo "amd64" ;;
    arm64|aarch64) echo "arm64" ;;
    *)
      echo "Unsupported architecture: $(uname -m)" >&2
      exit 1
      ;;
  esac
}

fetch() {
  url="$1"
  out="$2"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$url" -o "$out"
  elif command -v wget >/dev/null 2>&1; then
    wget -qO "$out" "$url"
  else
    echo "Neither curl nor wget was found in PATH." >&2
    exit 1
  fi
}

sha256_file() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print $1}'
  else
    echo ""
  fi
}

OS="$(detect_os)"
ARCH="$(detect_arch)"
ARCHIVE="aota-${OS}-${ARCH}.tar.gz"

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT INT TERM

echo "Downloading ${ARCHIVE} (${VERSION})..."
fetch "${BASE_URL}/${ARCHIVE}" "${TMP_DIR}/${ARCHIVE}"

if fetch "${BASE_URL}/SHA256SUMS" "${TMP_DIR}/SHA256SUMS" 2>/dev/null; then
  EXPECTED="$(awk -v f="$ARCHIVE" '$2 == f || $2 == "*" f {print $1; exit}' "${TMP_DIR}/SHA256SUMS")"
  ACTUAL="$(sha256_file "${TMP_DIR}/${ARCHIVE}")"
  if [ -n "$EXPECTED" ] && [ -n "$ACTUAL" ] && [ "$EXPECTED" != "$ACTUAL" ]; then
    echo "SHA-256 verification failed for ${ARCHIVE}" >&2
    exit 1
  fi
fi

mkdir -p "$INSTALL_DIR"
tar -xzf "${TMP_DIR}/${ARCHIVE}" -C "$TMP_DIR" aota
mv "${TMP_DIR}/aota" "${INSTALL_DIR}/aota"
chmod +x "${INSTALL_DIR}/aota"

BIN="${INSTALL_DIR}/aota"
echo "Installed: $("${BIN}" version)"

if [ "${AOTA_SKIP_SKILL:-0}" != "1" ]; then
  "${BIN}" skill install --target "$SKILL_TARGET" --force
fi

if [ -n "${AOTA_SERVER:-}" ] && [ -n "${AOTA_TOKEN:-}" ]; then
  printf '%s' "$AOTA_TOKEN" | "${BIN}" auth login --server "$AOTA_SERVER" --token-stdin
  "${BIN}" doctor --json
fi

case ":${PATH}:" in
  *":${INSTALL_DIR}:"*) ;;
  *)
    echo "Note: ${INSTALL_DIR} is not in your PATH. Add: export PATH=\"${INSTALL_DIR}:\$PATH\""
    ;;
esac
