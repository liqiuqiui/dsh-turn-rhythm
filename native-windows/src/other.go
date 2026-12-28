//go:build !windows

package main

import "os"

// The helper only builds for Windows (WASAPI). This stub keeps
// `go vet ./...` and `go test ./...` working on other hosts, where the DSP
// tests in dsp_test.go run against the same code the Windows binary uses.
func main() {
	_ = emitJSON(errorMessage{
		E: "unsupported_platform",
		D: "turn-rhythm-tap is a Windows-only WASAPI loopback helper",
	})
	os.Exit(1)
}
