#!/bin/sh
# One-line installer for macOS apps packaged by wintomac.
#
#	wint_to_url=https://cdn.example.com/CgoTray.zip sh install-macos.sh
#	wint_to_url=... wint_to_app=CgoTray sh install-macos.sh --launch
#
# Why a script and not a dmg: these bundles carry an ad-hoc signature only
# (no Developer ID, no notarization), so Gatekeeper rejects them when the user
# double-clicks a downloaded disk image. curl-based installs never receive the
# com.apple.quarantine xattr in the first place, and the script also strips it
# defensively, so `open -a` works afterwards.
set -eu

APP="${wint_to_app:-CgoTray}"
URL="${wint_to_url:?wint_to_url is required (zip with <app>.app at its root)}"
DEST="${wint_to_dest:-$HOME/Applications}"
LAUNCH=0
for a in "$@"; do
	case "$a" in
	--launch) LAUNCH=1 ;;
	esac
done

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

echo "downloading $URL"
curl -fsSL --retry 3 --connect-timeout 15 --max-time 300 "$URL" -o "$TMP/app.zip"

# unzip (not ditto / Archive Utility) keeps the 0755 bits stored in the zip's
# external attributes, which is what makes Contents/MacOS/<exe> runnable.
unzip -q -o "$TMP/app.zip" -d "$TMP/unpacked"

if [ ! -d "$TMP/unpacked/$APP.app" ]; then
	echo "error: $APP.app not found in archive" >&2
	exit 1
fi

mkdir -p "$DEST"
rm -rf "$DEST/$APP.app"
mv "$TMP/unpacked/$APP.app" "$DEST/$APP.app"
xattr -dr com.apple.quarantine "$DEST/$APP.app" 2>/dev/null || true

if codesign --verify --strict "$DEST/$APP.app" 2>/dev/null; then
	echo "signature: ok (ad-hoc)"
else
	echo "signature: WARN - verify failed, the bundle may be truncated" >&2
fi

EXE="$DEST/$APP.app/Contents/MacOS/$APP"
test -x "$EXE" || { echo "error: $EXE is not executable" >&2; exit 1; }
echo "installed $DEST/$APP.app"

if [ "$LAUNCH" = "1" ]; then
	open -a "$DEST/$APP.app"
	echo "launched"
fi
