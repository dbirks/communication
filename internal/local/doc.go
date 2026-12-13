// Package local owns the on-disk footprint of "communication local"
// (docs/goals/local-first-and-visuals.md, work package L1): where a local
// installation keeps its data, how that directory is created and protected,
// and how the installation guarantees a single running instance.
//
// The layout is deliberately small and boring — one root directory with
// restrictive (0700) permissions holding an embedded PostgreSQL cluster, the
// generated credentials, workspaces and logs — so that a user can delete one
// folder and the installation is gone. Everything that is not user data but
// still expensive to re-create (downloaded PostgreSQL bundles) lives under the
// platform cache directory instead, shared between data directories.
//
// Prepare and Lock claim the directory by writing a marker file
// Root/.communication-data (0600): a non-empty directory without that marker
// is refused rather than adopted, and "/" and the user home directory are
// refused outright. A later command-line entry point is expected to call
// Resolve, Prepare and Lock in that order; nothing imports this package yet.
//
// Only the standard library is used here: this package is meant to run before
// any driver or configuration is loaded and must not pull one in.
package local
