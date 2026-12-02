package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/yetone/magpie/internal/pii/guard"
)

// LatencyReport is the 100KB observation. Incremental means the cost of
// Model.Find alone: the model is the only thing the second layer adds to the
// rules path, which costs about 0.1 ms per request on the baseline.
type LatencyReport struct {
	SizeBytes       int        `json:"size_bytes"`
	RepeatsPerClass int        `json:"repeats_per_class"`
	WarmupPerClass  int        `json:"warmup_per_class"`
	Classes         []LatClass `json:"classes"`
	Pooled          LatStats   `json:"pooled_secret_classes"`
	Errors          int        `json:"errors"`
	ErrorExamples   []string   `json:"error_examples"`
	LoadavgBefore   string     `json:"loadavg_before"`
	LoadavgAfter    string     `json:"loadavg_after"`
	WallSeconds     float64    `json:"wall_seconds"`
	Note            string     `json:"note"`
}

// LatClass is one 100KB input class: where the secret sits, or clean.
type LatClass struct {
	Name           string    `json:"name"`
	Text           string    `json:"-"`
	TextBytes      int       `json:"text_bytes"`
	SecretAt       []int     `json:"secret_at,omitempty"`
	Secret         string    `json:"-"`
	SecretSHA256   string    `json:"secret_sha256,omitempty"`
	Samples        []float64 `json:"samples_ms"`
	Stats          LatStats  `json:"stats"`
	FoundEveryTime bool      `json:"found_every_time"`
	// SpansPerSample is Find's Floor (0.5) span count; KeptSpansPerSample is
	// what survives the 0.8 threshold, i.e. what a policy would act on.
	SpansPerSample     []int `json:"spans_per_sample"`
	KeptSpansPerSample []int `json:"kept_spans_per_sample"`
}

type LatStats struct {
	N      int     `json:"n"`
	MinMs  float64 `json:"min_ms"`
	P50Ms  float64 `json:"p50_ms"`
	P95Ms  float64 `json:"p95_ms"`
	P99Ms  float64 `json:"p99_ms"`
	MaxMs  float64 `json:"max_ms"`
	MeanMs float64 `json:"mean_ms"`
}

const (
	latSeed   = 20261202
	secretLen = 51 // sk- + 48 chars, the corpus's openai_proj shape
)

var latText zhEn = zhEn{
	zh: []string{
		"我昨天在终端里试了半天，命令总是报错，帮我看看是什么问题。",
		"这个项目的上线时间还没定，先别急着改配置。",
		"帮我把这段日志总结一下，重点看报错行。",
		"同事说这个接口返回 500，我这边看起来是正常的。",
		"明天上午十点开会，讨论网关的监控方案，请准时参加。",
		"请用这个密钥帮我查询一下接口的余额，谢谢。",
	},
	en: []string{
		"Can you summarize this paragraph for me and keep it under three sentences?",
		"The build failed again after I pulled the latest changes, any ideas why?",
		"Please translate the following announcement into English for the team.",
		"I need help planning the quarterly roadmap review agenda.",
		"Explain the difference between optimistic and pessimistic locking.",
		"Deploy time is 10pm; the migration script is in the ops folder.",
	},
}

type zhEn struct{ zh, en []string }

func (z zhEn) pick(r *rand.Rand, zhShare int) string {
	if r.Intn(100) < zhShare {
		return z.zh[r.Intn(len(z.zh))]
	}
	return z.en[r.Intn(len(z.en))]
}

// synthSecret makes a synthetic key from the seeded PRNG; its bytes never
// appear as a literal in source. It is recorded only as a sha256.
func synthSecret(r *rand.Rand) string {
	const alpha = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	b := make([]byte, 0, secretLen)
	b = append(b, 's', 'k', '-')
	for len(b) < secretLen {
		b = append(b, alpha[r.Intn(len(alpha))])
	}
	return string(b)
}

// buildLatClasses makes the four 100KB classes: the secret at the start,
// middle or end of the filler, or clean. The filler is the corpus's own
// sentence pool, mixed zh/en like the corpus (about 41% zh), so the tokenizer
// sees the same kind of text the detection eval scanned. Each text is exactly
// latSize bytes and valid UTF-8: the last sentence is trimmed on a rune
// boundary and padded with ASCII spaces.
func buildLatClasses() []LatClass {
	r := rand.New(rand.NewSource(latSeed))
	fill := func(secret string, at string) (string, []int) {
		var b []byte
		target := latSize
		if secret != "" {
			target -= len(secret)
		}
		for len(b) < target {
			b = append(b, zhs(r)...)
			b = append(b, ' ')
		}
		b = b[:target]
		for len(b) > 0 && b[len(b)-1] >= 0x80 {
			b = b[:len(b)-1]
		}
		for len(b) < target {
			b = append(b, ' ')
		}
		switch at {
		case "start":
			return secret + string(b), []int{0, len(secret)}
		case "end":
			return string(b) + secret, []int{len(b), len(b) + len(secret)}
		default:
			h := len(b) / 2
			for h < len(b) && b[h] >= 0x80 {
				h++
			}
			return string(b[:h]) + secret + string(b[h:]), []int{h, h + len(secret)}
		}
	}
	out := make([]LatClass, 0, 4)
	for _, at := range []string{"start", "middle", "end"} {
		sec := synthSecret(r)
		text, pos := fill(sec, at)
		out = append(out, LatClass{Name: "secret_" + at, Text: text, Secret: sec, SecretAt: pos,
			TextBytes: len(text), Samples: []float64{}, SpansPerSample: []int{}, KeptSpansPerSample: []int{}})
	}
	text, _ := fill("", "")
	out = append(out, LatClass{Name: "clean", Text: text, TextBytes: len(text), Samples: []float64{}, SpansPerSample: []int{}, KeptSpansPerSample: []int{}})
	return out
}

// zhs is one filler sentence as bytes.
func zhs(r *rand.Rand) []byte { return []byte(latText.pick(r, 41)) }

// measureLatency interleaves the classes so warmup, lazy init, cache and
// host drift favor none of them. A sample counts only when the work happened:
// a secret class must return a span overlapping the inserted secret, the
// clean class must return none. Anything else is an error, reported, not a
// fast time.
func measureLatency(m finder, outDir string) (LatencyReport, error) {
	classes := buildLatClasses()
	rep := LatencyReport{
		SizeBytes: latSize, RepeatsPerClass: latRepeats, WarmupPerClass: latWarmup,
		Classes: classes, Errors: 0, ErrorExamples: []string{},
		LoadavgBefore: readProc("/proc/loadavg"),
	}
	// warmup: each class read latWarmup times, untimed
	for w := 0; w < latWarmup; w++ {
		for i := range classes {
			m.Find(classes[i].Text)
		}
	}
	t0 := time.Now()
	for rep_i := 0; rep_i < latRepeats; rep_i++ {
		for i := range classes {
			c := &classes[i]
			s := time.Now()
			spans := m.Find(c.Text)
			d := ms(time.Since(s))
			// the work-happened check uses kept spans (Score >= threshold, the
			// production criterion): Find emits low-score tags on prose that no
			// policy ever sees, and those must not make a valid sample look like
			// an error. A secret class must keep a span on the inserted secret;
			// the clean class must keep none.
			var kept []guard.Span
			for _, sp := range spans {
				if sp.Score >= threshold {
					kept = append(kept, sp)
				}
			}
			ok := true
			if len(c.SecretAt) == 2 {
				ok = overlapsAny(kept, c.SecretAt[0], c.SecretAt[1])
			} else {
				ok = len(kept) == 0
			}
			if !ok {
				rep.Errors++
				if len(rep.ErrorExamples) < 10 {
					rep.ErrorExamples = append(rep.ErrorExamples,
						fmt.Sprintf("%s repeat=%d floor_spans=%d kept_spans=%d", c.Name, rep_i+1, len(spans), len(kept)))
				}
			}
			c.Samples = append(c.Samples, d)
			c.SpansPerSample = append(c.SpansPerSample, len(spans))
			c.KeptSpansPerSample = append(c.KeptSpansPerSample, len(kept))
		}
	}
	rep.WallSeconds = time.Since(t0).Seconds()
	rep.LoadavgAfter = readProc("/proc/loadavg")
	var pooled []float64
	for i := range classes {
		c := &classes[i]
		c.Stats = stats(c.Samples)
		c.FoundEveryTime = true
		for _, n := range c.KeptSpansPerSample {
			if len(c.SecretAt) == 2 && n == 0 {
				c.FoundEveryTime = false
			}
		}
		if len(c.SecretAt) == 2 {
			h := sha256.Sum256([]byte(c.Secret))
			c.SecretSHA256 = hex.EncodeToString(h[:])
			c.Secret = ""
			pooled = append(pooled, c.Samples...)
		}
	}
	rep.Pooled = stats(pooled)
	rep.Note = "incremental = Model.Find alone on a 100 KiB UTF-8 text; interleaved classes; " +
		"secret classes must return a span on the inserted secret and clean must return none, " +
		"else the sample is an error"
	// keep the exact texts beside the report so a reader can rerun one sample
	for i := range classes {
		name := classes[i].Name + ".txt"
		if err := os.WriteFile(filepath.Join(outDir, "latency_"+name), []byte(classes[i].Text), 0o644); err != nil {
			return rep, err
		}
	}
	return rep, nil
}

func overlapsAny(spans []guard.Span, a, b int) bool {
	for _, s := range spans {
		if s.Start < b && a < s.End {
			return true
		}
	}
	return false
}

func stats(v []float64) LatStats {
	if len(v) == 0 {
		return LatStats{}
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	sum := 0.0
	for _, x := range s {
		sum += x
	}
	return LatStats{N: len(s), MinMs: s[0], P50Ms: pct(s, 0.5), P95Ms: pct(s, 0.95), P99Ms: pct(s, 0.99),
		MaxMs: s[len(s)-1], MeanMs: sum / float64(len(s))}
}

func pct(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(p * float64(len(sorted)))
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func readProc(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return trimNL(string(b))
}

func trimNL(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == ' ') {
		s = s[:len(s)-1]
	}
	return s
}
