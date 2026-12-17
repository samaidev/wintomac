/*
 * availability_shim.c -- darwin compiler-rt builtins that the LLVM Windows
 * distribution does not ship.
 *
 * Problem: clang emits calls to __isPlatformVersionAtLeast for
 * @available / API_AVAILABLE checks whenever the SDK headers are newer than the
 * deployment target (SDK 26.1 vs -mmacosx-version-min 11.0 is the common case).
 * Apple's compiler-rt provides that symbol in libclang_rt.osx.a; LLVM's Windows
 * release only carries x86_64-windows builtins, so linking fails with
 *
 *   ld64.lld: error: undefined symbol: __isPlatformVersionAtLeast
 *
 * Any reasonably modern ObjC code hits this -- Wails/WebKit apps do, plain
 * status-bar shims such as fyne.io/systray do not.
 *
 * Fix: implement it the way the runtime would -- read kern.osproductversion and
 * compare. platform 1 is macOS; other platforms are outside this binary's
 * scope and are answered "available" so no feature gets disabled by accident.
 *
 * The definition is weak on purpose: Go repeats CGO_LDFLAGS once per cgo
 * package on the final link line, so this object shows up several times and a
 * strong symbol would be a duplicate-symbol error.
 */

#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <sys/sysctl.h>

#define PLATFORM_MACOS 1

static int os_version(uint32_t *major, uint32_t *minor, uint32_t *patch) {
    size_t len = 0;
    if (sysctlbyname("kern.osproductversion", NULL, &len, NULL, 0) != 0 || len == 0) {
        return -1;
    }
    char *buf = (char *)malloc(len + 1);
    if (!buf) {
        return -1;
    }
    if (sysctlbyname("kern.osproductversion", buf, &len, NULL, 0) != 0) {
        free(buf);
        return -1;
    }
    buf[len] = 0;
    unsigned a = 0, b = 0, c = 0;
    int n = sscanf(buf, "%u.%u.%u", &a, &b, &c);
    free(buf);
    if (n < 1) {
        return -1;
    }
    *major = a;
    *minor = b;
    *patch = c;
    return 0;
}

__attribute__((weak))
int __isPlatformVersionAtLeast(uint32_t platform, uint32_t major,
                               uint32_t minor, uint32_t patch) {
    if (platform != PLATFORM_MACOS) {
        return 1;
    }
    uint32_t a = 0, b = 0, c = 0;
    if (os_version(&a, &b, &c) != 0) {
        /* Cannot read the version: assume satisfied rather than disable features. */
        return 1;
    }
    if (a != major) {
        return a > major;
    }
    if (b != minor) {
        return b > minor;
    }
    return c >= patch;
}
