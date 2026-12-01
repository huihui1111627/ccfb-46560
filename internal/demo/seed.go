// Package demo embeds the hand-written 虫草收购站 scenario used by the web
// UI's first load, the reset button and the engine-vs-reference demo check.
package demo

import _ "embed"

//go:embed seed.sql
var seedSQL string

// SQL returns the full demo script (multiple top-level statements).
func SQL() string { return seedSQL }
