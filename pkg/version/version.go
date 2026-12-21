// Package version is the build version, set by the Makefile:
//
//	go build -ldflags "-X github.com/agent-sandbox/agent-sandbox/pkg/version.Version=2.0.0"
package version

// Version of this build ("dev" when not set).
var Version = "dev"
