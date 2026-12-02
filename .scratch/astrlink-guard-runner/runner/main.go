// Command runner is stage 2 of the AstrLink Guard second-layer eval (issue 133).
//
// It loads the pinned AstrLink Guard int8 model through Magpie's real
// internal/pii/guard (guard.Load + Model.Find) and runs it over the frozen
// corpus that stage 1 exported from the gollm worktree. It writes, per snippet,
// the spans the model found on two text surfaces (rules_text: what the rule
// layer scans; raw: the whole request body) and the model's own 100KB latency
// samples. It computes no metrics: stage 3 (merge.go, gollm side) joins this
// with the rule decisions so detection, blocking, masking and restoration stay
// distinct and every number has one definition.
//
// Model files are verified by sha256 before Load; a mismatch aborts the run.
package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/yetone/magpie/internal/pii/guard"
)

const (
	revision    = "7216b6a3b897ef903d4b1ba367ae6fb95b0fa5e4"
	threshold   = 0.8 // guard.MinScore: the publisher default the proxy keeps spans at
	baseURL     = "https://huggingface.co/QuantumNous/astrlink-guard/resolve/" + revision + "/int8/"
	latRepeats  = 30 // per 100KB class; the online gate is p95, so n >= 20
	latWarmup   = 3  // per class, untimed: the first read of a length pays lazy init
	latSize     = 100 * 1024
	offlineFlag = "-stage2-offline"
)

var pinned = map[string]struct {
	size int64
	sha  string
}{
	"model_int8.onnx":      {330781, "0a070d3113615e33ba3b84d6bd486f663a377c04c4b056e7381732179f51832a"},
	"model_int8.onnx_data": {37124608, "0ba34216ceead01e0ae2dfd8e46d52b67e7aee80b04f722d9b758613a91c0067"},
	"tokenizer.json":       {1502881, "0cf3b235ef125658015a6c8026a5fe6f28088bf825101a990ec18a10200feef4"},
}

// CorpusRecord mirrors stage 1's corpus.jsonl.
type CorpusRecord struct {
	ID       string  `json:"id"`
	Family   string  `json:"family"`
	Lang     string  `json:"lang"`
	Positive bool    `json:"positive"`
	Spans    [][]int `json:"spans"`
	Kind     string  `json:"kind"`
	Text     string  `json:"text"`
}

// RulesRecord mirrors stage 1's baseline_rules.jsonl.
type RulesRecord struct {
	ID           string            `json:"id"`
	RulesText    string            `json:"rules_text"`
	RulesBlock   bool              `json:"rules_block"`
	MaskAction   string            `json:"mask_action"`
	Masked       string            `json:"masked_body"`
	Placeholders map[string]string `json:"placeholders"`
}

// SpanOut is one model span in the stage 2 output: byte offsets into Surface,
// the model label, and the probability at Floor (0.5) — stage 3 applies the
// 0.8 threshold.
type SpanOut struct {
	Start int     `json:"start"`
	End   int     `json:"end"`
	Label string  `json:"label"`
	Score float64 `json:"score"`
}

// ModelRecord is the model's output for one snippet. Spans are at Floor (0.5)
// so stage 3 can show what the 0.8 threshold drops.
type ModelRecord struct {
	ID           string    `json:"id"`
	RulesTextLen int       `json:"rules_text_len"`
	RawLen       int       `json:"raw_len"`
	RulesSpans   []SpanOut `json:"rules_spans"`
	RawSpans     []SpanOut `json:"raw_spans"`
	FindRulesMS  float64   `json:"find_rules_ms"`
	FindRawMS    float64   `json:"find_raw_ms"`
}

type Config struct {
	In, Out, ModelDir string
	Offline           bool
	Latency           bool
}

func main() {
	cfg := Config{In: flag("-in"), Out: flag("-out"), ModelDir: flag("-model"), Offline: hasFlag(offlineFlag)}
	cfg.Latency = !hasFlag("-no-latency")
	if cfg.In == "" || cfg.Out == "" || cfg.ModelDir == "" {
		fatalf("usage: runner -in <stage1 results dir> -out <stage2 results dir> -model <int8 dir> [%s] [-fragments] [-no-latency]", offlineFlag)
	}
	if err := os.MkdirAll(cfg.Out, 0o755); err != nil {
		fatalf("mkdir out: %v", err)
	}
	if cfg.Offline {
		if err := runOffline(cfg); err != nil {
			fatalf("offline: %v", err)
		}
		return
	}
	if err := verifyModel(cfg.ModelDir); err != nil {
		fatalf("model verification failed, refusing to run: %v", err)
	}
	if hasFlag("-fragments") {
		if err := runFragments(cfg); err != nil {
			fatalf("fragments: %v", err)
		}
		return
	}
	if err := runOnline(cfg); err != nil {
		fatalf("online: %v", err)
	}
}

// runFragments scans each half of a split secret as its own text, the way a
// chunked request arrives: every fragment_boundaries snippet is cut two bytes
// into its labeled span (the baseline's cut) and Find runs on left and right
// alone. Output is fragment_spans.jsonl, keyed id/left and id/right.
func runFragments(cfg Config) error {
	records, _, err := readInputs(cfg.In)
	if err != nil {
		return err
	}
	m, err := loadModel(cfg.ModelDir)
	if err != nil {
		return fmt.Errorf("guard.Load: %w", err)
	}
	out, err := os.Create(filepath.Join(cfg.Out, "fragment_spans.jsonl"))
	if err != nil {
		return err
	}
	w := bufio.NewWriter(out)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	n := 0
	for _, rec := range records {
		if rec.Family != "fragment_boundaries" || len(rec.Spans) != 1 {
			continue
		}
		cut := rec.Spans[0][0] + 2
		for _, side := range []struct {
			name, text string
			off        int
		}{
			{"left", rec.Text[:cut], 0},
			{"right", rec.Text[cut:], cut},
		} {
			if err := enc.Encode(FragmentOut{ID: rec.ID, Side: side.name, Offset: side.off, Spans: toSpans(m.Find(side.text))}); err != nil {
				return err
			}
			n++
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	fmt.Printf("fragments: %d halves scanned\n", n)
	return nil
}

// FragmentOut is one scanned half.
type FragmentOut struct {
	ID     string    `json:"id"`
	Side   string    `json:"side"`
	Offset int       `json:"offset_in_original"`
	Spans  []SpanOut `json:"spans"`
}

func flag(name string) string {
	for i, a := range os.Args[1:] {
		if a == name && i+1 < len(os.Args[1:]) {
			return os.Args[i+2]
		}
	}
	return ""
}

func hasFlag(name string) bool {
	for _, a := range os.Args[1:] {
		if a == name {
			return true
		}
	}
	return false
}

func verifyModel(dir string) error {
	for name, p := range pinned {
		path := filepath.Join(dir, name)
		f, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		st, err := f.Stat()
		if err != nil {
			f.Close()
			return err
		}
		if st.Size() != p.size {
			f.Close()
			return fmt.Errorf("%s: size %d, pinned %d", name, st.Size(), p.size)
		}
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			f.Close()
			return err
		}
		f.Close()
		got := hex.EncodeToString(h.Sum(nil))
		if got != p.sha {
			return fmt.Errorf("%s: sha256 %s, pinned %s", name, got, p.sha)
		}
	}
	return nil
}

// loadModel is the one place the model is opened; a var so the offline path
// and tests can stand in for it.
var loadModel = func(dir string) (finder, error) {
	m, err := guard.Load(dir)
	if err != nil {
		return nil, err
	}
	return m, nil
}

type finder interface {
	Find(text string) []guard.Span
}

type backender interface {
	Backend() (via, device string, err error)
}

func runOnline(cfg Config) error {
	records, rules, err := readInputs(cfg.In)
	if err != nil {
		return err
	}
	t0 := time.Now()
	m, err := loadModel(cfg.ModelDir)
	if err != nil {
		return fmt.Errorf("guard.Load: %w", err)
	}
	loadMS := float64(time.Since(t0).Microseconds()) / 1000

	man := Manifest{
		Revision: revision, BaseURL: baseURL, Threshold: threshold,
		Files: filesVerified(), LoadMS: loadMS, GoVersion: runtime.Version(),
		GoArch: runtime.GOARCH, GoOS: runtime.GOOS, NCPU: runtime.NumCPU(),
		Cores: guard.Cores(), Floor: guard.Floor, Offline: false, Latency: cfg.Latency,
		MagpieCommit: gitCommit(),
	}
	if b, ok := m.(backender); ok {
		man.BackendVia, man.BackendDevice, man.BackendErr = nilIfEmpty(b.Backend())
	}
	man.Host = hostInfo()

	out, err := os.Create(filepath.Join(cfg.Out, "model_spans.jsonl"))
	if err != nil {
		return err
	}
	w := bufio.NewWriter(out)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for i := range records {
		rec := &records[i]
		mr := ModelRecord{ID: rec.ID, RulesSpans: []SpanOut{}, RawSpans: []SpanOut{}}
		if rt := rules[rec.ID].RulesText; rt != "" {
			mr.RulesTextLen = len(rt)
			s := time.Now()
			mr.RulesSpans = toSpans(m.Find(rt))
			mr.FindRulesMS = ms(time.Since(s))
		}
		if rec.Text != "" {
			mr.RawLen = len(rec.Text)
			s := time.Now()
			mr.RawSpans = toSpans(m.Find(rec.Text))
			mr.FindRawMS = ms(time.Since(s))
		}
		if err := enc.Encode(mr); err != nil {
			return err
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}

	if cfg.Latency {
		lat, err := measureLatency(m, cfg.Out)
		if err != nil {
			return err
		}
		man.LatencySamples = lat.Pooled.N
		if err := writeJSON(filepath.Join(cfg.Out, "latency_100kb.json"), lat); err != nil {
			return err
		}
	}
	return writeJSON(filepath.Join(cfg.Out, "model_manifest.json"), man)
}

func gitCommit() string {
	out, err := exec.Command("git", "rev-parse", "HEAD").Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}

// runOffline is the model-unavailable simulation: the same corpus, no model.
// Every snippet gets zero spans, which is what the proxy sees when Load or
// Find fails and the layer is skipped; stage 3 shows rules_only then equals
// the baseline. It is also the shape a caller gets when the model is not
// installed, so a deployment without the weights never blocks or masks less
// than the rules alone did, and never passes plaintext the rules blocked.
func runOffline(cfg Config) error {
	records, _, err := readInputs(cfg.In)
	if err != nil {
		return err
	}
	out, err := os.Create(filepath.Join(cfg.Out, "model_spans.jsonl"))
	if err != nil {
		return err
	}
	w := bufio.NewWriter(out)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for i := range records {
		if err := enc.Encode(ModelRecord{ID: records[i].ID, RulesSpans: []SpanOut{}, RawSpans: []SpanOut{}}); err != nil {
			return err
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	man := Manifest{
		Revision: revision, BaseURL: baseURL, Threshold: threshold,
		GoVersion: runtime.Version(), GoArch: runtime.GOARCH, GoOS: runtime.GOOS,
		NCPU: runtime.NumCPU(), Cores: guard.Cores(), Floor: guard.Floor,
		Offline: true, Latency: false, LoadMS: 0, MagpieCommit: gitCommit(),
		BackendErr: strPtr("model unavailable (simulated): guard.Load not called, every Find returned no spans"),
	}
	man.Host = hostInfo()
	return writeJSON(filepath.Join(cfg.Out, "model_manifest.json"), man)
}

func nilIfEmpty(via, device string, err error) (*string, *string, *string) {
	var v, d *string
	if via != "" {
		v = &via
	}
	if device != "" {
		d = &device
	}
	var e *string
	if err != nil {
		e = strPtr(err.Error())
	}
	return v, d, e
}

func strPtr(s string) *string { return &s }

func filesVerified() []FileVerif {
	names := make([]string, 0, len(pinned))
	for n := range pinned {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]FileVerif, 0, len(names))
	for _, n := range names {
		out = append(out, FileVerif{Name: n, Size: pinned[n].size, SHA256: pinned[n].sha, Verified: true})
	}
	return out
}

func toSpans(in []guard.Span) []SpanOut {
	if len(in) == 0 {
		return []SpanOut{}
	}
	out := make([]SpanOut, 0, len(in))
	for _, s := range in {
		out = append(out, SpanOut{Start: s.Start, End: s.End, Label: s.Label, Score: float64(float32(s.Score))})
	}
	return out
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func readInputs(in string) ([]CorpusRecord, map[string]RulesRecord, error) {
	var records []CorpusRecord
	if err := readJSONL(filepath.Join(in, "corpus.jsonl"), func(b []byte) error {
		var r CorpusRecord
		if err := json.Unmarshal(b, &r); err != nil {
			return err
		}
		records = append(records, r)
		return nil
	}); err != nil {
		return nil, nil, fmt.Errorf("corpus.jsonl: %w", err)
	}
	rules := map[string]RulesRecord{}
	if err := readJSONL(filepath.Join(in, "baseline_rules.jsonl"), func(b []byte) error {
		var r RulesRecord
		if err := json.Unmarshal(b, &r); err != nil {
			return err
		}
		rules[r.ID] = r
		return nil
	}); err != nil {
		return nil, nil, fmt.Errorf("baseline_rules.jsonl: %w", err)
	}
	if len(rules) != len(records) {
		return nil, nil, fmt.Errorf("%d corpus records, %d rule records", len(records), len(rules))
	}
	return records, rules, nil
}

func readJSONL(path string, fn func([]byte) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for sc.Scan() {
		if err := fn(sc.Bytes()); err != nil {
			return err
		}
	}
	return sc.Err()
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

func fatalf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "stage2 failed: "+format+"\n", a...)
	os.Exit(1)
}

// hostInfo is the machine the latency numbers came from.
func hostInfo() HostInfo {
	h := HostInfo{NCPU: runtime.NumCPU(), GOMAXPROCS: runtime.GOMAXPROCS(0)}
	if b, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "model name") {
				h.CPUModel = strings.TrimSpace(strings.SplitN(line, ":", 2)[1])
				break
			}
		}
	}
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		h.Loadavg = strings.TrimSpace(string(b))
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "MemAvailable") {
				h.MemAvailable = strings.TrimSpace(strings.SplitN(line, ":", 2)[1])
				break
			}
		}
	}
	return h
}
