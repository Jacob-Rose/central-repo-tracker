#!/bin/sh
# Install the latest Stray agent for this user. Linux and macOS.
#   curl -fsSL https://raw.githubusercontent.com/Jacob-Rose/stray/main/install.sh | sh
# Installs to ~/.local/bin (override with STRAY_INSTALL_DIR). No sudo: the
# directory stays writable so `stray update` and the daemon can update it.
# An older install, where the program is called rt, is renamed.
set -eu
REPO="${STRAY_UPDATE_REPO:-${RT_UPDATE_REPO:-Jacob-Rose/stray}}"
DIR="${STRAY_INSTALL_DIR:-${RT_INSTALL_DIR:-$HOME/.local/bin}}"

# For one user, so sudo would install to (or leave root's files in) the wrong
# home. It's fine for a shared folder named on purpose.
if [ "$(id -u)" = 0 ] && [ "${SUDO_USER:-root}" != root ] && [ -z "${STRAY_INSTALL_DIR:-${RT_INSTALL_DIR:-}}" ]; then
  echo "Stray installs for one user and needs no root: run this again without sudo" >&2
  exit 1
fi
if ! mkdir -p "$DIR" 2>/dev/null || [ ! -w "$DIR" ]; then
  echo "can't write to $DIR: set STRAY_INSTALL_DIR to a folder of yours, or fix its owner" >&2
  exit 1
fi

os=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$os" in linux|darwin) ;; *) echo "unsupported OS: $os (on Windows use install.ps1)" >&2; exit 1 ;; esac
arch=$(uname -m)
case "$arch" in x86_64|amd64) arch=amd64 ;; aarch64|arm64) arch=arm64 ;; *) echo "unsupported CPU: $arch" >&2; exit 1 ;; esac

base="${STRAY_DOWNLOAD_BASE:-https://github.com/$REPO/releases/latest/download}"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

curl -fsSL -o "$tmp/checksums.txt" "$base/checksums.txt"
for prog in stray rt; do # releases have called the program either
  asset="${prog}_${os}_${arch}.tar.gz"
  want=$(awk -v f="$asset" '$2 == f {print $1}' "$tmp/checksums.txt")
  [ -z "$want" ] || break
done
[ -n "$want" ] || { echo "the release has no build for $os/$arch" >&2; exit 1; }
echo "Downloading ${asset}..."
curl -fsSL -o "$tmp/$asset" "$base/$asset"

if command -v sha256sum >/dev/null 2>&1; then got=$(sha256sum "$tmp/$asset" | awk '{print $1}')
else got=$(shasum -a 256 "$tmp/$asset" | awk '{print $1}'); fi
if [ "$want" != "$got" ]; then
  echo "checksum mismatch for $asset; not installing" >&2
  exit 1
fi

tar -xzf "$tmp/$asset" -C "$tmp" $prog
cmd=stray
[ ! -f "$DIR/rt" ] || cmd=rt
if [ $cmd = stray ] && [ -e "$DIR/stray" ] && ! "$DIR/stray" version 2>/dev/null | grep -q '^stray '; then
  echo "$DIR/stray is another program; not installing over it (set STRAY_INSTALL_DIR to another folder)" >&2
  exit 1
fi
mv -f "$tmp/$prog" "$DIR/$cmd.new" && chmod 755 "$DIR/$cmd.new" && mv -f "$DIR/$cmd.new" "$DIR/$cmd"
# Moves an install from before the name stray over: program, service, git hooks
# and saved data. Otherwise it does nothing.
if "$DIR/$cmd" finish-rename; then cmd=stray; else echo "Some of it still has its old name; stray update tries again." >&2; fi
echo "Installed $("$DIR/$cmd" version | head -1) to $DIR/$cmd"

# Offer (never force) to put $DIR on PATH in the user's shell startup file.
# Reads the answer from the terminal, since stdin is this script under curl | sh.
case "$DIR" in "$HOME"/*) shown="\$HOME/${DIR#"$HOME"/}" ;; *) shown=$DIR ;; esac
case "$(basename "${SHELL:-sh}")" in
  zsh)  rc="$HOME/.zshrc";  line="export PATH=\"$shown:\$PATH\"" ;;
  bash) if [ "$os" = darwin ]; then rc="$HOME/.bash_profile"; else rc="$HOME/.bashrc"; fi
        line="export PATH=\"$shown:\$PATH\"" ;;
  fish) rc="$HOME/.config/fish/config.fish"; line="fish_add_path \"$shown\"" ;;
  *)    rc="$HOME/.profile"; line="export PATH=\"$shown:\$PATH\"" ;;
esac
on_path=0
case ":$PATH:" in *":$DIR:"*) on_path=1 ;; esac
if [ "$on_path" = 0 ]; then
  if [ -f "$rc" ] && grep -qF "$line" "$rc"; then
    echo "$DIR is set up in $rc; open a new terminal to use $cmd."
  else
    echo
    echo "$DIR is not on your PATH. To fix it, this line goes in $rc:"
    echo "  $line"
    answer=""
    if (: </dev/tty >/dev/tty) 2>/dev/null; then
      printf "Add it now? [y/N] " >/dev/tty
      read -r answer </dev/tty || answer=""
    fi
    case "$answer" in
      y|Y|yes|YES)
        mkdir -p "$(dirname "$rc")"
        printf '\n# stray\n%s\n' "$line" >>"$rc"
        echo "Added to $rc. Open a new terminal (or: source $rc) to use $cmd." ;;
      *)
        echo "Not changed. Add it yourself with:"
        echo "  echo '$line' >> $rc" ;;
    esac
  fi
  echo
fi
echo "Next: $cmd enroll <server-url> <code>; cd <repos folder>; $cmd add; $cmd service install"
