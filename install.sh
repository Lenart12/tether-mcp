#!/bin/sh
# Install tether-host: curl -fsSL https://raw.githubusercontent.com/Lenart12/tether-mcp/main/install.sh | sh
# Env overrides (each skips its prompt): TETHER_HEADLESS=0|1, TETHER_VERSION=vX.Y.Z|latest,
# TETHER_METHOD=deb|rpm|tar, TETHER_YES=1 (no prompts, accept defaults).
set -eu

REPO=Lenart12/tether-mcp

die() { echo "error: $*" >&2; exit 1; }

# curl | sh consumes stdin, so prompts go through the terminal directly.
if [ "${TETHER_YES:-0}" != 1 ] && (exec </dev/tty) 2>/dev/null; then TTY=1; else TTY=0; fi

ask() {
	if [ "$TTY" = 1 ]; then
		printf '%s [%s]: ' "$1" "$2" >/dev/tty
		read -r reply </dev/tty || reply=
	fi
	echo "${reply:-$2}"
}

case $(uname -s) in
	Linux) os=linux ;;
	Darwin) os=darwin ;;
	*) die "unsupported OS $(uname -s); on Windows use the .msi from https://github.com/$REPO/releases" ;;
esac
case $(uname -m) in
	x86_64 | amd64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*) die "unsupported architecture $(uname -m)" ;;
esac
[ "$os" = darwin ] && [ "$arch" != arm64 ] && die "only Apple Silicon Macs are supported"

if [ "$os" = linux ] && [ -z "${DISPLAY:-}" ] && [ -z "${WAYLAND_DISPLAY:-}" ]; then variant=headless; else variant=desktop; fi
case ${TETHER_HEADLESS:-} in
	1) variant=headless ;;
	0) variant=desktop ;;
	*) case $(ask "Install desktop app or headless CLI? (desktop/headless)" "$variant") in
		h*) variant=headless ;;
		*) variant=desktop ;;
	esac ;;
esac

version=${TETHER_VERSION:-$(ask "Version" latest)}

method=tar
if [ "$os" = linux ]; then
	if command -v apt-get >/dev/null; then method=deb
	elif command -v dnf >/dev/null || command -v zypper >/dev/null || command -v yum >/dev/null; then method=rpm
	fi
	method=${TETHER_METHOD:-$(ask "Install method (deb/rpm/tar)" "$method")}
fi

prefix=tether-host
[ "$variant" = headless ] && prefix=tether-host-headless
case $os/$variant/$method in
	darwin/desktop/*) asset=Tether-darwin-arm64.zip ;;
	*/deb | */rpm) asset=$prefix-$os-$arch.$method ;;
	*/tar) asset=$prefix-$os-$arch.tar.gz ;;
	*) die "unknown install method '$method'" ;;
esac

if [ "$version" = latest ]; then base=https://github.com/$REPO/releases/latest/download
else base=https://github.com/$REPO/releases/download/$version; fi

echo "Installing $asset ($version)"
case $(ask "Proceed? (y/n)" y) in y* | Y*) ;; *) die "aborted" ;; esac

SUDO=
[ "$(id -u)" != 0 ] && SUDO=sudo

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cd "$tmp"

dl() {
	if command -v curl >/dev/null; then curl -fsSL -o "$2" "$1"
	elif command -v wget >/dev/null; then wget -qO "$2" "$1"
	else die "curl or wget is required"; fi
}
dl "$base/$asset" "$asset"
dl "$base/SHA256SUMS" SHA256SUMS

grep " $asset\$" SHA256SUMS >sum || die "$asset not listed in SHA256SUMS"
if command -v sha256sum >/dev/null; then sha256sum -c sum >/dev/null
else shasum -a 256 -c sum >/dev/null; fi || die "checksum mismatch for $asset"

case $asset in
	*.deb) $SUDO apt-get install -y "./$asset" ;;
	*.rpm)
		if command -v dnf >/dev/null; then $SUDO dnf install -y "./$asset"
		elif command -v zypper >/dev/null; then $SUDO zypper --non-interactive install --allow-unsigned-rpm "./$asset"
		else $SUDO yum install -y "./$asset"; fi ;;
	*.zip)
		apps=/Applications
		[ -w "$apps" ] || { apps=$HOME/Applications; mkdir -p "$apps"; }
		rm -rf "$apps/Tether.app"
		ditto -xk "$asset" "$apps"
		# Release builds are unsigned.
		xattr -dr com.apple.quarantine "$apps/Tether.app" 2>/dev/null || true
		echo "Installed $apps/Tether.app. Open Tether to pair this computer." ;;
	*.tar.gz)
		bin=/usr/local/bin
		[ -w "$bin" ] || { bin=$HOME/.local/bin; mkdir -p "$bin"; }
		tar -xzf "$asset" -C "$bin" tether-host
		case :$PATH: in *:"$bin":*) ;; *) echo "note: add $bin to your PATH" ;; esac
		if [ "$variant" = desktop ]; then "$bin/tether-host" --install-desktop; fi ;;
esac

[ "$asset" = Tether-darwin-arm64.zip ] || echo "Installed tether-host. Run 'tether-host' to pair this computer."
echo "Pairing guide: https://github.com/$REPO#pairing-a-computer"
