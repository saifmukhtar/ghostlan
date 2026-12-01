#!/usr/bin/env sh
set -eu

REPO="saifmukhtar/ghostlan"

OS="$(uname -s)"
if [ "$OS" != "Linux" ]; then
  echo "error: ghostlan only supports Linux (got $OS)" >&2
  exit 1
fi

ARCH="$(uname -m)"
case "$ARCH" in
  x86_64|amd64) ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
  *)
    echo "error: unsupported architecture: $ARCH" >&2
    exit 1
    ;;
esac

BIN_NAME="ghostlan-linux-${ARCH}"
BASE_URL="https://github.com/${REPO}/releases/latest/download"

TMP_DIR="$(mktemp -d)"
cleanup() {
  rm -rf "$TMP_DIR"
}
trap cleanup EXIT

echo "Downloading ${BIN_NAME}..."
curl -fsSL "${BASE_URL}/${BIN_NAME}" -o "${TMP_DIR}/ghostlan"
curl -fsSL "${BASE_URL}/checksums.txt" -o "${TMP_DIR}/checksums.txt"

if command -v sha256sum >/dev/null 2>&1; then
  EXPECTED="$(grep " ${BIN_NAME}\$" "${TMP_DIR}/checksums.txt" | awk '{print $1}')"
  if [ -n "$EXPECTED" ]; then
    ACTUAL="$(sha256sum "${TMP_DIR}/ghostlan" | awk '{print $1}')"
    if [ "$EXPECTED" != "$ACTUAL" ]; then
      echo "error: checksum mismatch for ${BIN_NAME}" >&2
      exit 1
    fi
  fi
fi

chmod +x "${TMP_DIR}/ghostlan"

echo "Running ghostlan setup --mcp (will prompt for sudo once)..."
if [ -r /dev/tty ]; then
  "${TMP_DIR}/ghostlan" setup --mcp </dev/tty
else
  "${TMP_DIR}/ghostlan" setup --mcp
fi

echo "Done! Run 'ghostlan --help' or 'ghostlan docs' to get started."
