// Package buildinfo holds the version stamped into both binaries at build
// time. The server and the agents will compare it when they connect (R20 in
// docs/PLAN.md), so both sides read it from here.
package buildinfo

// Version is set with
// -ldflags "-X github.com/dor1a/mizusaki/internal/buildinfo.Version=...".
var Version = "dev"
