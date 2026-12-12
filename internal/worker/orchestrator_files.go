package worker

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// OrchestratorTurnFiles is what an ADR-0095 orchestrator session hands its
// agent: the token file (mode 0400 under the agent's HOME) and the env that
// points the `communication sessions` CLI at serve.
type OrchestratorTurnFiles struct {
	// TokenID is the minted token's id (set by the turn loop), revoked when
	// the session closes. Never the token itself.
	TokenID    string
	TokenPath  string
	Env        []string
	EgressHost string
}

// OrchestratorTokenFile is the token's path under the agent's HOME — the
// CLI's default when COMMUNICATION_ORCHESTRATOR_TOKEN_FILE is unset.
const OrchestratorTokenFile = ".communication/orchestrator-token"

// WriteOrchestratorTurnFiles writes token to <home>/.communication/
// orchestrator-token (directory 0700, file 0400, replacing an earlier file)
// and returns the files with the env the CLI reads. The token never appears
// in the returned Env or in an error.
func WriteOrchestratorTurnFiles(home, serveURL, token string) (OrchestratorTurnFiles, error) {
	if !filepath.IsAbs(home) {
		return OrchestratorTurnFiles{}, errors.New("worker: the orchestrator token's home must be an absolute path")
	}
	if !strings.HasPrefix(token, "cot_") || strings.ContainsAny(token, " \t\r\n") || len(token) < 8 {
		return OrchestratorTurnFiles{}, errors.New("worker: refusing to write a malformed orchestrator token")
	}
	u, err := orchestratorURLParts(serveURL)
	if err != nil {
		return OrchestratorTurnFiles{}, err
	}
	// The agent owns its HOME and may have planted a symlink there; the
	// worker runs outside the sandbox, so every step goes through an
	// os.Root, which never follows a link out of HOME, and a .communication
	// that is not a real directory is replaced.
	if fi, err := os.Lstat(home); err != nil || !fi.IsDir() {
		return OrchestratorTurnFiles{}, errors.New("worker: the orchestrator token's home is not a directory")
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return OrchestratorTurnFiles{}, fmt.Errorf("worker: open the agent home: %w", err)
	}
	defer root.Close()
	dir := filepath.Dir(OrchestratorTokenFile)
	if fi, err := root.Lstat(dir); err == nil && !fi.IsDir() {
		if err := root.Remove(dir); err != nil {
			return OrchestratorTurnFiles{}, fmt.Errorf("worker: replace a non-directory at the orchestrator token directory: %w", err)
		}
	}
	if err := root.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return OrchestratorTurnFiles{}, fmt.Errorf("worker: create the orchestrator token directory: %w", err)
	}
	if err := root.Chmod(dir, 0o700); err != nil {
		return OrchestratorTurnFiles{}, fmt.Errorf("worker: protect the orchestrator token directory: %w", err)
	}
	if err := root.Remove(OrchestratorTokenFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return OrchestratorTurnFiles{}, fmt.Errorf("worker: replace the orchestrator token file: %w", err)
	}
	path := filepath.Join(home, OrchestratorTokenFile)
	f, err := root.OpenFile(OrchestratorTokenFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o400)
	if err != nil {
		return OrchestratorTurnFiles{}, fmt.Errorf("worker: create the orchestrator token file: %w", err)
	}
	_, werr := f.WriteString(token + "\n")
	cerr := f.Close()
	if werr != nil || cerr != nil {
		_ = root.Remove(OrchestratorTokenFile)
		return OrchestratorTurnFiles{}, errors.New("worker: write the orchestrator token file failed")
	}
	return OrchestratorTurnFiles{
		TokenPath: path,
		Env: []string{
			"COMMUNICATION_ORCHESTRATOR_URL=" + u.url,
			"COMMUNICATION_ORCHESTRATOR_TOKEN_FILE=" + path,
		},
		EgressHost: u.host,
	}, nil
}

// RemoveOrchestratorTurnFiles deletes the token file; a missing file is fine.
func RemoveOrchestratorTurnFiles(f OrchestratorTurnFiles) error {
	if f.TokenPath == "" {
		return nil
	}
	// Through a root at HOME, so a link the agent planted since is never
	// followed out of it.
	home := strings.TrimSuffix(f.TokenPath, "/"+OrchestratorTokenFile)
	root, err := os.OpenRoot(home)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("worker: open the agent home: %w", err)
	}
	defer root.Close()
	if err := root.Remove(OrchestratorTokenFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("worker: remove the orchestrator token file: %w", err)
	}
	return nil
}
