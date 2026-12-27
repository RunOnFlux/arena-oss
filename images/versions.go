// Package images names the versions of the images this release goes with.
package images

import (
	_ "embed"
	"strings"
)

var (
	//go:embed agent/VERSION
	agent string
	//go:embed runtime-go/VERSION
	runtimeGo string
	//go:embed runtime/VERSION
	runtime string
)

// Agent is the agent's image version.
func Agent() string { return strings.TrimSpace(agent) }

// Runtime is the version of the fleet's runtime image, which runs Go and native servers.
func Runtime() string { return strings.TrimSpace(runtime) }

// RuntimeGo is the version of the Go runtime image, which the fleet's replaces.
func RuntimeGo() string { return strings.TrimSpace(runtimeGo) }
