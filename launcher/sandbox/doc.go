// Package sandbox is how the launcher starts studio code on a runtime image (arena plan P2.8 D11): the same on every
// runtime and on own and shared pools, and made inside the container, because FluxOS gives a container no more than
// Docker's defaults and we cannot pass Docker options (P2.8 F18).
//
// Start runs the launcher's own binary again as a short second stage (Init must be the first thing main does).
// The second stage, still root, applies in order: resource limits (processes, open files, no core files); the
// game first in line for the kernel's out-of-memory killer; every capability dropped from the bounding set, the
// securebits locked so root regains nothing; no supplementary groups, then the tenancy's group and user; the
// inheritable and ambient sets cleared; no-new-privileges; Landlock where the kernel has it, confining writes to
// the game's folders; a system-call filter over Docker's own (filter_linux.go). It then reads its own state back
// from /proc and executes the game only if every part holds; otherwise it reports which part failed and exits, and
// Start returns that as an error: the launcher never runs code without the sandbox (D11, D24).
//
// KillUser ends every process of a tenancy's user, wherever it is in the process tree (D10, D11).
//
// The package is Linux and amd64 only: runtime images are linux/amd64 (P1.1 F46).
package sandbox
