package main

// "wintomac sign" -- ad-hoc sign a bare darwin Mach-O executable.
//
//	wintomac sign -in dist/myapp-arm64 -id com.example.myapp
//	wintomac sign -in a.bin,universal.bin -id com.example.myapp
//
// Why this exists: Apple Silicon refuses to execute an arm64 Mach-O that
// carries no code signature at all (the kernel kills it with SIGKILL), so a
// cross-compiled binary needs at least an ad-hoc signature before shipping.
// Intel macOS is more forgiving but Gatekeeper still complains about unsigned
// downloads.
//
// This reuses the same CodeDirectory writer the .app bundling pipeline uses
// (ASN.1-free SuperBlob, hash type 2 = SHA-256, flags 0x2 = adhoc), building a
// "thin" signature with the Info.plist / CodeResources special slots left at
// zero, which is exactly what `codesign -s -` produces for a single file.

import (
	"flag"
	"fmt"
	"os"

	"github.com/samaidev/wintomac/codesign"
	"github.com/samaidev/wintomac/macho"
)

func signUsage() {
	fmt.Fprint(os.Stderr, `usage: wintomac sign -in <path> -id <identifier> [flags]

Ad-hoc signs a darwin Mach-O executable (thin or universal) in place, so it can
run on Apple Silicon without a Developer ID.

flags:
`)
	flag.PrintDefaults()
}

func runSign(args []string) int {
	fs := flag.NewFlagSet("wintomac sign", flag.ExitOnError)
	var (
		in      = fs.String("in", "", "darwin Mach-O executable to sign (required)")
		ident   = fs.String("id", "", "code signing identifier, e.g. com.example.mytool (required)")
		out     = fs.String("out", "", "output path (default: overwrite -in)")
		verbose = fs.Bool("v", false, "print signature size changes")
	)
	fs.Usage = signUsage
	_ = fs.Parse(args)

	if *in == "" || *ident == "" {
		fmt.Fprintln(os.Stderr, "wintomac sign: -in and -id are required")
		signUsage()
		return 2
	}

	data, err := os.ReadFile(*in)
	if err != nil {
		fmt.Fprintf(os.Stderr, "wintomac sign: read %s: %v\n", *in, err)
		return 1
	}
	// Split, not Parse: Parse only understands thin images, and every
	// universal binary (0xcafebabe container) would be rejected here even
	// though codesign.SignSlots handles them fine.
	if _, err := macho.Split(data); err != nil {
		fmt.Fprintf(os.Stderr, "wintomac sign: %s is not a Mach-O image: %v\n", *in, err)
		return 1
	}

	signed, err := codesign.Sign(data, *ident)
	if err != nil {
		fmt.Fprintf(os.Stderr, "wintomac sign: %s: %v\n", *in, err)
		return 1
	}
	if _, err := macho.Split(signed); err != nil {
		fmt.Fprintf(os.Stderr, "wintomac sign: self-check failed, refusing to write: %v\n", err)
		return 1
	}

	dst := *out
	if dst == "" {
		dst = *in
	}
	if err := os.WriteFile(dst, signed, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "wintomac sign: write %s: %v\n", dst, err)
		return 1
	}
	if *verbose {
		fmt.Printf("[sign] %s: adhoc %q, %d -> %d bytes\n", dst, *ident, len(data), len(signed))
	}
	return 0
}
