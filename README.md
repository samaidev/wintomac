# wintomac

**Build macOS `.app` bundles and `.dmg` installers on Windows, Linux or macOS — with zero macOS tools.**

`wintomac` is a single Go binary that replaces the whole "macOS-only" part of a release pipeline:

| What normally requires a Mac | What wintomac does instead |
|---|---|
| `codesign` | Ad-hoc code signing implemented in Go: SuperBlob (`0xfade0cc0`) + CodeDirectory v0x20400 with SHA-256 page hashes + `LC_CODE_SIGNATURE` injection. Apple Silicon kernels **SIGKILL unsigned binaries**, so this step is not optional. |
| `iconutil` | `.icns` written in Go with PNG data embedded as-is (`icp4`…`ic14`) — the **alpha channel survives byte-for-byte**, which is exactly what third-party converters break (black-box icons). |
| `hdiutil create` | A complete **HFS+ volume writer** (volume header, allocation bitmap, catalog B-tree, extents/attributes B-trees) wrapped into a **UDIF (DMG)** container with zlib (`UDZO`) compressed runs, CRC32 checksums and a spec-correct koly trailer. |
| Finder DMG dressing | Optional `/Applications` symlink for drag-to-install, extra files (README, LICENSE…) at the DMG root. |

No Xcode, no command line tools, no macOS VM, no SSH jump host. Cross-compile your Go program, run one command, ship the DMG.

Since v0.2 the same binary also **builds** the darwin side when cgo is involved: `wintomac cross` drives clang + `ld64.lld` against a macOS SDK stub tree, so even Cocoa/WebKit targets no longer need a Mac (see [CGO / ObjC binaries](#cgo--objc-binaries-wintomac-cross)).

## Install

```sh
go install github.com/samaidev/wintomac/cmd/wintomac@latest
```

or grab a prebuilt binary (`windows/amd64`, `linux/amd64+arm64`, `darwin/amd64+arm64`) from the [Releases](https://github.com/samaidev/wintomac/releases) page.

The binary has **no runtime dependencies** — it is pure Go with zero third-party
modules. Packaging, signing, `.icns`, HFS+ and DMG writing all work with nothing
else installed. Only the optional `wintomac cross` (cgo/ObjC compilation) wants a
C toolchain; see [Toolchain setup](#cgo--objc-binaries-wintomac-cross).

## Usage

```sh
# 1. cross-compile your program for macOS
GOOS=darwin GOARCH=arm64 go build -o mytool-darwin-arm64 ./cmd/mytool

# 2. build the DMG (Windows / Linux / macOS)
wintomac \
  -exe mytool-darwin-arm64 \
  -id com.example.mytool \
  -name MyTool \
  -version 1.2.0 \
  -icon icon.png \
  -extra README.md,LICENSE \
  -appslink \
  -out dist
```

Produces `dist/MyTool.dmg` containing:

```
MyTool.dmg  (UDZO, 8 MB auto-sized)
├── MyTool.app/            (signed, Info.plist + MacOS/MyTool + Resources/MyTool.icns)
├── README.md              (-extra)
├── LICENSE                (-extra)
└── Applications → /Applications   (-appslink, drag-to-install)
```

### Flags

| Flag | Default | Description |
|---|---|---|
| `-exe` | *(required)* | darwin Mach-O executable (`GOOS=darwin` build output) |
| `-id` | *(required)* | bundle identifier, e.g. `com.example.mytool` |
| `-name` | exe file name | app / bundle / executable name |
| `-version` | `1.0.0` | CFBundleVersion + ShortVersionString |
| `-icon` | *(none)* | master PNG (≥16 px); sizes larger than the master are skipped, alpha preserved |
| `-volume` | app name | DMG volume name |
| `-volsize` | auto | volume size in MB |
| `-minsys` | `11.0` | LSMinimumSystemVersion |
| `-lsuiElement` | off | agent app (menu bar / tray): hidden from Dock and ⌘Tab |
| `-extra` | *(none)* | comma-separated files/directories copied to the DMG root |
| `-appslink` | off | add `/Applications` symlink |
| `-appout` | *(none)* | also write a zip of the `.app` to this path |
| `-out` | `.` | output directory for the DMG |

### CGO / ObjC binaries (`wintomac cross`)

A plain `GOOS=darwin go build` gives you a headless binary: with `CGO_ENABLED=0`
the Cocoa code behind a menu-bar icon (`fyne.io/systray`,
`getlantern/systray`) is compiled out, and AppKit/WebKit cannot be linked at
all. Historically that meant a Mac in the loop.

`wintomac cross` removes that requirement on the same host. It drives LLVM's
`clang` + `ld64.lld` against a macOS SDK stub tree, so the Mach-O itself is
produced locally.

Neither piece ships with wintomac. If you do not have them, run

```powershell
powershell -ExecutionPolicy Bypass -File scripts\setup-toolchain.ps1 -SdkTar .\MacOSX-slim.tar.gz   # Windows
```
```sh
sh scripts/setup-toolchain.sh --sdk-tar ./MacOSX-slim.tar.gz                                       # Linux / macOS
```

which downloads LLVM, unpacks the SDK, verifies `clang` + `ld64.lld` +
`llvm-lipo` actually run, and writes an env file.

**No Mac handy?** Grab the pre-pruned SDK instead of building one — 94 MB,
straight from the
[`sdk-macosx26.1-slim`](https://github.com/samaidev/wintomac/releases/tag/sdk-macosx26.1-slim)
release:

```sh
curl -LO https://github.com/samaidev/wintomac/releases/download/sdk-macosx26.1-slim/MacOSX26.1-slim.tar.gz
# then pass it as above: -SdkTar .\MacOSX26.1-slim.tar.gz   /   --sdk-tar ./MacOSX26.1-slim.tar.gz
```

Prefer to own the whole supply chain? [`scripts/prepare-macos-sdk.sh`](scripts/prepare-macos-sdk.sh)
rebuilds that tarball from your own Xcode on any Mac (1.9 GB stock SDK → 1.0 GB of
headers + `.tbd` stubs → 94 MB, smoke-tested before packing). Full walkthrough,
download sizes and error table: **[docs/toolchain.md](docs/toolchain.md)**.

Then:

```sh
export WINTOMAC_LLVM_BIN=/path/to/llvm/bin      # clang + ld64.lld + llvm-lipo
export WINTOMAC_SDK=/path/to/MacOSX26.1.sdk     # .tbd stubs + headers

wintomac cross -repo ./myapp -out dist/mytool-arm64 -arch arm64 \
  -framework Cocoa -framework WebKit

wintomac -exe dist/mytool-arm64 -id com.example.mytool -lsuiElement -out dist
```

| Flag | Default | Description |
|---|---|---|
| `-repo` | `.` | Go module directory |
| `-pkg` | `.` | package pattern inside `-repo` |
| `-out` | *(required)* | output Mach-O path |
| `-arch` | `arm64` | `arm64` or `amd64` |
| `-tags` | *(none)* | build tags (e.g. `desktop,production` for Wails) |
| `-framework` | `Cocoa,Foundation` | repeatable; add `WebKit`, `UniformTypeIdentifiers`, `UserNotifications`... as needed |
| `-min` | `11.0` | deployment target (`-mmacosx-version-min` equivalent) |
| `-llvm`, `-sdk` | env | toolchain locations |
| `-ldflags` | *(none)* | extra flags appended inside `-ldflags` |
| `-no-shim` | off | do not link the `__isPlatformVersionAtLeast` shim |
| `-timeout` | `30m` | build timeout |

Three details are load-bearing; each one was found by hitting the failure:

1. `-fuse-ld=lld` only works through `-ldflags=-extldflags=-fuse-ld=lld`. Inside
   `CC` it trips Go's `-Werror` ("argument unused during compilation"); inside
   `CGO_LDFLAGS` it trips Go's cgo-flag whitelist ("invalid flag in
   go:cgo_ldflag").
2. `-B none` is mandatory on Windows. Go rewrites `LC_UUID` on darwin by writing
   `a.out~` and renaming it over `a.out` while still holding the destination
   open; on Windows that is always `rename a.out~ a.out: Access is denied`.
   Trade-off: the binary carries no `LC_UUID`, so `dSYM` crash symbolication is
   unavailable. Runtime behaviour is unaffected.
3. `-s` must stay out. It enables the `dsymutil`/`strip` finishing step and
   neither tool exists on Windows. `-w` is the flag you want.

For modern ObjC code the linker also needs `__isPlatformVersionAtLeast`, which
Apple ships in `libclang_rt.osx.a` but LLVM's Windows release does not carry
(only `x86_64-windows` builtins). `wintomac` compiles
`crossbuild/availability_shim.c` -- a weak symbol reading
`kern.osproductversion` -- and links it automatically; `-no-shim` opts out.

Verified end to end on Windows 11 (LLVM 19.1.7 + MacOSX26.1.sdk, Go 1.26.4):
a `fyne.io/systray` tray app (64 MB arm64) and a Wails v2.13 / WebKit app
(24 MB arm64), both then signed and packed into `.app`/`.dmg` by the pipeline
above.

### Signing a bare binary (`wintomac sign`)

A cross-compiled Mach-O ships with no signature at all. On Apple Silicon that is
fatal: the kernel terminates an arm64 binary that carries no code signature. Intel
hosts are lenient, Gatekeeper is not. `wintomac sign` writes an ad-hoc signature --
the same CodeDirectory writer the `.app` pipeline uses, with the `Info.plist` /
`CodeResources` special slots left empty, i.e. exactly what `codesign -s -`
produces for a single file:

```sh
wintomac cross -repo ./myapp -out dist/mytool-arm64 -arch arm64
wintomac sign -in dist/mytool-arm64 -id com.example.mytool -v
# on macOS:
codesign --verify --strict dist/mytool-arm64    # exit 0
```

| Flag | Default | Description |
|---|---|---|
| `-in` | *(required)* | Mach-O executable to sign (thin or universal) |
| `-id` | *(required)* | signing identifier, e.g. `com.example.mytool` |
| `-out` | same as `-in` | write the signed image somewhere else |
| `-v` | off | print the size delta |

No Developer ID is involved: the signature is ad-hoc (`flags=0x2`), so the binary
runs from a terminal, from a shell script, or through a one-line installer, but
`spctl --assess` still rejects it and a double-clicked `.dmg` is stopped by the
notarization check. Sign after `wintomac cross` and before bundling -- or pass the
signed image straight to `-exe`.

Verified on the same Windows 11 host (2026-12-15): `oneapi` arm64 and x86_64
cross-built binaries signed here both pass `codesign --verify --strict` on macOS
15.7, and the x86_64 build starts and serves.

## Library use

Every stage is an importable package, so you can embed the pipeline:

```go
import (
    "github.com/samaidev/wintomac/appbundle"
    "github.com/samaidev/wintomac/codesign"
    "github.com/samaidev/wintomac/dmg"
    "github.com/samaidev/wintomac/hfs"
    "github.com/samaidev/wintomac/icns"
)

signed, _ := codesign.Sign(exeBytes, "com.example.mytool")   // ad-hoc signature
icon, _ := icns.BuildFromPNG(pngBytes)                        // alpha-preserving .icns
tree, _ := appbundle.Build(appbundle.Spec{Name: "MyTool", Identifier: "com.example.mytool",
    Version: "1.0.0", ExecutableBytes: signed, IconICNS: icon})
root := appbundle.Dir("MyTool", *tree, appbundle.Symlink("Applications", "/Applications"))
img, _ := hfs.Build("MyTool", &root, 32*1024*1024)            // HFS+ volume
dmgBytes, _ := dmg.Wrap(img, dmg.Options{VolumeName: "MyTool"}) // UDIF DMG
```

Packages: `codesign` (Mach-O ad-hoc signing), `icns` (icon containers), `appbundle` (bundle assembly + in-memory file tree), `hfs` (HFS+ volume writer), `dmg` (UDIF wrapper), `plist` (XML + binary plist encoder, zero deps), `macho` (Mach-O parser).

## Disk layout

The DMG mirrors what modern `hdiutil` produces (verified against macOS 15): the HFS+ volume is wrapped in a **GPT partition map** — protective MBR, primary GPT, Apple_HFS partition, backup GPT — and the blkx table carries 8 entries (one per partition segment). A bare single-run blkx is rejected by diskimages with error -192, so the GPT structure is required, not cosmetic.

## Verification

`go test ./...` builds a real darwin binary (cross-compiled on the fly), pushes it through the full pipeline, then re-parses the output **independently of the writers** (`internal/verify`):

- koly trailer: all fields at their spec offsets (dataForkLength 32, xmlOffset 216, imageVariant 488, sectorCount **492**); resource-fork pointers zero (Apple's modern style)
- every blkx entry's zlib/raw runs decompressed, per-entry CRC32 recomputed, and the **whole GPT-wrapped disk reconstructed sector-by-sector with full coverage**
- GPT: protective MBR signature, primary + backup headers
- catalog B-tree: record sizes (248-byte file records, 88-byte folder records), descending offset array, thread-record types (3 = folder, 4 = file), unix mode bits (`0100755`/`040755`/`0120777`), fork structs at 112/192/272/352
- file content reconstructed through extent descriptors and compared to the input
- code signature: SuperBlob/CodeDirectory structure, identifier, and every SHA-256 page hash recomputed over the final image

Real-macOS smoke test (the formats were reverse-engineered field-by-field against `hdiutil` output on macOS 15): the produced DMG mounts via `hdiutil attach`, `fsck_hfs` walks the volume, `codesign -dvvv` parses the ad-hoc signature (CodeDirectory v0x20400, SHA-256), and the signed binary **executes directly from the mounted volume**.

There is also `tools/verify_dmg.py`, a standalone Python verifier for any wintomac DMG:

```sh
python3 tools/verify_dmg.py dist/MyTool.dmg MyTool
```

## Known limitations (v0.1)

- The catalog B-tree is a full multi-leaf B-tree (index nodes with trailing child pointers per TN1150): **thousands of files** per DMG. One contiguous extent per file (single descriptor); no extents-overflow spilling.
- No APFS, no compression beyond zlib, no resource forks.
- `fsck_hfs` may report one cosmetic "volume header needs minor repair" item on read-only volumes; the volume mounts and reads fine.
- `-background` dresses the DMG: a `.DS_Store` with window bounds, icon-view parameters and a background-image alias, plus `-iconpos` icon positions. Background display is generated from reverse-engineered formats and validated locally; visual confirmation on real macOS Finder is still pending.

## Credits

- [Apple TN1150 — HFS Plus Volume Format](https://developer.apple.com/library/archive/technotes/tn/tn1150.html)
- [libdmg-hfsplus](https://github.com/opensource-apple/libdmg-hfsplus) (UDIF/mish layout reference)
- Apple's `hfs_format.h` and the Linux `fs/hfsplus` on-disk definitions

## License

[MIT](LICENSE)

## Install on macOS from the command line

Bundles produced here are **ad-hoc signed** (no Developer ID, no notarization),
so a double-clicked `.dmg` gets blocked by Gatekeeper while a `curl` install
works. `scripts/install-macos.sh` does the whole job: download, unzip, install
into `~/Applications` (no sudo), strip the quarantine xattr, and check the
signature.

```sh
curl -fsSL https://samai.cc/install/cgotray.sh | sh
# or directly against a release asset
wint_to_url=https://cdn.samai.cc/CgoTray.zip sh scripts/install-macos.sh
```

Three rules keep the result runnable, and every installer (PCGuy included) has
to honour them:

1. Ship a **zip with unix modes** - the writer stores `0755` in the archive's
   external attributes; a zip without them unpacks 0644 and the app never starts.
2. Unpack with `unzip`/`ditto --noextattr`, not with a tool that discards
   permissions.
3. Run `xattr -dr com.apple.quarantine` on the installed bundle before the
   first launch, or `open -a` will report an unverified developer.

## Universal binaries (x86_64 + arm64)

`-exe` accepts a comma-separated list of Mach-O files; two or more are merged
into one universal binary before signing, so a single download runs natively on
Intel and Apple Silicon alike.

```sh
# build both slices on Windows (same toolchain, different -arch)
wintomac cross -arch amd64 -o mytool-x86_64 ./cmd/mytool
wintomac cross -arch arm64 -o mytool-arm64  ./cmd/mytool

wintomac -exe mytool-x86_64,mytool-arm64 -id com.example.mytool -out dist
```

The packer prints the merge it performed (`[exe] universal: 2 slices`), signs
each slice separately, and the resulting bundle verifies with
`codesign --verify --strict --deep` and `lipo -info` reports `x86_64 arm64`.
