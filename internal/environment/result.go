package environment

// Result is the normalized, safe environment produced by preparing a
// repository's declared toolchain (ADR-0093). It is journaled as
// environment.prepared and used for the agent's launch: PATH is prepended
// with PathEntries, Env is applied, and ReadOnlyDirs become read-only
// grants.
type Result struct {
	// Kind is the detected environment kind.
	Kind Kind `json:"kind"`
	// File is the declaration file, repository-relative; "" for none.
	File string `json:"file"`
	// Versions maps a tool name to the resolved version.
	Versions map[string]string `json:"versions"`
	// PathEntries are directories to PREPEND to the agent's PATH, in order.
	PathEntries []string `json:"path_entries"`
	// Env holds the variables to set on the agent. It never contains PATH
	// and never contains denylisted or credential-looking names.
	Env map[string]string `json:"env"`
	// ReadOnlyDirs are directories the agent may read but not write.
	ReadOnlyDirs []string `json:"read_only_dirs"`
	// WritableCaches are cache directories the agent may write to.
	WritableCaches []string `json:"writable_caches"`
	// EgressHosts are the hosts the agent may need to reach.
	EgressHosts []string `json:"egress_hosts"`
	// DurationMS is the preparation wall time in milliseconds.
	DurationMS int64 `json:"duration_ms"`
	// Cached reports whether the preparation hit a warm cache.
	Cached bool `json:"cached"`
}
