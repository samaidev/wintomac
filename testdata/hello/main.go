// hello is a tiny program used by the end-to-end test: it is cross-compiled
// with GOOS=darwin inside the test, then pushed through the full wintomac
// pipeline (sign -> bundle -> HFS+ -> DMG) and verified.
package main

func main() {
	println("hello from a darwin binary built by wintomac's e2e test")
}
