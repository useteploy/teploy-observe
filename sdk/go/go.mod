module github.com/useteploy/teploy-observe/sdk/go

go 1.22

// The toolchain that builds and tests THIS module (local and CI). Consumers
// are unaffected - a dependency's toolchain line never applies to them -
// but govulncheck of the SDK reports the standard library it was built
// with, and 1.26.11 still carries reachable net/http fixes (security audit
// 2026-12, O-8). Keep it at the Go line the main module pins.
toolchain go1.26.12
