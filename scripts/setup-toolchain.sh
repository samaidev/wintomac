#!/bin/sh
# Install the cross-toolchain that `wintomac cross` needs, on Linux or macOS.
#
#	sh setup-toolchain.sh                              # download LLVM + expect an SDK tarball
#	sh setup-toolchain.sh --sdk-tar ./MacOSX-slim.tar.gz
#	sh setup-toolchain.sh --sdk /opt/MacOSX14.4.sdk --llvm-bin /opt/llvm/bin
#	sh setup-toolchain.sh --no-download                # only wire up what is already here
#
# What `wintomac cross` needs is exactly two things:
#   1. LLVM: clang + ld64.lld (Mach-O linker) + llvm-lipo (universal binaries)
#   2. A macOS SDK tree: headers + *.tbd stubs
#
# Neither ships with wintomac. This script fetches the LLVM release for your
# platform, unpacks an SDK tarball produced by `scripts/prepare-macos-sdk.sh`
# (that one has to be made on a Mac), verifies the four tools actually run, and
# writes an env file you can source.
#
# Everything lands under $PREFIX (default ~/.wintomac), so `rm -rf` undoes it.
set -eu

PREFIX="${WINTOMAC_HOME:-$HOME/.wintomac}"
LLVM_VERSION="${LLVM_VERSION:-19.1.7}"
LLVM_BIN=""
SDK=""
SDK_TAR=""
DOWNLOAD=1

while [ $# -gt 0 ]; do
	case "$1" in
	--prefix) PREFIX="$2"; shift 2 ;;
	--llvm-bin) LLVM_BIN="$2"; shift 2 ;;
	--sdk) SDK="$2"; shift 2 ;;
	--sdk-tar) SDK_TAR="$2"; shift 2 ;;
	--llvm-version) LLVM_VERSION="$2"; shift 2 ;;
	--no-download) DOWNLOAD=0; shift ;;
	-h|--help) sed -n '2,18p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
	*) echo "unknown argument: $1" >&2; exit 2 ;;
	esac
done

log() { printf '%s\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }
have() { command -v "$1" >/dev/null 2>&1; }

need_tools() { # dir -> prints missing names, returns 1 if anything is absent
	_miss=""
	for t in clang ld64.lld llvm-lipo; do
		if [ ! -x "$1/$t" ] && [ ! -x "$1/$t.exe" ]; then _miss="$_miss $t"; fi
	done
	[ -z "$_miss" ] || { printf '%s' "$_miss"; return 1; }
}

# ------------------------------------------------------------------ platform
OS=$(uname -s)
ARCH=$(uname -m)
case "$OS/$ARCH" in
Linux/x86_64)  LLVM_ASSET="LLVM-$LLVM_VERSION-Linux-X64.tar.xz" ;;
Linux/aarch64) LLVM_ASSET="clang+llvm-$LLVM_VERSION-aarch64-linux-gnu.tar.xz" ;;
Darwin/arm64)  LLVM_ASSET="LLVM-$LLVM_VERSION-macOS-ARM64.tar.xz" ;;
Darwin/x86_64) LLVM_ASSET="LLVM-$LLVM_VERSION-macOS-X64.tar.xz" ;;
*) die "no prebuilt LLVM for $OS/$ARCH; pass --llvm-bin <dir with clang, ld64.lld, llvm-lipo>" ;;
esac
log "host: $OS/$ARCH"

mkdir -p "$PREFIX"

# ----------------------------------------------------------------- LLVM
if [ -z "$LLVM_BIN" ]; then
	# Reuse a system LLVM if it already has the Mach-O backend.
	for c in /usr/lib/llvm-*/bin /usr/local/opt/llvm/bin /opt/homebrew/opt/llvm/bin /usr/local/bin; do
		[ -d "$c" ] || continue
		if need_tools "$c" >/dev/null 2>&1; then LLVM_BIN="$c"; log "llvm: reusing $c"; break; fi
	done
fi

if [ -z "$LLVM_BIN" ]; then
	[ "$DOWNLOAD" = 1 ] || die "--no-download given but no usable LLVM found (need clang + ld64.lld + llvm-lipo)"
	tarball="$PREFIX/$LLVM_ASSET"
	if [ ! -f "$tarball" ]; then
		url="https://github.com/llvm/llvm-project/releases/download/llvmorg-$LLVM_VERSION/$LLVM_ASSET"
		log "llvm: downloading $LLVM_ASSET (large, ~800MB-1.5GB)"
		have curl || die "curl is required to download LLVM"
		curl -fL --retry 3 --connect-timeout 20 -o "$tarball.part" "$url" || die "download failed: $url"
		mv "$tarball.part" "$tarball"
	fi
	log "llvm: unpacking"
	mkdir -p "$PREFIX/llvm"
	tar -xf "$tarball" -C "$PREFIX/llvm" || die "tar failed (need xz support; install xz-utils)"
	# The archive has a single top directory whose name varies by release.
	top=$(find "$PREFIX/llvm" -maxdepth 1 -mindepth 1 -type d | head -1)
	[ -n "$top" ] || die "unexpected LLVM archive layout"
	LLVM_BIN="$top/bin"
fi

miss=$(need_tools "$LLVM_BIN") || die "LLVM at $LLVM_BIN is missing:$miss
       install the full LLVM release (the 'lld' component provides ld64.lld)"
log "llvm: $LLVM_BIN"

# ------------------------------------------------------------------ SDK
if [ -z "$SDK" ] && [ -n "$SDK_TAR" ]; then
	[ -f "$SDK_TAR" ] || die "no such file: $SDK_TAR"
	log "sdk: unpacking $SDK_TAR"
	mkdir -p "$PREFIX/sdk"
	tar -xf "$SDK_TAR" -C "$PREFIX/sdk" || die "tar failed on $SDK_TAR"
	SDK=$(find "$PREFIX/sdk" -maxdepth 1 -mindepth 1 -type d | head -1)
	[ -n "$SDK" ] || die "SDK tarball did not contain a directory"
fi
[ -n "$SDK" ] || die "no SDK given. Build one on a Mac:
       sh scripts/prepare-macos-sdk.sh -o MacOSX-slim.tar.gz
     then copy it here and re-run with --sdk-tar ./MacOSX-slim.tar.gz"
SDK=$(cd "$SDK" && pwd -P)
[ -d "$SDK/usr/include" ] || die "$SDK has no usr/include -- not an SDK tree"

# ---------------------------------------------------------------- verify
log "verify:"
"$LLVM_BIN/clang" --version 2>/dev/null | head -1 | sed 's/^/  /'
"$LLVM_BIN/ld64.lld" --version 2>/dev/null | head -1 | sed 's/^/  /' || true
cat > "$PREFIX/_probe.m" <<'EOF'
#import <Cocoa/Cocoa.h>
int main(void) { @autoreleasepool { (void)[NSApplication sharedApplication]; } return 0; }
EOF
# --target pins the darwin triple. On a Mac the host default would work, but on
# Linux clang would otherwise compile for linux-gnu, whose ObjC runtime is the
# legacy one, and reject -fobjc-arc.
if "$LLVM_BIN/clang" --target=arm64-apple-macos11.0 -fsyntax-only -isysroot "$SDK" \
     -fobjc-arc -x objective-c "$PREFIX/_probe.m" 2>"$PREFIX/_probe.err"; then
	log "  Cocoa/AppKit headers: OK"
else
	log "  Cocoa/AppKit headers: FAILED"
	sed -n '1,10p' "$PREFIX/_probe.err" | sed 's/^/    /'
	die "the SDK tree at $SDK cannot compile <Cocoa/Cocoa.h>"
fi
rm -f "$PREFIX/_probe.m" "$PREFIX/_probe.err"

# ------------------------------------------------------------------ env
ENVFILE="$PREFIX/env.sh"
cat > "$ENVFILE" <<EOF
# generated by wintomac setup-toolchain.sh -- source this before 'wintomac cross'
export WINTOMAC_LLVM_BIN="$LLVM_BIN"
export WINTOMAC_SDK="$SDK"
export PATH="$LLVM_BIN:\$PATH"
EOF
log ""
log "wrote $ENVFILE"
log ""
log "use it now:      . $ENVFILE"
log "use it always:   echo '. $ENVFILE' >> ~/.profile"
log ""
log "then:"
log "  wintomac cross -repo ./myapp -out dist/app-arm64 -arch arm64 -framework Cocoa"
