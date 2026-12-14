// Command communication is the single Communication binary. It runs in one of
// several modes selected by the first argument: serve, worker, dev, migrate
// or doctor. See communication-spec/02-system-architecture.md (D-002,
// ADR-0001).
package main

import (
	"context"
	"fmt"
	"io"
	"os"
)

// version is overridden at release build time via
// -ldflags "-X main.version=...".
var version = "dev"

const usage = `communication - operating environment for AI-assisted software engineering teams

usage: communication <mode> [flags]

modes:
  serve     run the control plane API server
  worker    run the execution worker (register, heartbeat, drain on SIGTERM)
  dev       run serve and one worker in one process (dev only, not HA)
  local     run everything on this machine: embedded PostgreSQL, API, one
            worker and the UI on 127.0.0.1, no account and no Docker
            ("communication local --help" for the flags)
  migrate   apply database migrations
  doctor    report on the local environment and supported agent tools
  pipeline  trial a workflow document in memory, labelled TRIAL ("communication pipeline try")
  pod-wait  (inside an attempt pod) hold the container open for exec sessions
  pod-verify (inside an attempt pod) print the nono enforcement verdict as JSON
  pod-exec  (inside an attempt pod) start the agent session from the delivered
            environment files: pod-exec --env-dir <dir> [--cwd <dir>] -- <path>
            [args…]. ADR-0082 Decision 6: this is the only way a process starts
            in an attempt pod, and the only reason a launch value never appears
            in an exec request.
  env-prepare (inside a sandbox) prepare the repository's declared toolchain
            environment and print the result as one JSON line:
            env-prepare --repo <dir> [--override auto|none|<kind>] [--timeout 15m]
            (ADR-0093)
  sessions  (inside an orchestrator session) list, read, send to, start, wait on
            and answer the project's sessions (ADR-0095); "sessions help"
  visuals   (inside an agent session with visuals enabled) publish, revise, get
            and list this conversation's visual documents (ADR-0097);
            "visuals help"
  version   print the binary version
  help      show this help
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}

	switch args[0] {
	case "-h", "--help", "help":
		fmt.Fprint(stdout, usage)
		return 0
	case "version":
		fmt.Fprintf(stdout, "communication %s\n", version)
		return 0
	case "doctor":
		ctx := context.Background()
		return runDoctor(ctx, args[1:], stdout, stderr)
	case "pipeline":
		return runPipeline(args[1:], stdout, stderr)
	case "migrate":
		ctx := context.Background()
		return runMigrate(ctx, args[1:], stdout, stderr)
	case "serve":
		ctx := context.Background()
		return runServe(ctx, args[1:], stdout, stderr)
	case "worker":
		ctx := context.Background()
		return runWorker(ctx, args[1:], stdout, stderr)
	case "dev":
		ctx := context.Background()
		return runDev(ctx, args[1:], stdout, stderr)
	case "local":
		ctx := context.Background()
		return runLocal(ctx, args[1:], stdout, stderr)
	case "pod-wait":
		return runPodWait(stdout, stderr)
	case "pod-verify":
		return runPodVerify(stdout, stderr)
	case "pod-exec":
		return runPodExec(args[1:], stdout, stderr)
	case "env-prepare":
		return runEnvPrepare(args[1:], stdout, stderr)
	case "sessions":
		return runSessions(args[1:], stdout, stderr)
	case "visuals":
		return runVisuals(args[1:], stdout, stderr, os.Stdin)
	case "acp-echo":
		// Deliberately absent from the usage text above: it is not a run mode, it is
		// the ACP peer the Kubernetes launcher's spike S2 needs, and it refuses to
		// start unless COMMUNICATION_ACP_ECHO=1 says that is what this process is for.
		return runACPEcho(os.Stdin, stdout, stderr)
	}

	fmt.Fprintf(stderr, "unknown mode %q\n", args[0])
	fmt.Fprint(stderr, usage)
	return 2
}
