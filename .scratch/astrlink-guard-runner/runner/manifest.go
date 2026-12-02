package main

// Manifest records everything a reader needs to judge the run: the pinned
// revision and per-file hashes, the backend that read the model, and the host
// it ran on. Stage 3 copies it verbatim into the final results.
type Manifest struct {
	Revision       string      `json:"revision"`
	BaseURL        string      `json:"base_url"`
	Files          []FileVerif `json:"files"`
	Threshold      float64     `json:"threshold"`
	Floor          float64     `json:"floor"`
	LoadMS         float64     `json:"load_ms"`
	BackendVia     *string     `json:"backend_via"`
	BackendDevice  *string     `json:"backend_device"`
	BackendErr     *string     `json:"backend_err"`
	GoVersion      string      `json:"go_version"`
	GoArch         string      `json:"go_arch"`
	GoOS           string      `json:"go_os"`
	NCPU           int         `json:"n_cpu"`
	Cores          int         `json:"guard_cores"`
	Offline        bool        `json:"offline_simulated"`
	Latency        bool        `json:"latency_measured"`
	LatencySamples int         `json:"latency_samples"`
	Host           HostInfo    `json:"host"`
	MagpieCommit   string      `json:"magpie_commit"`
}

// FileVerif is one pinned model file as it was checked before Load.
type FileVerif struct {
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
	Verified bool   `json:"verified"`
}

// HostInfo is the machine the latency numbers came from.
type HostInfo struct {
	CPUModel     string `json:"cpu_model"`
	NCPU         int    `json:"n_cpu"`
	GOMAXPROCS   int    `json:"gomaxprocs"`
	Loadavg      string `json:"loadavg_at_start"`
	MemAvailable string `json:"mem_available_at_start"`
}
