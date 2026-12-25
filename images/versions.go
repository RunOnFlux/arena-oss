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
)

// Agent is the agent's image version.
func Agent() string { return strings.TrimSpace(agent) }

// RuntimeGo is the Go runtime's image version.
func RuntimeGo() string { return strings.TrimSpace(runtimeGo) }
