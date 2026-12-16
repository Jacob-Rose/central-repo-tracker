#!/bin/sh
# Install the latest rt (repo-tracker agent) for this user. Linux and macOS.
#   curl -fsSL https://raw.githubusercontent.com/Jacob-Rose/central-repo-tracker/main/install.sh | sh
# Installs to ~/.local/bin (override with RT_INSTALL_DIR). No sudo: the
# directory stays writable so `rt update` and the daemon can update rt.
set -eu
REPO="${RT_UPDATE_REPO:-Jacob-Rose/central-repo-tracker}"
DIR="${RT_INSTALL_DIR:-$HOME/.local/bin}"

os=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$os" in linux|darwin) ;; *) echo "unsupported OS: $os (on Windows use install.ps1)" >&2; exit 1 ;; esac
arch=$(uname -m)
case "$arch" in x86_64|amd64) arch=amd64 ;; aarch64|arm64) arch=arm64 ;; *) echo "unsupported CPU: $arch" >&2; exit 1 ;; esac

asset="rt_${os}_${arch}.tar.gz"
base="${RT_DOWNLOAD_BASE:-https://github.com/$REPO/releases/latest/download}"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

echo "Downloading ${asset}..."
curl -fsSL -o "$tmp/$asset" "$base/$asset"
curl -fsSL -o "$tmp/checksums.txt" "$base/checksums.txt"

want=$(awk -v f="$asset" '$2 == f {print $1}' "$tmp/checksums.txt")
if command -v sha256sum >/dev/null 2>&1; then got=$(sha256sum "$tmp/$asset" | awk '{print $1}')
else got=$(shasum -a 256 "$tmp/$asset" | awk '{print $1}'); fi
if [ -z "$want" ] || [ "$want" != "$got" ]; then
  echo "checksum mismatch for $asset; not installing" >&2
  exit 1
fi

tar -xzf "$tmp/$asset" -C "$tmp" rt
mkdir -p "$DIR"
mv -f "$tmp/rt" "$DIR/rt.new" && chmod 755 "$DIR/rt.new" && mv -f "$DIR/rt.new" "$DIR/rt"
echo "Installed $("$DIR/rt" version | head -1) to $DIR/rt"

case ":$PATH:" in
  *":$DIR:"*) ;;
  *) echo "Add $DIR to your PATH, e.g.: echo 'export PATH=\"$DIR:\$PATH\"' >> ~/.profile" ;;
esac
echo "Next: rt enroll <server-url> <code>; cd <repos folder>; rt add; rt service install"
