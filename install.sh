#!/bin/sh
set -eu

fail() { echo "Error: $1" >&2; exit 1; }

REPO="ysya/runscaler"
BINARY="runner"
SCOPE="auto"
while [ "$#" -gt 0 ]; do
    case "$1" in
        --user) SCOPE="user" ;;
        --scope)
            [ "$#" -ge 2 ] || fail "--scope requires auto, system, or user"
            shift
            SCOPE="$1"
            ;;
        --scope=*) SCOPE="${1#--scope=}" ;;
        --help|-h)
            echo "Usage: sh install.sh [--scope auto|system|user] [--user]"
            echo "Downloads a binary only. Linux defaults to system; macOS defaults to user."
            exit 0
            ;;
        *) fail "Unknown option: $1" ;;
    esac
    shift
done

# Detect OS
case "$(uname -s)" in
    Linux*)  OS="linux" ;;
    Darwin*) OS="darwin" ;;
    *)       fail "Unsupported OS: $(uname -s). Use 'go install github.com/${REPO}/cmd/runner@latest' instead." ;;
esac

if [ "$SCOPE" = "auto" ]; then
    if [ "$OS" = "linux" ]; then SCOPE="system"; else SCOPE="user"; fi
fi
case "$SCOPE" in
    system)
        [ "$OS" = "linux" ] || fail "macOS supports user installation only"
        [ "$(id -u)" -eq 0 ] || fail "Linux system installation requires root. Run this script with sudo, or pass --user for a rootless user installation."
        DEFAULT_INSTALL_DIR="/usr/local/bin"
        ;;
    user)
        [ "$(id -u)" -ne 0 ] || fail "Run a user installation as the actual user without sudo"
        DEFAULT_INSTALL_DIR="${HOME}/.local/bin"
        ;;
    *) fail "Invalid scope: $SCOPE" ;;
esac
INSTALL_DIR="${INSTALL_DIR:-${DEFAULT_INSTALL_DIR}}"
case "$INSTALL_DIR" in /*) ;; *) fail "INSTALL_DIR must be absolute" ;; esac

# Detect architecture
case "$(uname -m)" in
    x86_64|amd64)  ARCH="amd64" ;;
    aarch64|arm64) ARCH="arm64" ;;
    *)             fail "Unsupported architecture: $(uname -m)" ;;
esac

# Pick download tool
if command -v curl >/dev/null 2>&1; then
    fetch() { curl -fsSL "$1"; }
    download() { curl -fsSL -o "$1" "$2"; }
elif command -v wget >/dev/null 2>&1; then
    fetch() { wget -qO- "$1"; }
    download() { wget -qO "$1" "$2"; }
else
    fail "curl or wget is required"
fi

# Resolve version
if [ -z "${RUNNER_VERSION:-}" ]; then
    RUNNER_VERSION=$(fetch "https://api.github.com/repos/${REPO}/releases/latest" \
        | grep '"tag_name"' | head -1 | sed 's/.*"tag_name": *"//;s/".*//')
    [ -n "$RUNNER_VERSION" ] || fail "Could not determine latest version"
fi

ARCHIVE="${BINARY}-${OS}-${ARCH}.tar.gz"
BASE_URL="https://github.com/${REPO}/releases/download/${RUNNER_VERSION}"

RUNNER_INSTALL_TEMP=$(mktemp -d)
trap 'rm -rf "$RUNNER_INSTALL_TEMP"' EXIT

echo "Downloading ${BINARY} ${RUNNER_VERSION} (${OS}/${ARCH})..."
download "${RUNNER_INSTALL_TEMP}/${ARCHIVE}" "${BASE_URL}/${ARCHIVE}"
download "${RUNNER_INSTALL_TEMP}/checksums.txt" "${BASE_URL}/checksums.txt"

# Verify checksum
cd "$RUNNER_INSTALL_TEMP"
# Match the file name exactly: a pattern match would also accept the checksum
# of any other file whose name contains the archive name.
EXPECTED=$(awk -v name="${ARCHIVE}" '$2 == name { print $1 }' checksums.txt)
[ -n "$EXPECTED" ] || fail "Checksum not found for ${ARCHIVE}"

if command -v sha256sum >/dev/null 2>&1; then
    ACTUAL=$(sha256sum "${ARCHIVE}" | awk '{print $1}')
elif command -v shasum >/dev/null 2>&1; then
    ACTUAL=$(shasum -a 256 "${ARCHIVE}" | awk '{print $1}')
else
    fail "sha256sum or shasum is required for checksum verification"
fi

[ "$EXPECTED" = "$ACTUAL" ] || fail "Checksum mismatch: expected ${EXPECTED}, got ${ACTUAL}"

# Extract and install
tar xzf "${ARCHIVE}"
install -d "${INSTALL_DIR}"
install "${BINARY}" "${INSTALL_DIR}/${BINARY}"

echo "Installed ${BINARY} ${RUNNER_VERSION} to ${INSTALL_DIR}/${BINARY}"
echo "Binary download complete. No account or service was created."
if [ "$SCOPE" = "system" ]; then
    echo "Next: Build config.toml at https://runscaler.ysya.dev/configure/"
    echo "Save it to /etc/runner/config.toml, add credentials locally, and set mode 0600."
    echo "Then: sudo ${INSTALL_DIR}/${BINARY} service install --scope system --config-path /etc/runner/config.toml"
else
    echo "Next: Build config.toml at https://runscaler.ysya.dev/configure/"
    echo "Save it to ~/.config/runner/config.toml, add credentials locally, and set mode 0600."
    echo "Then: ${INSTALL_DIR}/${BINARY} validate && ${INSTALL_DIR}/${BINARY} service install --scope user"
fi

# Warn if INSTALL_DIR is not in PATH
case ":${PATH}:" in
    *":${INSTALL_DIR}:"*) ;;
    *)
        echo ""
        echo "NOTE: ${INSTALL_DIR} is not in your PATH. Add this to your shell profile:"
        echo "  export PATH=\"${INSTALL_DIR}:\${PATH}\""
        ;;
esac
