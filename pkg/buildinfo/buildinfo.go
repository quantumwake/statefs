// Package buildinfo holds the version string every statefs binary can
// report at runtime, so an operator (or a client checking a version
// route) learns exactly which release tag a running process was built
// from, without guessing from an image tag or a deploy timestamp.
package buildinfo

import (
	"runtime/debug"
	"strings"
)

// modulePath is the statefs module. A binary of this repository has a
// main module of this path or of one of its children.
const modulePath = "github.com/quantumwake/statefs"

// Version is the release tag this binary was built from. It is set at
// image build time with:
//
//	-ldflags "-X github.com/quantumwake/statefs/pkg/buildinfo.Version=<tag>"
//
// A plain "go build" with no -ldflags (a local or untagged build) leaves
// it at "dev". In a composed release this is the composition. Clients
// compare it with min_clients.
var Version = "dev"

// StatefsVersion is the statefs module when a composed release stamps
// Version with its own number. The image build passes STATEFS_VERSION:
//
//	-ldflags "-X github.com/quantumwake/statefs/pkg/buildinfo.StatefsVersion=<tag>"
//
// Empty means the stamp was not set.
var StatefsVersion = ""

// Module is the version of this binary and the version of the statefs module.
type Module struct {
	Version string `json:"version"`
	Statefs string `json:"statefs"`
}

// Current is the pair a version route serves. In a build of this
// repository, with no StatefsVersion stamp, the two fields are equal.
func Current() Module {
	return Module{Version: Version, Statefs: Statefs()}
}

// Statefs is the version of the statefs module in this build.
// StatefsVersion is first. Then the dependency in the build information.
// Then Version, and only when this binary is a build of this repository
// and no other stamp is set. Empty means the version is not known.
func Statefs() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return statefsOf(nil, Version, StatefsVersion)
	}

	return statefsOf(info, Version, StatefsVersion)
}

func statefsOf(info *debug.BuildInfo, version, statefsVersion string) string {
	if statefsVersion != "" {
		return statefsVersion
	}

	if ver := statefsDep(info); ver != "" {
		return ver
	}

	if info != nil && (info.Main.Path == modulePath || strings.HasPrefix(info.Main.Path, modulePath+"/")) {
		return version
	}

	return ""
}

// statefsDep is the statefs module version recorded in the build
// information. A replace names the module that was linked. An empty
// version is not a release. "(devel)" is not a release. Neither is an
// answer.
func statefsDep(info *debug.BuildInfo) string {
	if info == nil {
		return ""
	}

	for _, d := range info.Deps {
		if d.Path != modulePath {
			continue
		}

		ver := d.Version
		if d.Replace != nil {
			ver = d.Replace.Version
		}

		if ver != "" && ver != "(devel)" {
			return ver
		}
	}

	return ""
}
