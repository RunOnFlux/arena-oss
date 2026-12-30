// Package examples holds the files of the examples that a template starts a game from (package templates), so that there is
// one copy of them: the example that is tested and played here.
package examples

import "embed"

// Files are parts of the web game, and the Web SDK as `make gen` compiles it into a page.
//
//go:embed web-game/game web-game/wire web-game/web web-game/bot coins/page/sdk
var Files embed.FS
