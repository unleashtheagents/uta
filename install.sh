#!/bin/sh
# uta installer -- downloads the latest release for your OS+arch from GitHub,
# verifies its sha256, and drops the binary in /usr/local/bin (or
# $HOME/.local/bin if /usr/local/bin isn't writable).
#
# Usage:
#   curl -fsSL https://unleashtheagents.ai/install.sh | sh
#   curl -fsSL https://unleashtheagents.ai/install.sh | UTA_VERSION=v0.2.0 sh
#   curl -fsSL https://unleashtheagents.ai/install.sh | UTA_INSTALL_DIR=$HOME/bin sh

set -eu

REPO="${UTA_REPO:-unleashtheagents/uta}"
VERSION="${UTA_VERSION:-latest}"
INSTALL_DIR="${UTA_INSTALL_DIR:-}"

err() { printf "error: %s\n" "$*" >&2; exit 1; }
note() { printf "%s\n" "$*"; }

need() {
  command -v "$1" >/dev/null 2>&1 || err "missing required tool: $1"
}
need curl
need tar
need uname

OS_RAW="$(uname -s)"
ARCH_RAW="$(uname -m)"
case "$OS_RAW" in
  Darwin) OS="darwin" ;;
  Linux)  OS="linux" ;;
  MINGW*|MSYS*|CYGWIN*) err "windows: please download the zip from https://github.com/${REPO}/releases" ;;
  *) err "unsupported OS: $OS_RAW" ;;
esac
case "$ARCH_RAW" in
  x86_64|amd64) ARCH="amd64" ;;
  arm64|aarch64) ARCH="arm64" ;;
  *) err "unsupported arch: $ARCH_RAW" ;;
esac

if [ "$VERSION" = "latest" ]; then
  note "resolving latest release of ${REPO}..."
  TAG="$(curl -fsSL "https://api.github.com/repos/${REPO}/releases/latest" 2>/dev/null | \
    awk -F\" '/"tag_name":/ {print $4; exit}' || true)"
  if [ -z "$TAG" ]; then
    TAG="$(curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/${REPO}/releases/latest" | \
      sed -n 's|.*/releases/tag/\([^/?#]*\).*|\1|p')"
  fi
  [ -n "$TAG" ] || err "could not resolve latest tag"
else
  TAG="$VERSION"
fi

VERSION_NO_V="${TAG#v}"
ASSET="uta_${VERSION_NO_V}_${OS}_${ARCH}.tar.gz"
URL="https://github.com/${REPO}/releases/download/${TAG}/${ASSET}"
CHECKSUM_URL="https://github.com/${REPO}/releases/download/${TAG}/checksums.txt"

# Choose install dir.
if [ -z "$INSTALL_DIR" ]; then
  if [ -w "/usr/local/bin" ] || [ "$(id -u)" = "0" ]; then
    INSTALL_DIR="/usr/local/bin"
  else
    INSTALL_DIR="${HOME}/.local/bin"
  fi
fi
mkdir -p "$INSTALL_DIR"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

note "downloading ${ASSET}..."
curl -fsSL -o "$TMP/$ASSET" "$URL" || err "download failed: $URL"
curl -fsSL -o "$TMP/checksums.txt" "$CHECKSUM_URL" || err "checksums download failed"

# Verify sha256.
EXPECTED="$(awk -v a="$ASSET" '$2 == a {print $1; exit}' "$TMP/checksums.txt")"
[ -n "$EXPECTED" ] || err "no checksum entry for $ASSET in checksums.txt"

if command -v shasum >/dev/null 2>&1; then
  GOT="$(shasum -a 256 "$TMP/$ASSET" | awk '{print $1}')"
elif command -v sha256sum >/dev/null 2>&1; then
  GOT="$(sha256sum "$TMP/$ASSET" | awk '{print $1}')"
else
  err "no sha256 tool available (need shasum or sha256sum)"
fi
[ "$GOT" = "$EXPECTED" ] || err "checksum mismatch for $ASSET (got $GOT, expected $EXPECTED)"

tar -xzf "$TMP/$ASSET" -C "$TMP"
if command -v install >/dev/null 2>&1; then
  install -m 0755 "$TMP/uta" "$INSTALL_DIR/uta"
else
  cp "$TMP/uta" "$INSTALL_DIR/uta"
  chmod 0755 "$INSTALL_DIR/uta"
fi

note ""
note "installed uta ${TAG} to ${INSTALL_DIR}/uta"
case ":$PATH:" in
  *":$INSTALL_DIR:"*) ;;
  *)
    note ""
    note "warning: $INSTALL_DIR is not on your PATH."
    note "add this to your shell profile:"
    note "  export PATH=\"$INSTALL_DIR:\$PATH\""
    ;;
esac

# PATH-shadowing check: if `uta` already resolves to a DIFFERENT
# executable (a conda/pip entry point from an old prototype, a stale
# symlink, ...), typing `uta` will not run what we just installed.
# This is the #1 "it doesn't work on my machine" failure mode, so be
# loud and specific.
RESOLVED="$(command -v uta 2>/dev/null || true)"
if [ -n "$RESOLVED" ] && [ "$RESOLVED" != "$INSTALL_DIR/uta" ]; then
  note ""
  note "WARNING: 'uta' on your PATH resolves to a different executable:"
  note "    $RESOLVED"
  note "  which shadows the binary just installed at:"
  note "    $INSTALL_DIR/uta"
  if dd if="$RESOLVED" bs=100 count=1 2>/dev/null | tr -cd '[:alnum:]_/. -' | grep -q "python"; then
    note "  The shadowing file is a Python entry point (likely an old 'uta'"
    note "  package installed with pip/conda). Remove it with:"
    note "    pip uninstall uta        # or: rm \"$RESOLVED\""
  else
    note "  Remove it, or put $INSTALL_DIR earlier in your PATH:"
    note "    export PATH=\"$INSTALL_DIR:\$PATH\""
  fi
  note "  Then verify with:  command -v uta && uta --version"
fi

note ""
note "try it now:"
note "  uta demo                      # instant offline walkthrough, no API key needed"
note "  uta serve --web --demo --open # interactive 10-view web cockpit"
note "  uta doctor                    # check installed CLIs & API keys"
note "  uta run -g \"...\"              # run against your own repo"
