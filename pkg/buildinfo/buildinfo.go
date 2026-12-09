// Package buildinfo holds the version string every statefs binary can
// report at runtime, so an operator (or a client checking a version
// route) learns exactly which release tag a running process was built
// from, without guessing from an image tag or a deploy timestamp.
package buildinfo

// Version is the release tag this binary was built from. It is set at
// image build time with:
//
//	-ldflags "-X github.com/quantumwake/statefs/pkg/buildinfo.Version=<tag>"
//
// A plain "go build" with no -ldflags (a local or untagged build) leaves
// it at "dev".
var Version = "dev"
