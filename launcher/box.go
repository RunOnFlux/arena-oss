//go:build linux && !devlauncher

package launcher

import "github.com/runonflux/arena-oss/launcher/sandbox"

// The sandbox the launcher starts games in (D11, D27). The released launcher has only this one; arena-dev's is
// box_dev.go, built with the tag devlauncher (arena plan P2.8 D24), and devLauncher says which this binary is.
// entryOwner is who must own the entry and every folder above it in the volume: root, who the agent is.
var (
	boxKillUser    = sandbox.KillUser
	boxPrepare     = sandbox.PrepareVolume
	boxStart       = sandbox.Start
	boxSignalGroup = sandbox.SignalGroup
	boxClean       = sandbox.Clean
)

const devLauncher = false

var entryOwner = 0
