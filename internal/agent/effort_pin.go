package agent

import (
	"github.com/yetone/magpie/internal/catalog"
	"github.com/yetone/magpie/internal/settings"
)

// effortPinned says the pin is on: every model an agent runs, while magpie
// has taken it over, starts at the pin's thinking level whatever the agent
// or the user picked. The three takeover write paths (kimi's model tables,
// Codex's settle, Claude Code's effort field) each ask this before
// following a pick.
func effortPinned() bool { return settings.Shared().EffortPin != "" }

// effortPinLevel is the level the pin names, "" while it is off.
func effortPinLevel() string { return settings.Shared().EffortPin }

// effortPinIsHighest says the pin names each model's own strongest level
// rather than a level of its own.
func effortPinIsHighest() bool { return effortPinLevel() == settings.EffortPinHighest }

// subagentLevel is the level Kimi Code's subagents run at whatever the
// lead's pick is, "" while none is set.
func subagentLevel() string { return settings.Shared().SubagentLevel }

// tablesCarryTheSubagentLevel says each pool model's own table is written at
// a level of magpie's (the pin's nearest, or the subagent level's upper
// nearest), so [secondary_model].default_effort says nothing: one value for
// the whole pool could only pull a model off its table's level.
func tablesCarryTheSubagentLevel() bool { return effortPinned() || subagentLevel() != "" }

// pooledEffort is the default_effort a takeover writes in the table of a
// model that is in Kimi Code's subagent pool, while a subagent level is set:
// the model's own level nearest it that is not below it, its strongest when
// it has none that high. The pin's level for that model wins where the pin
// is on, as it does for every table. "" when no subagent level is set, the
// model is not in the pool, or the model offers no level EffortRank knows,
// and the table is written as it would be without one.
func pooledEffort(inPool bool, levels []string) string {
	if p := pinnedEffort(levels); p != "" {
		return p
	}
	want := subagentLevel()
	if want == "" || !inPool || kimiHighestEffort(levels) == "" {
		return ""
	}
	at := kimiEffortRank(want)
	best, bestAt := "", len(catalog.EffortRank)
	for _, l := range levels {
		i := kimiEffortRank(l)
		if i < at || i < 0 {
			continue
		}
		if i < bestAt {
			best, bestAt = l, i
		}
	}
	if best == "" {
		return kimiHighestEffort(levels)
	}
	return best
}

// pinnedEffort reports the effort a takeover should write for a model when
// the pin is on: the model's strongest offered level under "highest"; under
// a named level, the model's own level nearest it, a tie going up
// (catalog.NearestEffort), so a model with the level runs at it and one
// without at its upper nearest where it has one, else the one below. "" when
// the pin is off or the model offers none (nothing ranks — words
// catalog.EffortRank doesn't know, or "none" alone, which is thinking off
// rather than a level). Callers treat "" as "no pin", so a model with no
// rankable level keeps its own default rather than being written at a word
// it doesn't take.
func pinnedEffort(levels []string) string {
	pin := effortPinLevel()
	if pin == "" {
		return ""
	}
	if effortPinIsHighest() {
		return kimiHighestEffort(levels)
	}
	// NearestEffort gives want back when no level of the model's ranks, and
	// want is no word of the model's: no pin for a model with nothing to
	// place, which keeps its own default
	if kimiHighestEffort(levels) == "" {
		return ""
	}
	return catalog.NearestEffort(pin, levels)
}
