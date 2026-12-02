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

## Install

```sh
go install github.com/samaidev/wintomac/cmd/wintomac@latest
```

or grab a prebuilt binary (`windows/amd64`, `linux/amd64+arm64`, `darwin/amd64+arm64`) from the [Releases](https://github.com/samaidev/wintomac/releases) page.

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

- The catalog B-tree uses a single 32 KiB leaf node: roughly **90–100 files** per DMG. More files return a clear error (no silent corruption); multi-leaf B-trees are the top roadmap item.
- One contiguous extent per file (single descriptor) — fine for typical binaries; no extents-overflow spilling.
- No APFS, no compression beyond zlib, no `.DS_Store` background-image dressing, no resource forks.
- `fsck_hfs` may report one cosmetic "volume header needs minor repair" item on read-only volumes; the volume mounts and reads fine.
- The signature is ad-hoc with a CodeDirectory only (what the Apple-Silicon kernel requires). `codesign --verify` on the whole bundle additionally wants a `_CodeSignature/CodeResources` seal, and Gatekeeper notarization still requires Apple infrastructure.

## Credits

- [Apple TN1150 — HFS Plus Volume Format](https://developer.apple.com/library/archive/technotes/tn/tn1150.html)
- [libdmg-hfsplus](https://github.com/opensource-apple/libdmg-hfsplus) (UDIF/mish layout reference)
- Apple's `hfs_format.h` and the Linux `fs/hfsplus` on-disk definitions

## License

[MIT](LICENSE)
