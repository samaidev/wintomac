<#
.SYNOPSIS
  Install the cross-toolchain that `wintomac cross` needs, on Windows.

.DESCRIPTION
  wintomac cross needs exactly two things:
    1. LLVM: clang.exe + ld64.lld.exe (Mach-O linker) + llvm-lipo.exe
    2. A macOS SDK tree: headers + *.tbd stubs

  Neither ships with wintomac. This script fetches the LLVM release, unpacks an
  SDK tarball produced by scripts/prepare-macos-sdk.sh (that has to be made on a
  Mac, once), proves the four tools run, and writes an env file you can dot-source.

  Everything lands under -Prefix (default %USERPROFILE%\.wintomac), so deleting
  that one directory undoes the whole install.

.EXAMPLE
  # SDK tarball copied over from a Mac
  powershell -ExecutionPolicy Bypass -File setup-toolchain.ps1 -SdkTar .\MacOSX-slim.tar.gz

.EXAMPLE
  # everything already on disk, just write the env file
  powershell -ExecutionPolicy Bypass -File setup-toolchain.ps1 -LlvmBin C:\llvm\bin -Sdk C:\sdk\MacOSX14.4.sdk
#>
[CmdletBinding()]
param(
    [string]$Prefix = $(if ($env:WINTOMAC_HOME) { $env:WINTOMAC_HOME } else { Join-Path $env:USERPROFILE '.wintomac' }),
    [string]$LlvmBin,
    [string]$Sdk,
    [string]$SdkTar,
    [string]$LlvmVersion = $(if ($env:LLVM_VERSION) { $env:LLVM_VERSION } else { '19.1.7' }),
    [switch]$NoDownload
)

$ErrorActionPreference = 'Stop'
# PowerShell 5.1 still defaults to TLS 1.0 on older builds, which GitHub rejects.
try {
    [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
} catch { }

function Write-Step($m) { Write-Host "==> $m" -ForegroundColor Cyan }
function Write-Ok($m)   { Write-Host "    $m" -ForegroundColor Green }
function Die($m)        { Write-Host "error: $m" -ForegroundColor Red; exit 1 }

function Get-MissingTools([string]$dir) {
    $miss = @()
    foreach ($t in @('clang', 'ld64.lld', 'llvm-lipo')) {
        if (-not (Test-Path (Join-Path $dir "$t.exe"))) { $miss += $t }
    }
    return $miss
}

# Only x86_64 Windows is published by the LLVM project.
if (-not [Environment]::Is64BitOperatingSystem) { Die 'wintomac cross needs 64-bit Windows' }
Write-Step "host: windows/$env:PROCESSOR_ARCHITECTURE"

New-Item -ItemType Directory -Force -Path $Prefix | Out-Null

# --------------------------------------------------------------------- LLVM
if (-not $LlvmBin -and $env:WINTOMAC_LLVM_BIN) {
    if ((Get-MissingTools $env:WINTOMAC_LLVM_BIN).Count -eq 0) { $LlvmBin = $env:WINTOMAC_LLVM_BIN }
}
if (-not $LlvmBin) {
    $candidates = @(
        'C:\Program Files\LLVM\bin',
        'C:\Program Files (x86)\LLVM\bin',
        (Join-Path $Prefix 'llvm\bin')
    )
    # A previously unpacked release directory (clang+llvm-*-x86_64-pc-windows-msvc\bin).
    if (Test-Path (Join-Path $Prefix 'llvm')) {
        Get-ChildItem (Join-Path $Prefix 'llvm') -Directory -ErrorAction SilentlyContinue |
            ForEach-Object { $candidates += (Join-Path $_.FullName 'bin') }
    }
    foreach ($c in $candidates) {
        if ((Test-Path $c) -and (Get-MissingTools $c).Count -eq 0) {
            $LlvmBin = $c; Write-Ok "reusing LLVM at $c"; break
        }
    }
}

if (-not $LlvmBin) {
    if ($NoDownload) { Die '-NoDownload given but no LLVM with ld64.lld found. Install LLVM or pass -LlvmBin.' }
    $asset = "clang+llvm-$LlvmVersion-x86_64-pc-windows-msvc.tar.xz"
    $url   = "https://github.com/llvm/llvm-project/releases/download/llvmorg-$LlvmVersion/$asset"
    $tar   = Join-Path $Prefix $asset
    if (-not (Test-Path $tar)) {
        Write-Step "llvm: downloading $asset (~800 MB, one time)"
        # curl.exe ships with Windows 10 1803+ and handles redirects/large files far
        # better than Invoke-WebRequest (which buffers the whole response in memory).
        $curl = Join-Path $env:SystemRoot 'System32\curl.exe'
        if (Test-Path $curl) {
            & $curl -fL --retry 3 --connect-timeout 20 -o "$tar.part" $url
            if ($LASTEXITCODE -ne 0) { Die "download failed: $url" }
        } else {
            Invoke-WebRequest -Uri $url -OutFile "$tar.part" -UseBasicParsing
        }
        Move-Item -Force "$tar.part" $tar
    }
    Write-Step 'llvm: unpacking (several minutes; .tar.xz needs a tar with xz support)'
    $dest = Join-Path $Prefix 'llvm'
    New-Item -ItemType Directory -Force -Path $dest | Out-Null
    $sevenZip = @('C:\Program Files\7-Zip\7z.exe', 'C:\Program Files (x86)\7-Zip\7z.exe') |
        Where-Object { Test-Path $_ } | Select-Object -First 1
    if ($sevenZip) {
        & $sevenZip x -y "-o$dest" $tar | Out-Null
        if ($LASTEXITCODE -ne 0) { Die "7-Zip failed on $tar" }
    } else {
        & tar.exe -xf $tar -C $dest
        if ($LASTEXITCODE -ne 0) {
            Die @"
tar.exe could not unpack the .tar.xz (this needs a bsdtar with xz support).
  Either install 7-Zip and re-run, or grab LLVM-$LlvmVersion-win64.exe from
  https://github.com/llvm/llvm-project/releases/tag/llvmorg-$LlvmVersion
  and pass -LlvmBin "C:\Program Files\LLVM\bin".
"@
        }
    }
    $top = Get-ChildItem $dest -Directory | Select-Object -First 1
    if (-not $top) { Die "unexpected archive layout in $tar" }
    $LlvmBin = Join-Path $top.FullName 'bin'
}

$miss = Get-MissingTools $LlvmBin
if ($miss.Count -gt 0) {
    Die @"
LLVM at $LlvmBin is missing: $($miss -join ', ')
  ld64.lld.exe comes with the 'lld' component. Use a full LLVM release build.
"@
}
Write-Ok "llvm: $LlvmBin"

# ---------------------------------------------------------------------- SDK
if (-not $Sdk -and $SdkTar) {
    if (-not (Test-Path $SdkTar)) { Die "no such file: $SdkTar" }
    Write-Step "sdk: unpacking $SdkTar"
    $dest = Join-Path $Prefix 'sdk'
    New-Item -ItemType Directory -Force -Path $dest | Out-Null
    & tar.exe -xf (Resolve-Path $SdkTar) -C $dest
    if ($LASTEXITCODE -ne 0) { Die "tar.exe failed on $SdkTar" }
    $top = Get-ChildItem $dest -Directory | Select-Object -First 1
    if (-not $top) { Die "SDK tarball contained no directory" }
    $Sdk = $top.FullName
}
if (-not $Sdk) {
    Die @"
No SDK given. Build one on a Mac (once):

    sh scripts/prepare-macos-sdk.sh -o MacOSX-slim.tar.gz

copy that file here, then re-run with -SdkTar .\MacOSX-slim.tar.gz
"@
}
$Sdk = (Resolve-Path $Sdk).Path
if (-not (Test-Path (Join-Path $Sdk 'usr\include'))) { Die "$Sdk has no usr\include -- not an SDK tree" }

# ------------------------------------------------------------------- verify
Write-Step 'verify'
& (Join-Path $LlvmBin 'clang.exe') --version 2>&1 | Select-Object -First 1 | ForEach-Object { Write-Ok $_ }
& (Join-Path $LlvmBin 'ld64.lld.exe') --version 2>&1 | Select-Object -First 1 | ForEach-Object { Write-Ok $_ }

$probe = Join-Path $Prefix '_probe.m'
@'
#import <Cocoa/Cocoa.h>
int main(void) { @autoreleasepool { (void)[NSApplication sharedApplication]; } return 0; }
'@ | Set-Content -Encoding ascii $probe
# --target is not optional here: without it clang compiles for the host
# (windows-msvc), whose ObjC runtime is the legacy one, and -fobjc-arc is
# rejected outright. The target is what makes this a darwin compile at all.
# -fsyntax-only proves the headers resolve without needing a linker or an
# output file; 2>&1 keeps stderr out of PowerShell's error stream.
$probeOut = & (Join-Path $LlvmBin 'clang.exe') --target=arm64-apple-macos11.0 `
             -fsyntax-only -isysroot $Sdk -fobjc-arc -x objective-c $probe 2>&1 | Out-String
$probeRc = $LASTEXITCODE
if ($probeRc -ne 0) {
    $probeOut -split "`n" | Select-Object -First 10 | ForEach-Object { Write-Host "    $_".TrimEnd() }
    Die "the SDK tree at $Sdk cannot compile <Cocoa/Cocoa.h>"
}
Write-Ok 'Cocoa/AppKit headers: OK'
Remove-Item -Force $probe -ErrorAction SilentlyContinue

# ---------------------------------------------------------------------- env
$envFile = Join-Path $Prefix 'env.ps1'
@"
# generated by wintomac setup-toolchain.ps1 -- dot-source before 'wintomac cross'
`$env:WINTOMAC_LLVM_BIN = '$LlvmBin'
`$env:WINTOMAC_SDK = '$Sdk'
`$env:PATH = "$LlvmBin;`$env:PATH"
"@ | Set-Content -Encoding ascii $envFile

Write-Host ''
Write-Step "wrote $envFile"
Write-Host ''
$dotLine = '. "' + $envFile + '"'
Write-Host "  use it now:     $dotLine" -ForegroundColor Yellow
Write-Host "  use it always:  Add-Content `$PROFILE '$dotLine'" -ForegroundColor DarkGray
Write-Host ''
Write-Host '  then:'
Write-Host '    wintomac cross -repo .\myapp -out dist\app-arm64 -arch arm64 -framework Cocoa'
