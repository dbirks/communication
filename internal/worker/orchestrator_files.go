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
	dir := filepath.Join(home, filepath.Dir(OrchestratorTokenFile))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return OrchestratorTurnFiles{}, fmt.Errorf("worker: create the orchestrator token directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return OrchestratorTurnFiles{}, fmt.Errorf("worker: protect the orchestrator token directory: %w", err)
	}
	path := filepath.Join(home, OrchestratorTokenFile)
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return OrchestratorTurnFiles{}, fmt.Errorf("worker: replace the orchestrator token file: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o400)
	if err != nil {
		return OrchestratorTurnFiles{}, fmt.Errorf("worker: create the orchestrator token file: %w", err)
	}
	_, werr := f.WriteString(token + "\n")
	cerr := f.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(path)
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
	if err := os.Remove(f.TokenPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("worker: remove the orchestrator token file: %w", err)
	}
	return nil
}
