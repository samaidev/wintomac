package main

// "wintomac cross" -- build a darwin CGO binary on this host (Windows/Linux),
// so the packaging flags above can be applied to it right away.
//
//	wintomac cross -repo ./myapp -out dist/myapp-arm64 -arch arm64
//	wintomac -exe dist/myapp-arm64 -id com.example.myapp -out dist
//
// The toolchain (clang + ld64.lld + a macOS SDK stub tree) is located through
// WINTOMAC_LLVM_BIN / WINTOMAC_SDK, or through clang on PATH.

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/samaidev/wintomac/crossbuild"
)

// frameworksFlag collects a repeatable -framework flag, keeping order.
type frameworksFlag []string

func (f *frameworksFlag) String() string { return strings.Join(*f, ",") }

func (f *frameworksFlag) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		if p := strings.TrimSpace(part); p != "" {
			*f = append(*f, p)
		}
	}
	return nil
}

func crossUsage() {
	fmt.Fprint(os.Stderr, `usage: wintomac cross -out <path> [flags]

Builds a darwin Mach-O binary with cgo enabled (LDFLAGS / ObjC / Cocoa) on a
non-darwin host, using clang + ld64.lld from LLVM and a macOS SDK.

flags:
`)
	flag.PrintDefaults()
}

func runCross(args []string) int {
	fs := flag.NewFlagSet("wintomac cross", flag.ExitOnError)
	var (
		repo    = fs.String("repo", ".", "Go module directory to build")
		pkg     = fs.String("pkg", ".", "package pattern inside -repo")
		out     = fs.String("out", "", "output file (required)")
		arch    = fs.String("arch", "arm64", "target arch: arm64 or amd64")
		tags    = fs.String("tags", "", "build tags, e.g. desktop,production")
		minVer  = fs.String("min", "11.0", "minimum macOS version")
		llvmBin = fs.String("llvm", os.Getenv("WINTOMAC_LLVM_BIN"), "LLVM bin directory (default: $WINTOMAC_LLVM_BIN or clang on PATH)")
		sdk     = fs.String("sdk", os.Getenv("WINTOMAC_SDK"), "macOS SDK path (default: $WINTOMAC_SDK)")
		extraLD = fs.String("ldflags", "", "extra flags appended inside -ldflags")
		noShim  = fs.Bool("no-shim", false, "do not link the __isPlatformVersionAtLeast shim")
		verbose = fs.Bool("v", false, "print the go build command")
		timeout = fs.Duration("timeout", 30*time.Minute, "build timeout")
		fw      frameworksFlag
	)
	fs.Var(&fw, "framework", "extra framework to link; repeatable or comma-separated (default: Cocoa,Foundation)")
	fs.Usage = crossUsage
	_ = fs.Parse(args)

	if *out == "" {
		fmt.Fprintln(os.Stderr, "wintomac cross: -out is required")
		crossUsage()
		return 2
	}
	switch *arch {
	case "arm64", "amd64":
	default:
		fmt.Fprintf(os.Stderr, "wintomac cross: unsupported -arch %q (want arm64 or amd64)\n", *arch)
		return 2
	}

	tc := crossbuild.Toolchain{LLVMBin: *llvmBin, SDK: *sdk, Min: *minVer}
	if err := tc.Validate(); err != nil {
		fmt.Fprintf(os.Stderr, "wintomac cross: %v\n", err)
		fmt.Fprintln(os.Stderr, "hint: install LLVM (with ld64.lld) and a macOS SDK, then set")
		fmt.Fprintln(os.Stderr, "      WINTOMAC_LLVM_BIN=<llvm>/bin and WINTOMAC_SDK=<path>/MacOSX<ver>.sdk")
		return 1
	}

	started := time.Now()
	err := (&crossbuild.Options{
		Toolchain:    tc,
		Repo:         *repo,
		Pkg:          *pkg,
		Out:          *out,
		Arch:         *arch,
		Tags:         *tags,
		Frameworks:   fw,
		ExtraLDFlags: *extraLD,
		NoShim:       *noShim,
		Verbose:      *verbose,
		Timeout:      *timeout,
	}).Build()
	if err != nil {
		fmt.Fprintf(os.Stderr, "wintomac cross: %v\n", err)
		return 1
	}
	st, _ := os.Stat(*out)
	fmt.Printf("built %s (%d bytes, darwin/%s) in %s\n",
		*out, st.Size(), crossbuild.MachOArch(*arch), time.Since(started).Round(time.Second))
	return 0
}
