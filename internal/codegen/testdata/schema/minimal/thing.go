// Package schema is the smallest model the generator will accept: an
// identifier and one register, with no clocks, no sets, and no delete flag.
// It exists to keep the degenerate shapes compiling — a model with nothing to
// increment must not emit an unused local.
package schema

import "github.com/FelineStateMachine/allons/local"

// Thing is a single-register entity.
type Thing struct {
	ID    local.ID `local:"id"`
	Label string   `local:"lww"`
}
