package main

// `communication pipeline` is the author-facing pipeline toolbox. Only `try`
// exists today (F-D1, docs/goals/local-first-and-visuals.md): it runs a
// workflow through internal/pipelines/trial — the same loader → schema →
// compiler chain a publish performs and the same runtime the worker runs — on an
// in-memory store with every worker-executed node stubbed, and prints the step
// trace. Nothing here talks to Postgres, a worker, a repository, a model or an
// agent, and the output says so on its first line: a trial proves the graph
// routes, the bindings resolve and the budgets hold, never that a node's real
// work succeeds (AGENTS.md: a mocked green test is not an integration run).
//
// Exit codes are the trial's own honesty split: 2 is "your document or your
// flags are wrong" (refused before anything ran), 1 is "the trial ran and
// stopped" (stuck, out of rounds, a script that named no node), and 0 is "the
// trial finished" — which is true even when the run it traced failed.

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/dbirks/communication/internal/pipelines/trial"
)

const pipelineUsage = `Usage: communication pipeline <command> [flags]

commands:
  try <workflow.yaml> [flags]   trial a pipeline in memory with every worker node
                                stubbed — "communication pipeline try --help"
`

// runPipeline dispatches `communication pipeline …`.
func runPipeline(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, pipelineUsage)
		return 2
	}
	switch args[0] {
	case "try":
		return runPipelineTry(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, pipelineUsage)
		return 0
	}
	fmt.Fprintf(stderr, "pipeline: unknown command %q\n\n", args[0])
	fmt.Fprint(stderr, pipelineUsage)
	return 2
}

// pipelineTryUsage heads the try flags. It states the label up front because the
// one thing a trial must never produce is a reader who thinks it ran.
const pipelineTryUsage = `Usage: communication pipeline try <workflow.yaml> [flags]

Runs the workflow on an in-memory store through the same load, validate, compile
and runtime path a published revision takes. Every worker-executed node
(process.exec, model.chat, agent.acp, artifact.publish) is stubbed with the
envelope you script, gates are answered by --approve/--reject, and the clock is
deterministic. Nothing runs for real: no repository, model, agent, artifact or
database is touched, and the result is labelled TRIAL.

Exit codes: 2 refused the document or the flags before running; 1 the trial ran
and stopped (stuck, round budget, bad script); 0 the trial finished — read the
printed status, a failed run is a trial that worked.

flags:
`

// pipelineTrialBanner is the first line of every text-mode trial. The em dash is
// the brief's, and the line is fixed: it is the flag a reader (or a grep) checks
// before believing anything below it.
const pipelineTrialBanner = "TRIAL — nothing ran for real: worker steps are stubbed, " +
	"no repository, model or agent was used."

// pipelineEventWidth pads the trace's event column so the node ids line up.
// "succeeded" is the longest event name trial.Step can carry.
const pipelineEventWidth = 9

// pipelineRepeatFlag collects a repeatable flag value verbatim. Unlike the
// doctor's stringListFlag it must NOT split on commas: a --stub value carries a
// JSON object, and commas are its syntax, not its separator.
type pipelineRepeatFlag []string

func (p *pipelineRepeatFlag) String() string { return strings.Join(*p, " ") }

func (p *pipelineRepeatFlag) Set(v string) error {
	*p = append(*p, v)
	return nil
}

func runPipelineTry(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("pipeline try", flag.ContinueOnError)
	fs.SetOutput(stderr)
	inputs := fs.String("inputs", "", `run inputs as a JSON object, or "@path" to read one from a file`)
	var stubs, fails pipelineRepeatFlag
	fs.Var(&stubs, "stub", "node=<outputs JSON object, or @path to one> (repeatable; a stubbed node with no entry succeeds with {})")
	fs.Var(&fails, "fail", "node=<ADR-0023 § 7 failure class> (repeatable; wins over --stub for that node)")
	approve := fs.Bool("approve", false, "answer every human.approval gate with approve")
	reject := fs.Bool("reject", false, "answer every human.approval gate with reject")
	jsonOutput := fs.Bool("json", false, "print the trial Result as JSON instead of the text trace")
	maxRounds := fs.Int("max-rounds", trial.DefaultMaxRounds, "budget on pump rounds (not trace steps)")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), pipelineTryUsage)
		fs.PrintDefaults()
	}
	// The flag package stops at the first positional argument, which would make
	// `try <file> --inputs …` read the file's name as the value of --inputs. The
	// author writes the workflow first (it is the thing the command is about), so
	// flags and operands are separated here and handed to the parser in order.
	flagArgs, operands := pipelineScanArgs(fs, args)
	if err := fs.Parse(flagArgs); err != nil {
		// --help is not an error, so its usage goes to stdout; a real parse error
		// already reached stderr through the flag set's own output.
		if errors.Is(err, flag.ErrHelp) {
			fs.SetOutput(stdout)
			fs.Usage()
			return 0
		}
		return 2
	}
	if len(operands) != 1 {
		fmt.Fprintf(stderr, "pipeline try: exactly one workflow file is required, got %d\n\n", len(operands))
		fs.Usage()
		return 2
	}
	if *approve && *reject {
		fmt.Fprintln(stderr, "pipeline try: --approve and --reject are mutually exclusive")
		return 2
	}

	src, err := os.ReadFile(operands[0])
	if err != nil {
		fmt.Fprintf(stderr, "pipeline try: %v\n", err)
		return 2
	}
	// Load is the publish path's own three steps, so the author's document is
	// refused here for exactly the diagnostics the Library's Validate would
	// name — before a single node runs, and with exit 2.
	plan, err := trial.Load(src)
	if err != nil {
		fmt.Fprintf(stderr, "pipeline try: %v\n", err)
		return 2
	}

	opt := trial.Options{MaxRounds: *maxRounds}
	if opt.Inputs, err = pipelineInputs(*inputs); err != nil {
		fmt.Fprintf(stderr, "pipeline try: %v\n", err)
		return 2
	}
	if opt.Stubs, err = pipelineStubs(stubs); err != nil {
		fmt.Fprintf(stderr, "pipeline try: %v\n", err)
		return 2
	}
	if opt.Fail, err = pipelineFails(fails); err != nil {
		fmt.Fprintf(stderr, "pipeline try: %v\n", err)
		return 2
	}
	// A caller who named no decision gets no decision, not a silent approval:
	// the trial then stops with the gate still pending and says which node waits.
	answer := ""
	switch {
	case *approve:
		answer = "approve"
	case *reject:
		answer = "reject"
	}
	opt.Approve = func(string) string { return answer }

	res, runErr := trial.Run(context.Background(), plan, opt)
	if *jsonOutput {
		if res != nil {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			if err := enc.Encode(res); err != nil {
				fmt.Fprintf(stderr, "pipeline try: %v\n", err)
				return 2
			}
		}
	} else {
		pipelinePrintText(stdout, res)
	}
	if runErr != nil {
		fmt.Fprintf(stderr, "pipeline try: %v\n", runErr)
		if !*approve && !*reject && strings.Contains(runErr.Error(), "waiting") {
			// The one remedy a stuck-on-a-gate trial needs, stated once, rather
			// than leaving the author to find the flag in --help.
			fmt.Fprintln(stderr, "hint: pass --approve or --reject to answer a human.approval gate")
		}
		return 1
	}
	return 0
}

// pipelinePrintText writes the banner, the trace, the run's status and its result
// bindings. A nil Result (a script the trial refused before tracing) prints
// nothing: the error the caller reads names the fault.
func pipelinePrintText(w io.Writer, res *trial.Result) {
	if res == nil {
		return
	}
	fmt.Fprintln(w, pipelineTrialBanner)
	for _, s := range res.Steps {
		event := s.Event
		if len(event) < pipelineEventWidth {
			event += strings.Repeat(" ", pipelineEventWidth-len(event))
		}
		fmt.Fprintf(w, "%d  +%s  %s  %s  %s  %s\n",
			s.Seq, s.At, event, pipelineStepNode(s), pipelineStepDash(s.Kind), strings.TrimRight(s.Detail, " "))
	}
	fmt.Fprintf(w, "status: %s\n", res.Status)
	if len(res.Outputs) == 0 {
		return
	}
	// The bindings the RUN published, read off the journal by the trial and
	// printed as JSON: the trace names an envelope's keys, the bindings are the
	// deliverable itself, and an author debugging a plan wants both.
	bindings, err := json.MarshalIndent(res.Outputs, "  ", "  ")
	if err != nil {
		fmt.Fprintf(w, "outputs: <unencodable: %v>\n", err)
		return
	}
	fmt.Fprintf(w, "outputs:\n  %s\n", bindings)
}

// pipelineStepNode is `<node id>[<instance>]`, the authored id plus the scope key
// the execution really ran at (a for_each body node's instance names its item, so
// two children of one node are distinguishable on the trace). A step with no node
// — the run's own terminal line — prints as "-".
func pipelineStepNode(s trial.Step) string {
	if s.NodeID == "" {
		return "-"
	}
	if s.Instance == "" || s.Instance == s.NodeID {
		return s.NodeID
	}
	return s.NodeID + "[" + s.Instance + "]"
}

func pipelineStepDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// pipelineScanArgs splits argv into the flag arguments to give the flag package
// and the positional operands, so the workflow file may sit anywhere on the
// command line. A value-taking flag is one whose IsZeroValue is false (the same
// test the flag package applies), so its value is never mistaken for an operand;
// an unknown flag consumes no value and the parser then reports it. The first
// bare `--` ends flag parsing and everything after it is an operand. An operand
// that begins with '-' is only reachable after that `--`.
func pipelineScanArgs(fs *flag.FlagSet, args []string) (flagArgs, operands []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return flagArgs, append(operands, args[i+1:]...)
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			operands = append(operands, a)
			continue
		}
		flagArgs = append(flagArgs, a)
		name := strings.TrimLeft(a, "-")
		if strings.Contains(name, "=") {
			continue // value inline: -flag={"k":"v"}
		}
		f := fs.Lookup(name)
		if !pipelineTakesValue(f) {
			continue // bool flag, or unknown: the parser's problem to report
		}
		if i+1 < len(args) {
			flagArgs = append(flagArgs, args[i+1])
			i++
		}
	}
	return flagArgs, operands
}

// pipelineTakesValue is the scanner's own test for "this flag wants the next
// argv token": the flag package's IsZeroValue reads a flag's CURRENT value, so an
// int flag would report itself valueless the moment somebody set it to 0. A
// registered flag's DefValue is fixed at definition, and the two bool flags are
// the only ones whose default reads as a boolean word.
func pipelineTakesValue(f *flag.Flag) bool {
	if f == nil {
		return false // unknown flag: hand it to the parser, which reports it
	}
	return f.DefValue != "true" && f.DefValue != "false"
}

// pipelineInputs reads --inputs: a JSON object literal, or "@path" naming a file
// that holds one. An empty flag is no inputs at all (not {}), so a workflow whose
// nodes read no input needs no flag.
func pipelineInputs(v string) (map[string]any, error) {
	if v == "" {
		return nil, nil
	}
	raw, err := pipelineArgBytes("--inputs", v)
	if err != nil {
		return nil, err
	}
	return pipelineJSONObject("--inputs", raw)
}

func pipelineStubs(specs pipelineRepeatFlag) (map[string]map[string]any, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	out := make(map[string]map[string]any, len(specs))
	for _, spec := range specs {
		node, raw, err := pipelineNodeArg("--stub", spec)
		if err != nil {
			return nil, err
		}
		env, err := pipelineJSONObject("--stub "+node, raw)
		if err != nil {
			return nil, err
		}
		out[node] = env
	}
	return out, nil
}

func pipelineFails(specs pipelineRepeatFlag) (map[string]string, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(specs))
	for _, spec := range specs {
		node, class, err := pipelineNodeArg("--fail", spec)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(class) == "" {
			return nil, fmt.Errorf(`--fail %s: want node=<failure class>, got an empty class`, node)
		}
		out[node] = class
	}
	return out, nil
}

// pipelineNodeArg splits a `node=<value>` flag argument at the FIRST '=' (a JSON
// object holds none, a failure class holds none) and resolves the value, reading
// it from a file when it begins with '@'.
func pipelineNodeArg(flagName, spec string) (node, value string, err error) {
	i := strings.Index(spec, "=")
	if i <= 0 {
		return "", "", fmt.Errorf("%s: want node=value, got %q", flagName, spec)
	}
	node, rest := spec[:i], spec[i+1:]
	if strings.TrimSpace(node) == "" {
		return "", "", fmt.Errorf("%s: empty node id in %q", flagName, spec)
	}
	if rest == "" {
		return "", "", fmt.Errorf("%s: node %q has no value", flagName, node)
	}
	raw, err := pipelineArgBytes(flagName+" "+node, rest)
	if err != nil {
		return "", "", err
	}
	return node, raw, nil
}

// pipelineArgBytes returns the bytes a flag value names: the value itself, or the
// file it points at when the value begins with '@'.
func pipelineArgBytes(flagName, v string) (string, error) {
	if !strings.HasPrefix(v, "@") {
		return v, nil
	}
	path := v[1:]
	if path == "" {
		return "", fmt.Errorf("%s: @ names no file", flagName)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%s: %w", flagName, err)
	}
	return string(b), nil
}

// pipelineJSONObject decodes a flag value that must be a JSON object, so a typo
// says which flag it came from instead of silently becoming no outputs.
func pipelineJSONObject(flagName, raw string) (map[string]any, error) {
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, fmt.Errorf("%s: not a JSON object: %w", flagName, err)
	}
	if m == nil {
		return nil, fmt.Errorf("%s: JSON null is not an object", flagName)
	}
	return m, nil
}
