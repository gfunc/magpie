package agent

import (
	"os"
	"testing"

	"github.com/pelletier/go-toml/v2"

	"github.com/yetone/magpie/internal/settings"
)

// kimiTableEfforts is each [models."<name>"] table's default_effort in the
// config at path.
func kimiTableEfforts(t *testing.T, path string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Models map[string]map[string]any `toml:"models"`
	}
	if err := toml.Unmarshal(b, &c); err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	out := map[string]string{}
	for k, m := range c.Models {
		if e, ok := m["default_effort"].(string); ok {
			out[k] = e
		}
	}
	return out
}

// subagentLevelOn saves the subagent level for the test and clears every
// setting after it, so no other test's settings say one.
func subagentLevelOn(t *testing.T, level string) {
	t.Helper()
	if err := settings.Save(settings.Settings{SubagentLevel: level}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := settings.Save(settings.Settings{}); err != nil {
			t.Fatal(err)
		}
	})
}

// A subagent level puts each model of the pool at its nearest level at or
// above it, in its own table, and leaves the section empty: Kimi Code
// refuses a [secondary_model].default_effort one of the pool can't take,
// and a subagent with none reads its own table. wide (low, high) stops at
// high and deep (low, high, max) reaches max, from one pick.
func TestKimiSubagentLevelReachesEachPoolModelsUpperNearest(t *testing.T) {
	home, path := kimiPoolHome(t)
	a := kimiPooled(t, home, "magpie/think/wide", "magpie/think/deep")
	subagentLevelOn(t, "max")
	if err := a.Apply("effort", "max"); err != nil {
		t.Fatal(err)
	}
	if got := kimiSecEffort(t, path); got != "" {
		t.Fatalf("the section's default_effort: %q, want none so each subagent reads its own table", got)
	}
	efforts := kimiTableEfforts(t, path)
	if efforts["magpie/think/wide"] != "high" || efforts["magpie/think/deep"] != "max" {
		t.Fatalf("the pool's tables: %v, want wide at high and deep at max", efforts)
	}
}

// The upper nearest, not the nearest: a model with no level at or above
// the pick takes its own strongest.
func TestKimiSubagentLevelAboveAModelsTopTakesItsStrongest(t *testing.T) {
	home, path := kimiPoolHome(t)
	a := kimiPooled(t, home, "magpie/think/wide", "magpie/think/deep")
	subagentLevelOn(t, "xhigh")
	if err := a.Apply("effort", "high"); err != nil {
		t.Fatal(err)
	}
	efforts := kimiTableEfforts(t, path)
	if efforts["magpie/think/wide"] != "high" || efforts["magpie/think/deep"] != "max" {
		t.Fatalf("the pool's tables: %v, want both at their strongest, xhigh above wide's top", efforts)
	}
}

// A model magpie serves that is not in the pool keeps the level it would
// have without the subagent level: the pick is the subagents' alone.
func TestKimiSubagentLevelLeavesAModelOutsideThePool(t *testing.T) {
	home, path := kimiPoolHome(t)
	a := kimiPooled(t, home, "magpie/think/deep")
	subagentLevelOn(t, "max")
	if err := a.Apply("effort", "high"); err != nil {
		t.Fatal(err)
	}
	efforts := kimiTableEfforts(t, path)
	if efforts["magpie/think/deep"] != "max" {
		t.Fatalf("the pool's table: %v, want deep at max", efforts)
	}
	if efforts["magpie/think/wide"] != "high" {
		t.Fatalf("a model outside the pool: %v, want wide at its own default high, as with no subagent level", efforts)
	}
}

// Turning the level off puts the pool back: the section carries the pick
// again, and each table its own default.
func TestKimiSubagentLevelOffRestoresTheSection(t *testing.T) {
	home, path := kimiPoolHome(t)
	a := kimiPooled(t, home, "magpie/think/wide", "magpie/think/deep")
	subagentLevelOn(t, "max")
	if err := a.Apply("effort", "max"); err != nil {
		t.Fatal(err)
	}
	if err := settings.Save(settings.Settings{}); err != nil {
		t.Fatal(err)
	}
	if err := a.Apply("effort", "max"); err != nil {
		t.Fatal(err)
	}
	if got := kimiSecEffort(t, path); got != "high" {
		t.Fatalf("the section's default_effort: %q, want the pool's shared high again", got)
	}
	// each at its own default, as with no subagent level at all: the
	// fixture's models declare none, so magpie's own, high
	efforts := kimiTableEfforts(t, path)
	if efforts["magpie/think/deep"] != "high" || efforts["magpie/think/wide"] != "high" {
		t.Fatalf("the tables: %v, want each back at its own default, high", efforts)
	}
	if r := kimiWrote(path)["models.\"magpie/think/deep\""]["default_effort"]; r != "high" {
		t.Fatalf("the record still says the level's value: %v", kimiWrote(path))
	}
}

// The subagent level is set on its own, for the subagents, and the lead
// session's pick stays what the user picked for it.
func TestKimiSubagentLevelIsNotTheLeadPick(t *testing.T) {
	home, path := kimiPoolHome(t)
	a := kimiPooled(t, home, "magpie/think/wide", "magpie/think/deep")
	subagentLevelOn(t, "max")
	if err := a.Apply("effort", "low"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Thinking map[string]any `toml:"thinking"`
	}
	if err := toml.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	if c.Thinking["effort"] != "low" {
		t.Fatalf("the lead's pick: %v, want the low the user picked", c.Thinking)
	}
	if got := kimiTableEfforts(t, path)["magpie/think/deep"]; got != "max" {
		t.Fatalf("the pool's table: %q, want max from the subagent level, whatever the lead's pick", got)
	}
}
