#!/bin/sh
# Extract a slim macOS SDK from Xcode / Command Line Tools into a portable tarball.
#
#	sh prepare-macos-sdk.sh                     # auto-detect, slim, -> ./MacOSX-slim.tar.gz
#	sh prepare-macos-sdk.sh -o ~/sdk.tar.gz     # explicit output
#	sh prepare-macos-sdk.sh --full              # keep everything (1.9 GB, no pruning)
#	sh prepare-macos-sdk.sh --keep-symlinks     # smaller tarball; needs admin to unpack on Windows
#	sh prepare-macos-sdk.sh --sdk /path/MacOSX14.4.sdk
#
# Run this ON A MAC, once. The tarball it produces is what `setup-toolchain.ps1`
# (Windows) / `setup-toolchain.sh` (Linux) unpack on the machine that actually
# builds. This is the only step in the whole pipeline that needs a Mac, and it
# needs nothing but an Xcode or Command Line Tools install you already have.
#
# Why prune at all: a stock SDK is ~1.9 GB, but the parts a cross-compiler uses
# are headers (*.h), module maps and *.tbd stubs. Everything else -- binaries,
# Resources, man pages, locale data -- is dead weight when linking for a target
# you will never run locally. Slimming drops it to ~500 MB (~150 MB compressed).
set -eu

OUT="./MacOSX-slim.tar.gz"
SDK=""
FULL=0
DEREF=1

while [ $# -gt 0 ]; do
	case "$1" in
	-o) OUT="$2"; shift 2 ;;
	-o*) OUT="${1#-o}"; shift ;;
	--out) OUT="$2"; shift 2 ;;
	--sdk) SDK="$2"; shift 2 ;;
	--full) FULL=1; shift ;;
	--keep-symlinks) DEREF=0; shift ;;
	-h|--help) sed -n '2,20p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
	*) echo "unknown argument: $1" >&2; exit 2 ;;
	esac
done

log() { printf '%s\n' "$*" >&2; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

# ---------------------------------------------------------------- locate SDK
if [ -z "$SDK" ]; then
	# Command Line Tools first: it is the smaller, more common install.
	for d in /Library/Developer/CommandLineTools/SDKs \
	         "$(xcode-select -p 2>/dev/null || true)/Platforms/MacOSX.platform/Developer/SDKs" \
	         /Applications/Xcode.app/Contents/Developer/Platforms/MacOSX.platform/Developer/SDKs; do
		[ -d "$d" ] || continue
		# Prefer a versioned MacOSX<ver>.sdk over the MacOSX.sdk -> version symlink
		# so the tarball name records which SDK it actually is.
		cand=$(ls -1d "$d"/MacOSX*.sdk 2>/dev/null | grep -v '/MacOSX\.sdk$' | sort -V | tail -1)
		[ -n "$cand" ] || cand=$(ls -1d "$d"/MacOSX*.sdk 2>/dev/null | head -1)
		[ -n "$cand" ] && [ -d "$cand" ] && { SDK="$cand"; break; }
	done
fi
[ -n "$SDK" ] || die "no macOS SDK found. Install Xcode or 'xcode-select --install',
       or pass --sdk /path/to/MacOSX<ver>.sdk"
# Resolve the MacOSX.sdk -> MacOSX14.4.sdk symlink so the name is meaningful.
SDK_REAL=$(cd "$SDK" && pwd -P)
[ -f "$SDK_REAL/SDKSettings.json" ] || [ -f "$SDK_REAL/SDKSettings.plist" ] \
	|| die "$SDK does not look like an SDK (no SDKSettings.json)"

VER=$(basename "$SDK_REAL" .sdk)
log "SDK:  $SDK_REAL"
log "size: $(du -sm "$SDK_REAL" | cut -f1) MB"

# --------------------------------------------------------------------- prune
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
STAGE="$WORK/$VER.sdk"
mkdir -p "$STAGE"

if [ "$FULL" = 1 ]; then
	log "mode: full copy (no pruning)"
	# -L dereferences so the tarball has no symlinks: unpacking on Windows then
	# needs no privilege at all.
	if [ "$DEREF" = 1 ]; then cp -RL "$SDK_REAL/." "$STAGE/"; else cp -R "$SDK_REAL/." "$STAGE/"; fi
else
	log "mode: slim (headers + .tbd + module maps)"
	command -v rsync >/dev/null 2>&1 || die "rsync is required for slimming (macOS ships it)"
	# -L: dereference symlinks. Framework trees carry Headers -> Versions/Current/Headers;
	#     dereferencing turns every path into a real directory, so the result unpacks
	#     identically on Windows, Linux and macOS with no symlink privilege.
	RS="-a"
	[ "$DEREF" = 1 ] && RS="-aL"
	rsync $RS --prune-empty-dirs \
		--include='*/' \
		--include='*.h' \
		--include='*.hpp' \
		--include='*.modulemap' \
		--include='*.tbd' \
		--include='SDKSettings.json' \
		--include='SDKSettings.plist' \
		--include='Entitlements.plist' \
		--exclude='*' \
		"$SDK_REAL/" "$STAGE/" || die "rsync failed"

	# Dereferencing duplicates every framework: the top level plus Versions/A plus
	# Versions/Current all become real directory trees holding the same headers.
	# Collapse that back down, but DO NOT delete Versions/ outright.
	#
	# Why: a .tbd records the resolved install-name of the library it stands for,
	# and Foundation.tbd re-exports
	#   /System/Library/Frameworks/CoreFoundation.framework/Versions/A/CoreFoundation
	# ld64.lld looks that path up *inside the sysroot*.  With Versions/ gone the
	# re-export cannot be located, lld drops the whole Foundation stub, and every
	# client dies with `undefined symbol: OBJC_CLASS_$_NSSet` /
	# `__CFConstantStringClassReference`.  Compiling still works (headers are at the
	# top level), so the damage only shows up at link time.
	#
	# So: keep one copy of every *.tbd under Versions/ (the link-time identity),
	# and drop the duplicated Headers/Modules/Resources copies.
	find "$STAGE/System/Library/Frameworks" -maxdepth 1 -type d -name '*.framework' 2>/dev/null |
	while IFS= read -r fw; do
		if [ ! -d "$fw/Headers" ]; then
			alt=$(find "$fw/Versions" -maxdepth 2 -type d -name Headers 2>/dev/null | head -1)
			[ -n "$alt" ] && cp -R "$alt" "$fw/Headers"
		fi
		if [ ! -f "$fw/$(basename "$fw" .framework).tbd" ]; then
			alt=$(find "$fw/Versions" -maxdepth 2 -name '*.tbd' 2>/dev/null | head -1)
			[ -n "$alt" ] && cp "$alt" "$fw/"
		fi
	done

	find "$STAGE" -type d -name Versions 2>/dev/null | while IFS= read -r vdir; do
		# Versions/<X>/{Headers,Modules,PrivateHeaders,Resources} are pure duplication.
		find "$vdir" -mindepth 2 -maxdepth 2 -type d \
			\( -name Headers -o -name Modules -o -name PrivateHeaders -o -name Resources \) \
			-prune -exec rm -rf {} + 2>/dev/null || true
		# Anything else that is not the .tbd itself goes too (dylib stubs, plists).
		find "$vdir" -mindepth 2 -maxdepth 2 -type f ! -name '*.tbd' -delete 2>/dev/null || true
		# An emptied Versions/ is still a valid directory -- keep it, ld64 only
		# ever stats inside it.
	done
fi

# --------------------------------------------------------------- smoke check
# The point of the tarball is that someone else can compile against it. Prove it
# here rather than discovering it on the Windows box two downloads later.
if command -v clang >/dev/null 2>&1; then
	cat > "$WORK/t.m" <<'EOF'
#import <Cocoa/Cocoa.h>
int main(void) { @autoreleasepool { (void)[NSApplication sharedApplication]; } return 0; }
EOF
	if clang --target=arm64-apple-macos11.0 -fsyntax-only -isysroot "$STAGE" \
	     -fobjc-arc -x objective-c "$WORK/t.m" 2>"$WORK/err"; then
		log "smoke: Cocoa/AppKit headers parse OK"
	else
		log "smoke FAILED -- the pruned tree is missing headers. Re-run with --full."
		sed -n '1,8p' "$WORK/err" >&2
		exit 1
	fi
else
	log "smoke: skipped (no clang on PATH)"
fi

# --------------------------------------------------------------------- pack
log "slim size: $(du -sm "$STAGE" | cut -f1) MB  (was $(du -sm "$SDK_REAL" | cut -f1) MB)"
(cd "$WORK" && tar -czf - "$VER.sdk") > "$OUT"
log "wrote $(ls -lh "$OUT" | awk '{print $5}')  $OUT"
log ""
log "next: copy that file to the build host and run"
log "      setup-toolchain.ps1 -SdkTar .\\$(basename "$OUT")        (Windows)"
log "      sh setup-toolchain.sh --sdk-tar ./$(basename "$OUT")    (Linux)"
