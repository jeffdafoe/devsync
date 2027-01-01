module devsync

// crypto/mldsa (the updater) is new in Go 1.27.
go 1.27.0

toolchain go1.27.5

require (
	github.com/davidmz/go-pageant v1.1.0
	github.com/jchv/go-webview2 v0.0.0-20260205173254-56598839c808
	github.com/pkg/sftp v1.13.13
	golang.org/x/crypto v0.62.0
	golang.org/x/sys v0.51.0
)

require (
	github.com/jchv/go-winloader v0.0.0-20250406163304-c1995be93bd1 // indirect
	github.com/kr/fs v0.1.0 // indirect
	golang.org/x/mod v0.44.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/telemetry v0.0.0-20261209163622-71384a4e5764 // indirect
	golang.org/x/tools v0.54.0 // indirect
	golang.org/x/vuln v1.11.0 // indirect
)

tool golang.org/x/vuln/cmd/govulncheck
