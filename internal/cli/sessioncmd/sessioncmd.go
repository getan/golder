// Package sessioncmd implements the `golder session` subcommand family
// (issue #570): sharing persisted sessions from the command line, without
// entering the REPL. It dispatches early in cmd/golder, the same way the
// package-management subcommands do.
//
//	golder session export <id> [--format md|json|html] [--output path]
//	                         [--no-redact] [--include-system-prompt]
//	golder session repair <id>
//
// The Markdown format is the shareable default: credential-shaped strings are
// redacted (default on) and the system prompt is dropped (opt-in with
// --include-system-prompt). JSONL stays the lossless resumable archive and
// rejects redaction; HTML is the self-contained transcript. Upload or
// publication of the produced file (e.g. to a dataset host) is deliberately
// out of scope — pipe the file to the tool of your choice.
package sessioncmd

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/getan/golder/internal/cli/headless"
	"github.com/getan/golder/internal/session"
)

// Run executes a session subcommand (cmd) with arguments (args), writing
// output to out and errors to errOut. It returns a process exit code.
func Run(cmd string, args []string, out, errOut io.Writer) int {
	switch cmd {
	case "export":
		return runExport(args, out, errOut)
	case "list":
		return runList(out, errOut)
	case "repair":
		return runRepair(args, out, errOut)
	case "search":
		return runSearch(args, out, errOut)
	default:
		fmt.Fprintf(errOut, "golder session: unknown command %q (want export, list, repair, resume, or search)\n", cmd)
		return 2
	}
}

func runSearch(args []string, out, errOut io.Writer) int {
	flags := flag.NewFlagSet("session search", flag.ContinueOnError)
	flags.SetOutput(errOut)
	limit := flags.Int("limit", 8, "maximum matches (up to 20)")
	before := flags.Int("before-line", 0, "exclusive cursor for older matches")
	flags.Usage = func() {
		fmt.Fprintln(errOut, "usage: golder session search [--limit N] [--before-line N] <session-id> <phrase>")
	}
	if err := flags.Parse(args); err != nil || flags.NArg() != 2 || *limit < 1 || *before < 0 {
		flags.Usage()
		return 2
	}
	store, err := headless.SessionStore()
	if err != nil {
		fmt.Fprintf(errOut, "golder session search: %v\n", err)
		return 1
	}
	result, err := session.SearchHistory(context.Background(), store.Dir(), flags.Arg(0), flags.Arg(1), session.HistorySearchOptions{Limit: *limit, BeforeLine: *before}, nil)
	if err != nil {
		fmt.Fprintf(errOut, "golder session search: %v\n", err)
		return 1
	}
	session.FormatHistorySearch(out, result)
	return 0
}

// runRepair implements `golder session repair <id>`: replace each line over the
// scanner's cap with a placeholder, keeping the entry's tree ids, after copying
// the original to <id>.jsonl.pre-repair.
func runRepair(args []string, out, errOut io.Writer) int {
	if len(args) != 1 || args[0] == "" || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(errOut, "usage: golder session repair <session-id>")
		return 2
	}
	store, err := headless.SessionStore()
	if err != nil {
		fmt.Fprintf(errOut, "golder session repair: %v\n", err)
		return 1
	}
	report, err := store.RepairOversized(args[0])
	if err != nil {
		fmt.Fprintf(errOut, "golder session repair: %v\n", err)
		return 1
	}
	fmt.Fprintf(out, "repaired %s: %d entries, %d oversized message(s) replaced\nbackup: %s\n",
		args[0], report.Lines, report.Omitted, report.Backup)
	return 0
}

// runList mirrors golder --list-sessions under the session subcommand.
func runList(out, errOut io.Writer) int {
	if err := headless.PrintSessions(out); err != nil {
		fmt.Fprintf(errOut, "golder session list: %v\n", err)
		return 1
	}
	return 0
}

// runExport implements `golder session export <id> [flags]`. Flags are parsed
// by hand (the top-level pflag set is not engaged for early-dispatch
// subcommands): --format, --output, --no-redact, --include-system-prompt.
func runExport(args []string, out, errOut io.Writer) int {
	var id, format, outputPath string
	noRedact := false
	includeSys := false
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--format", "-f":
			if i+1 >= len(args) {
				fmt.Fprintln(errOut, "golder session export: --format needs a value (md, json, html)")
				return 2
			}
			i++
			format = args[i]
		case "--output", "-o":
			if i+1 >= len(args) {
				fmt.Fprintln(errOut, "golder session export: --output needs a path")
				return 2
			}
			i++
			outputPath = args[i]
		case "--no-redact":
			noRedact = true
		case "--include-system-prompt":
			includeSys = true
		default:
			if strings.HasPrefix(args[i], "-") {
				fmt.Fprintf(errOut, "golder session export: unknown flag %q\n", args[i])
				return 2
			}
			rest = append(rest, args[i])
		}
	}
	if len(rest) != 1 || rest[0] == "" {
		fmt.Fprintln(errOut, "usage: golder session export <session-id> [--format md|json|html] [--output path] [--no-redact] [--include-system-prompt]")
		return 2
	}
	id = rest[0]

	store, err := headless.SessionStore()
	if err != nil {
		fmt.Fprintf(errOut, "golder session export: %v\n", err)
		return 1
	}

	opts := session.ShareOptions{Redact: !noRedact, IncludeSystemPrompt: includeSys}
	// No explicit --output: stream the document to stdout so the command
	// composes in pipelines (golder session export <id> | less).
	if outputPath == "" {
		if format == "" {
			format = "md"
		}
		if (strings.ToLower(strings.TrimPrefix(format, ".")) == "json" || strings.ToLower(strings.TrimPrefix(format, ".")) == "jsonl") && opts.Redact {
			fmt.Fprintln(errOut, "golder session export: redaction does not apply to the lossless JSONL export; use --no-redact or the md format")
			return 2
		}
		header, entries, err := store.LoadEntries(id)
		if err != nil {
			fmt.Fprintf(errOut, "golder session export: %v\n", err)
			return 1
		}
		if err := writeShareFormat(out, header, entries, format, opts); err != nil {
			fmt.Fprintf(errOut, "golder session export: %v\n", err)
			return 1
		}
		return 0
	}

	if format == "" {
		format = session.ExportFormatFromPath(outputPath)
	}
	n, err := store.ExportShare(id, outputPath, format, opts)
	if err != nil {
		fmt.Fprintf(errOut, "golder session export: %v\n", err)
		return 1
	}
	fmt.Fprintf(out, "exported %d entries to %s (redaction: %v)\n", n, outputPath, !noRedact)
	return 0
}

// writeShareFormat dispatches one in-memory rendering for the stdout path.
// The html format is file-oriented (self-contained transcript) and is not
// offered on the stdout path; use --output.
func writeShareFormat(w io.Writer, header session.SessionHeader, entries []session.Entry, format string, opts session.ShareOptions) error {
	switch strings.ToLower(strings.TrimPrefix(format, ".")) {
	case "json", "jsonl":
		return session.WriteJSONL(w, header, entries)
	default:
		return session.WriteMarkdown(w, header, entries, opts)
	}
}
