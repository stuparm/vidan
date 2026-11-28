// Package skills holds the example skills. vidan init installs review-general
// from here into a new skills directory.
package skills

import "embed"

// Starter holds the skill vidan init installs, review-general, under its own
// directory name.
//
//go:embed review-general
var Starter embed.FS
