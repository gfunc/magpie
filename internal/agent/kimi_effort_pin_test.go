package agent

import (
	"path/filepath"
	"testing"

	"github.com/yetone/magpie/internal/catalog"
	"github.com/yetone/magpie/internal/edit"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/settings"
)

// The effort pin (settings' EffortPin, "highest") is the fork's ask that
// every model an agent runs starts at its own highest thinking level
// whatever the agent or the user picked. Kimi Code's write path is
// writeMagpie: with the pin on, the Agents-page pick stands down and every
// magpie-owned default_effort is the model's strongest level — deep
// (none/low/high) high, wide (low/medium/high) high — whether the pick is
// low, or there is none. On the pre-change code this fails: with no pick
// deep stayed high (the vendor/high fallback) but wide kept its vendor
// default medium, and with a low pick both sat at low.
func TestKimiEffortPinWritesTheHighest(t *testing.T) {
	home := keptEffortHome(t)
	path := filepath.Join(home, ".kimi-code", "config.toml")
	writeFile(t, path, "")
	pinOn(t)
	a := kimi(home)
	efforts := func() map[string]string {
		t.Helper()
		ms := readKimiTOML(t, path)["models"].(map[string]any)
		out := map[string]string{}
		for k, v := range ms {
			m, ok := v.(map[string]any)
			if !ok {
				continue
			}
			if e, ok := m["default_effort"].(string); ok {
				out[k] = e
			}
		}
		return out
	}
	// a takeover write with no pick at all ([thinking] empty): the pin
	// alone puts every model at its highest
	if err := a.Pick("model", "magpie/think/deep"); err != nil {
		t.Fatal(err)
	}
	if got := efforts(); got["magpie/think/deep"] != "high" || got["magpie/think/wide"] != "high" {
		t.Fatalf("pin on, no pick: %v", got)
	}
	// a pick below the model's top stands down to the same answer, and so
	// does the [thinking] pick the field's Set writes
	for _, pick := range []string{"low", "high"} {
		if err := a.Apply("effort", pick); err != nil {
			t.Fatal(err)
		}
		if got := efforts(); got["magpie/think/deep"] != "high" || got["magpie/think/wide"] != "high" {
			t.Fatalf("pin on, pick %q: %v", pick, got)
		}
	}
	// the pick itself is still written as picked ([thinking] is the user's
	// own control); only the tables' defaults are pinned
	if v, _ := edit.GetTOMLTable(path, "thinking"); v["effort"] != "high" {
		t.Fatalf("the pick was not kept as picked: %v", v)
	}
}

// The pin writes each table's own ceiling: even though the provider's
// live catalog lists ultra past max, upstream's AgentEfforts strips
// Codex-only ultra from Kimi's levels, so Kimi's own ceiling is max.
func TestKimiEffortPinTakesEachTablesOwnCeiling(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	t.Setenv("KIMI_SHARE_DIR", "")
	t.Setenv("KIMI_CODE_HOME", "")
	if err := provider.Save(provider.Provider{ID: "think", Name: "Think", Chat: "https://example.test/v1", Key: "k", Models: []string{"sol"}}); err != nil {
		t.Fatal(err)
	}
	if err := catalog.SaveLive("think", "https://example.test/v1", []catalog.Model{
		{ID: "sol", Efforts: []string{"low", "high", "max", "ultra"}, DefaultEffort: "high"},
	}); err != nil {
		t.Fatal(err)
	}
	pinOn(t)
	path := filepath.Join(home, ".kimi-code", "config.toml")
	writeFile(t, path, "")
	a := kimi(home)
	if err := a.Connect(); err != nil {
		t.Fatal(err)
	}
	ms := readKimiTOML(t, path)["models"].(map[string]any)
	var e any
	for _, v := range ms {
		if m, ok := v.(map[string]any); ok {
			e = m["default_effort"]
		}
	}
	if e != "max" {
		t.Fatalf("default_effort %v, want the table's own ceiling max", e)
	}
}

// A pin at a named level reaches Kimi Code's config through the same write
// path: every magpie model table's default_effort is the model's own level
// nearest the pin's, a tie going up, whatever the Agents-page pick says.
// The pool here is one of each shape: takes the level, has one above and
// none between, tops out below it, and floors above it. Read back from the
// file as Kimi reads it.
func TestKimiEffortPinWritesTheNamedLevelsNearest(t *testing.T) {
	home := keptEffortHome(t)
	if err := provider.Save(provider.Provider{ID: "mix", Name: "Mix", Chat: "https://example.test/v1", Key: "k", Models: []string{"has", "above", "below", "floor", "noneonly"}}); err != nil {
		t.Fatal(err)
	}
	if err := catalog.SaveLive("mix", "https://example.test/v1", []catalog.Model{
		{ID: "has", Efforts: []string{"low", "high", "xhigh"}},
		{ID: "above", Efforts: []string{"low", "medium", "max"}},
		{ID: "below", Efforts: []string{"low", "medium"}},
		{ID: "floor", Efforts: []string{"max", "ultra"}},
		{ID: "noneonly", Efforts: []string{"none"}},
	}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ".kimi-code", "config.toml")
	writeFile(t, path, "")
	pinAt(t, "xhigh")
	a := kimi(home)
	if err := a.Pick("model", "magpie/mix/has"); err != nil {
		t.Fatal(err)
	}
	// a pick below the pin's level stands down to it, as under "highest"
	if err := a.Apply("effort", "low"); err != nil {
		t.Fatal(err)
	}
	ms := readKimiTOML(t, path)["models"].(map[string]any)
	for model, want := range map[string]string{
		"has":      "xhigh",  // takes it
		"above":    "max",    // nothing between high and max: the upper nearest is max
		"below":    "medium", // tops out below: its strongest
		"floor":    "max",    // floors above: its lowest
		"noneonly": "",       // no level to place: no key, its own default
	} {
		m, ok := ms[`magpie/mix/`+model].(map[string]any)
		if !ok {
			t.Fatalf("%s has no table: %v", model, ms)
		}
		if got, _ := m["default_effort"].(string); got != want {
			t.Errorf("pin xhigh: %s's default_effort is %q, want %q", model, got, want)
		}
	}
	// the pin off puts every table back at the model's own default
	if err := settings.Save(settings.Settings{}); err != nil {
		t.Fatal(err)
	}
	if err := a.Sync(); err != nil {
		t.Fatal(err)
	}
	ms = readKimiTOML(t, path)["models"].(map[string]any)
	if m := ms[`magpie/mix/has`].(map[string]any); m["default_effort"] != "high" {
		t.Errorf("pin off: has's default_effort is %v, want its own default high", m["default_effort"])
	}
}
