package environment

// Result is the normalized, safe environment produced by preparing a
// repository's declared toolchain (ADR-0093). It is journaled as
// environment.prepared and used for the agent's launch: PATH is prepended
// with PathEntries, Env is applied, and ReadOnlyDirs become read-only
// grants.
type Result struct {
	// Kind is the detected environment kind.
	Kind Kind
	// File is the declaration file, repository-relative; "" for none.
	File string
	// Versions maps a tool name to the resolved version.
	Versions map[string]string
	// PathEntries are directories to PREPEND to the agent's PATH, in order.
	PathEntries []string
	// Env holds the variables to set on the agent. It never contains PATH
	// and never contains denylisted or credential-looking names.
	Env map[string]string
	// ReadOnlyDirs are directories the agent may read but not write.
	ReadOnlyDirs []string
	// WritableCaches are cache directories the agent may write to.
	WritableCaches []string
	// EgressHosts are the hosts the agent may need to reach.
	EgressHosts []string
	// DurationMS is the preparation wall time in milliseconds.
	DurationMS int64
	// Cached reports whether the preparation hit a warm cache.
	Cached bool
}
