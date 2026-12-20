// Package hostile is the hostile-code corpus of arena plan P2.8 T35: servers that try each threat of the plan's
// threat model against the real launcher and sandbox, as root in a container, as a Flux node runs them. The program
// they run is cmd/hostile; the cases are in escape_test.go, TestEscape, one per threat (TM12, TM14, TM16, TM17,
// TM26 now; TM18–TM20 and TM23, the shared servers', come with T30). Each case fails if the threat succeeds.
//
// Fuzz targets of the same task: FuzzBundleRead (launcher/bundle) and FuzzDesiredState (launcher).
package hostile
