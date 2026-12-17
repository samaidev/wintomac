# Cross-toolchain setup

`wintomac` itself is a single Go binary with **zero external dependencies**: ad-hoc
code signing, `.icns` generation, the HFS+ volume writer and the DMG container are
all implemented in Go. If all you need is *"turn a darwin binary into a signed
`.app` inside a `.dmg`"*, there is nothing to install beyond Go:

```sh
GOOS=darwin GOARCH=arm64 go build -o mytool-arm64 ./cmd/mytool
wintomac -exe mytool-arm64 -id com.example.mytool -out dist
```

One command. No toolchain. This works today on Windows, Linux and macOS.

The section below is only about **`wintomac cross`** — the optional sub-command
that compiles a *cgo / ObjC* program for darwin on a non-darwin host. That one
cannot be pure Go, because it has to run a real compiler.

---

## What `wintomac cross` needs

| Piece | Why | Size |
|---|---|---|
| `clang` | compiles the cgo/ObjC sources for the darwin triple | — |
| `ld64.lld` | Mach-O linker (GNU `ld` cannot emit Mach-O) | — |
| `llvm-lipo` | merges arm64 + x86_64 slices into a universal binary | — |
| a macOS SDK tree | headers + `*.tbd` link stubs for Cocoa, Foundation, WebKit… | 1.0 GB slim / 1.9 GB stock (94 MB compressed) |

CLT and Xcode are **not** required on the build host. Only the SDK files are, and
those are just text: headers and `.tbd` stubs.

### Getting the SDK

Apple's SDKs ship inside Xcode / Command Line Tools, so someone has to copy them
out of an existing install once. Two ways in.

**A. Download a pre-pruned one — no Mac involved**

[`sdk-macosx26.1-slim`](https://github.com/samaidev/wintomac/releases/tag/sdk-macosx26.1-slim)
on the releases page carries a ready-made 94 MB tarball of the macOS 26.1 SDK
(headers + `.tbd` only, no binaries). Verify and unpack:

```sh
curl -LO https://github.com/samaidev/wintomac/releases/download/sdk-macosx26.1-slim/MacOSX26.1-slim.tar.gz
shasum -a 256 MacOSX26.1-slim.tar.gz     # expect 3b5e8bfa4df6cab6804452b98a90be306c64b7fbbb3c1362e4444145528adf93
```

Then hand the file straight to the setup script with `-SdkTar` / `--sdk-tar` and
skip the rest of this section.

These are Apple SDK headers and TAPI stubs, redistributed for cross-compilation
convenience. They remain under Apple's SDK license: fine for building, but if you
want a supply chain you extracted yourself, use option B.

**B. Extract it from your own Mac**

`scripts/prepare-macos-sdk.sh` locates the SDK, prunes it, smoke-tests it, and
writes a tarball:

```sh
# on a Mac that already has Xcode or 'xcode-select --install'
sh scripts/prepare-macos-sdk.sh -o MacOSX-slim.tar.gz
```

```
SDK:  /Library/Developer/CommandLineTools/SDKs/MacOSX26.1.sdk
size: 1883 MB
mode: slim (headers + .tbd + module maps)
smoke: Cocoa/AppKit headers parse OK
slim size: 1002 MB  (was 1883 MB)
wrote  94M  MacOSX-slim.tar.gz
```

Why it shrinks ~2× on disk and ~20× on the wire: a stock SDK is mostly things a cross-linker never touches —
framework binaries, Resources, man pages, locale data. The script keeps only
`*.h`, `*.hpp`, `*.modulemap`, `*.tbd`, `SDKSettings.*`, then re-runs `clang
-fsyntax-only` against `#import <Cocoa/Cocoa.h>` to prove the pruned tree still
compiles. If that check fails it says so instead of handing you a broken tarball.

| Flag | Effect |
|---|---|
| `-o FILE` | output path (default `./MacOSX-slim.tar.gz`) |
| `--full` | keep the whole SDK (1.9 GB, no pruning) |
| `--keep-symlinks` | smaller tarball, but unpacking on Windows then needs admin rights |
| `--sdk PATH` | use a specific `MacOSX<ver>.sdk` instead of auto-detecting |

By default the tarball is written **without symlinks** (framework `Headers` are
dereferenced and the duplicate `Versions/` trees dropped). That is deliberate:
`tar` on Windows will not create symlinks without elevation or Developer Mode,
and a half-unpacked SDK produces baffling "header not found" errors.

Now copy that file to the machine that builds. It is a build input, not a
secret — but Apple's SDK licence is yours to respect.

### Installing the toolchain on the build host

### Windows

```powershell
powershell -ExecutionPolicy Bypass -File scripts\setup-toolchain.ps1 -SdkTar .\MacOSX-slim.tar.gz
```

### Linux / macOS

```sh
sh scripts/setup-toolchain.sh --sdk-tar ./MacOSX-slim.tar.gz
```

Both scripts do the same four things:

1. **Find or fetch LLVM.** Reuses `WINTOMAC_LLVM_BIN`, `C:\Program Files\LLVM\bin`,
   or a previous unpack under `~/.wintomac`; otherwise downloads the official
   release for your platform (`clang+llvm-19.1.7-x86_64-pc-windows-msvc.tar.xz`,
   806 MB, on Windows).
2. **Unpack the SDK** into `~/.wintomac/sdk`.
3. **Prove it works** — checks `clang`, `ld64.lld`, `llvm-lipo` exist *and run*,
   then compiles a one-line `#import <Cocoa/Cocoa.h>` probe against the SDK.
   A missing framework or a broken tarball fails here, not three steps later.
4. **Write an env file** (`~/.wintomac/env.ps1` or `env.sh`) and print how to use it.

```powershell
. "$env:USERPROFILE\.wintomac\env.ps1"
wintomac cross -repo .\myapp -out dist\app-arm64 -arch arm64 -framework Cocoa
```

```sh
. ~/.wintomac/env.sh
wintomac cross -repo ./myapp -out dist/app-arm64 -arch arm64 -framework Cocoa
```

| Flag (sh / ps1) | Meaning |
|---|---|
| `--sdk-tar` / `-SdkTar` | tarball from `prepare-macos-sdk.sh` |
| `--sdk` / `-Sdk` | use an SDK directory already on disk |
| `--llvm-bin` / `-LlvmBin` | use an LLVM `bin` directory already on disk |
| `--prefix` / `-Prefix` | install root (default `~/.wintomac`) |
| `--llvm-version` / `-LlvmVersion` | LLVM release tag (default `19.1.7`) |
| `--no-download` / `-NoDownload` | never fetch anything; fail if something is missing |

Uninstall is `rm -rf ~/.wintomac` (or delete `%USERPROFILE%\.wintomac`). Nothing
is written to the registry, `/usr/local`, or `PATH` behind your back.

### Download sizes

| Host | LLVM asset | Size |
|---|---|---|
| Windows x64 | `clang+llvm-19.1.7-x86_64-pc-windows-msvc.tar.xz` | 806 MB |
| Linux x64 | `LLVM-19.1.7-Linux-X64.tar.xz` | 1.5 GB |
| Linux arm64 | `clang+llvm-19.1.7-aarch64-linux-gnu.tar.xz` | 1.1 GB |
| macOS arm64 | `LLVM-19.1.7-macOS-ARM64.tar.xz` | 1.3 GB |
| macOS x64 | `LLVM-19.1.7-macOS-X64.tar.xz` | 1.5 GB |

Only the first download is large; later runs reuse `~/.wintomac`.

---

## Troubleshooting

| Symptom | Cause / fix |
|---|---|
| `incomplete toolchain: clang (clang.exe); ld64.lld (ld64.lld.exe); macOS SDK` | Nothing configured yet — run `setup-toolchain`. |
| `ld64.lld (ld64.lld.exe)` listed as missing from a working `clang` | That LLVM build lacks the **lld** component. Use the official full release. |
| `fatal error: 'Cocoa/Cocoa.h' file not found` | `WINTOMAC_SDK` points at the wrong level. It must be the directory that *contains* `usr/include`, i.e. `.../MacOSX14.4.sdk` itself. |
| `'Foundation/Foundation.h' file not found` only on Windows | The SDK was unpacked with symlinks and lost them. Rebuild the tarball without `--keep-symlinks`. |
| `argument unused during compilation: '-fuse-ld=lld'` | `-fuse-ld` was put in `CC`. It belongs in `-ldflags=-extldflags=-fuse-ld=lld`; `wintomac` already does this. |
| `rename a.out~ a.out: Access is denied` on Windows | Missing `-B none`. `wintomac` sets it; if you drive `go build` yourself, pass `-ldflags=-B none`. |
| `undefined symbol: ___isPlatformVersionAtLeast` | The `crossbuild` availability shim was skipped (`-no-shim`). Drop that flag. |
| `undefined symbol: OBJC_CLASS_$_NSSet`, `__CFConstantStringClassReference`, `NSFontWeightSemibold` (link only, compile fine) | The SDK's framework `.tbd` stubs were pruned too hard. `Foundation.tbd` re-exports `…/CoreFoundation.framework/Versions/A/CoreFoundation`, and `ld64.lld` resolves re-exports by that install-name *inside the sysroot*; with `Versions/` deleted the re-export is unresolvable and lld silently drops the entire stub. Headers live at the top level, so compiling still succeeds — the failure is link-time only. Keep the `Versions/<X>/<Name>.tbd` copies. `prepare-macos-sdk.sh` does. |
| `unable to locate re-export with install name …/Versions/A/CoreFoundation` | Same root cause, stated explicitly by lld. |

## Verified combinations

The combinations that have actually been run end to end, rather than assumed:

| Host | Toolchain | Target | Result |
|---|---|---|---|
| Windows 11 | LLVM 19.1.7 + MacOSX26.1.sdk | darwin arm64 | `fyne.io/systray` tray app, 64 MB, signed, in a DMG |
| Windows 11 | LLVM 19.1.7 + MacOSX26.1.sdk | darwin arm64 | Wails v2.13 / WebKit app, 24 MB |
| Windows Server 2022 | LLVM 19.1.7 + MacOSX26.1.sdk | darwin arm64 + x86_64 | input-method bundle, universal2, `codesign --verify --strict` OK on macOS 15.7 |
| Windows Server 2022 | LLVM 19.1.7 + **slim** MacOSX26.1.sdk (the 94 MB tarball) | darwin arm64 + x86_64 (cgo) | same input-method bundle rebuilt from the pruned tree, universal2, identical artifact sizes (50.2 MB / 49.9 MB) |
| Linux x64 | Go 1.23, no LLVM | — | plain `wintomac -exe` pipeline: `verify_dmg.py` ALL PASS |

`macOS 15.7 x86_64` was used as the verification host for signatures and DMG
mounting; no Mac is involved in producing them.
