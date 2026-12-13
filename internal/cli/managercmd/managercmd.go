// Package managercmd implements the standalone manager control commands.
package managercmd

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/getan/golder/internal/cli/ui"
	"github.com/getan/golder/internal/golderhome"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/manager/workspacebackend"
)

const usage = `usage: golder manager <command> [flags]

  tui [--project DIR] [--model M] [--provider P]
                                  open the interactive manager (default on a TTY)
  status [--json]                 show workers, tasks and leases
  list [--json]                   list discovered workers
  sync                            drain buffered worker progress/review events
  create --name N --project DIR   create a worker
         [--provider P] [--model M] [--thinking LEVEL]
         [--workspace W] [--role R] [--template T]
  start <worker-id>               start a stopped worker
  stop <worker-id>                stop a worker but keep its identity
  destroy --instance INSTANCE [--force] <worker-id>
  assign --worker ID (--goal TEXT | --task ID)
         [--repo DIR] [--mode read|write] [--wait=false] [--timeout 30m]
  answer --task ID --question ID --answer TEXT [--reject] [--wait=false]
  review --task ID --verdict approve|needs_changes|reject
         [--comments CSV] [--requested-evidence CSV]
  reopen <task-id> [--wait=false]   send review comments back to the worker
  dismiss <task-id> | --orphans   close a task that can no longer progress:
                                  a failed task, or a blocked/review task whose
                                  worker is gone. Not a verdict.
         [--include-review] [--min-age D]
                                  with --orphans, sweep every such task at once.
                                  --include-review also closes orphaned reviews,
                                  which are otherwise left for a human verdict.
  send|advise|ask|evidence --task ID --body TEXT
  tasks [--json]                  list tasks
`

// Run executes one manager command and returns a process exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer, version string) int {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if len(args) == 0 {
		args = []string{"status"}
		if ui.StdoutIsTerminal() {
			args = []string{"tui"}
		}
	} else if strings.HasPrefix(args[0], "--") && args[0] != "--help" {
		args = append([]string{"tui"}, args...)
	}
	if args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		_, _ = io.WriteString(stdout, usage)
		return 0
	}
	root := golderhome.File("manager")
	// tasks is a pure read, so it must not take the writer lease: an operator
	// wants to inspect a task while a manager owns the session, and NewManager
	// below would refuse exactly then.
	if args[0] == "tasks" {
		return runTasksReadOnly(root, args[1:], stdout, stderr)
	}
	m, err := manager.NewManager(root, workspacebackend.NewWorkspaceBackend(version))
	if err != nil {
		fmt.Fprintln(stderr, "golder manager:", err)
		return 1
	}
	defer m.Close()
	switch args[0] {
	case "tui":
		return runInteractive(ctx, m, root, version, args[1:], stderr)
	case "status":
		return runStatus(ctx, m, args[1:], stdout, stderr)
	case "list":
		return runList(ctx, m, args[1:], stdout, stderr)
	case "sync":
		return runSync(ctx, m, args[1:], stdout, stderr)
	case "create":
		return runCreate(ctx, m, args[1:], stdout, stderr)
	case "start":
		return runLifecycle(ctx, m, "start", args[1:], stdout, stderr)
	case "stop":
		return runLifecycle(ctx, m, "stop", args[1:], stdout, stderr)
	case "destroy":
		return runDestroy(ctx, m, args[1:], stdout, stderr)
	case "assign":
		return runAssign(ctx, m, args[1:], stdout, stderr)
	case "answer":
		return runAnswer(ctx, m, args[1:], stdout, stderr)
	case "review":
		return runReview(ctx, m, args[1:], stdout, stderr)
	case "reopen":
		return runReopen(ctx, m, args[1:], stdout, stderr)
	case "dismiss":
		return runDismiss(ctx, m, args[1:], stdout, stderr)
	case "send", "advise", "ask", "evidence":
		return runMessage(ctx, m, args[0], args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "golder manager: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}

type snapshot struct {
	Workers []manager.Worker    `json:"workers"`
	Tasks   []manager.Task      `json:"tasks"`
	Leases  []manager.Lease     `json:"leases"`
	Paths   []manager.PathGrant `json:"paths"`
}

func currentSnapshot(m *manager.Manager) snapshot {
	return snapshot{Workers: m.Workers(), Tasks: m.Tasks(), Leases: m.Leases(), Paths: m.AllPathGrants()}
}

func runStatus(ctx context.Context, m *manager.Manager, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("manager status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := m.SyncRegistry(ctx); err != nil {
		fmt.Fprintln(stderr, "golder manager:", err)
		return 1
	}
	if *jsonOut {
		return writeJSON(stdout, currentSnapshot(m), stderr)
	}
	s := currentSnapshot(m)
	fmt.Fprintf(stdout, "Workers: %d  Tasks: %d  Leases: %d  Path grants: %d\n", len(s.Workers), len(s.Tasks), len(s.Leases), len(s.Paths))
	if len(s.Workers) > 0 {
		fmt.Fprintln(stdout)
		writeWorkerTable(stdout, s.Workers)
	}
	if len(s.Tasks) > 0 {
		fmt.Fprintln(stdout)
		writeTaskTable(stdout, s.Tasks)
	}
	return 0
}

func runSync(ctx context.Context, m *manager.Manager, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("manager sync", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	synced, err := m.SyncPending(ctx)
	if err != nil {
		fmt.Fprintln(stderr, "golder manager:", err)
	}
	fmt.Fprintf(stdout, "synced %d worker(s)\n", synced)
	if err != nil {
		return 1
	}
	return 0
}

func runList(ctx context.Context, m *manager.Manager, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("manager list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := m.SyncRegistry(ctx); err != nil {
		fmt.Fprintln(stderr, "golder manager:", err)
		return 1
	}
	workers := m.Workers()
	if *jsonOut {
		return writeJSON(stdout, workers, stderr)
	}
	writeWorkerTable(stdout, workers)
	return 0
}

func runCreate(ctx context.Context, m *manager.Manager, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("manager create", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var req manager.CreateWorkerRequest
	var capabilities string
	fs.StringVar(&req.Name, "name", "", "worker name")
	fs.StringVar(&req.Project, "project", "", "project directory")
	fs.StringVar(&req.Provider, "provider", "", "provider")
	fs.StringVar(&req.Model, "model", "", "model")
	fs.StringVar(&req.Thinking, "thinking", "", "thinking level")
	fs.StringVar(&req.Workspace, "workspace", "", "existing workspace")
	fs.StringVar(&req.Role, "role", "", "worker role")
	fs.StringVar(&req.Template, "template", "", "worker template")
	fs.StringVar(&capabilities, "capabilities", "", "comma-separated capabilities")
	jsonOut := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if req.Name == "" || req.Project == "" {
		fmt.Fprintln(stderr, "golder manager create: --name and --project are required")
		return 2
	}
	if capabilities != "" {
		req.Capabilities = strings.Split(capabilities, ",")
	}
	worker, err := m.CreateWorker(ctx, req)
	if err != nil {
		fmt.Fprintln(stderr, "golder manager:", err)
		return 1
	}
	if *jsonOut {
		return writeJSON(stdout, worker, stderr)
	}
	fmt.Fprintf(stdout, "created %s  %s  %s\n", worker.ID, worker.Status, worker.Project)
	return 0
}

func runAssign(ctx context.Context, m *manager.Manager, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("manager assign", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var taskID, workerID, goal, repo, mode string
	fs.StringVar(&taskID, "task", "", "existing task id")
	fs.StringVar(&workerID, "worker", "", "worker id")
	fs.StringVar(&goal, "goal", "", "goal for a new task")
	fs.StringVar(&repo, "repo", "", "repository root for a write task")
	fs.StringVar(&mode, "mode", "read", "read or write")
	wait := fs.Bool("wait", true, "wait until review, done, failed or blocked")
	timeout := fs.Duration("timeout", 30*time.Minute, "maximum wait")
	jsonOut := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if workerID == "" || (taskID == "" && goal == "") || (taskID != "" && goal != "") {
		fmt.Fprintln(stderr, "golder manager assign: --worker and exactly one of --goal/--task are required")
		return 2
	}
	if taskID == "" {
		task, err := m.CreateTask(ctx, manager.CreateTaskRequest{Goal: goal, Assignee: workerID, Repo: repo, Mode: mode})
		if err != nil {
			fmt.Fprintln(stderr, "golder manager:", err)
			return 1
		}
		taskID = task.ID
	}
	task, err := m.AssignTask(ctx, taskID, workerID)
	if err != nil {
		fmt.Fprintln(stderr, "golder manager:", err)
		return 1
	}
	if *wait {
		task, err = waitForTask(ctx, m, task.ID, *timeout)
		if err != nil {
			fmt.Fprintln(stderr, "golder manager:", err)
			return 1
		}
	}
	return printTask(stdout, stderr, task, *jsonOut)
}

func runAnswer(ctx context.Context, m *manager.Manager, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("manager answer", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var taskID, questionID, answer string
	fs.StringVar(&taskID, "task", "", "task id")
	fs.StringVar(&questionID, "question", "", "question id")
	fs.StringVar(&answer, "answer", "", "answer text")
	reject := fs.Bool("reject", false, "reject the question")
	wait := fs.Bool("wait", true, "wait until the worker settles again")
	timeout := fs.Duration("timeout", 30*time.Minute, "maximum wait")
	jsonOut := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if taskID == "" || questionID == "" || answer == "" {
		fmt.Fprintln(stderr, "golder manager answer: --task, --question and --answer are required")
		return 2
	}
	task, err := m.AnswerQuestion(ctx, manager.AnswerRequest{TaskID: taskID, QuestionID: questionID, Answer: answer, Reject: *reject})
	if err != nil {
		fmt.Fprintln(stderr, "golder manager:", err)
		return 1
	}
	if *wait {
		task, err = waitForTask(ctx, m, task.ID, *timeout)
		if err != nil {
			fmt.Fprintln(stderr, "golder manager:", err)
			return 1
		}
	}
	return printTask(stdout, stderr, task, *jsonOut)
}

func runReview(ctx context.Context, m *manager.Manager, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("manager review", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var taskID, verdict, comments, evidence string
	fs.StringVar(&taskID, "task", "", "task id")
	fs.StringVar(&verdict, "verdict", "", "approve, needs_changes or reject")
	fs.StringVar(&comments, "comments", "", "comma-separated review comments")
	fs.StringVar(&evidence, "requested-evidence", "", "comma-separated evidence requests")
	jsonOut := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if taskID == "" || verdict == "" {
		fmt.Fprintln(stderr, "golder manager review: --task and --verdict are required")
		return 2
	}
	task, err := m.ReviewTask(ctx, taskID, manager.ReviewRequest{Verdict: verdict, Comments: splitCSV(comments), RequestedEvidence: splitCSV(evidence)})
	if err != nil {
		fmt.Fprintln(stderr, "golder manager:", err)
		return 1
	}
	return printTask(stdout, stderr, task, *jsonOut)
}

func runDismiss(ctx context.Context, m *manager.Manager, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("manager dismiss", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "emit JSON")
	orphans := fs.Bool("orphans", false, "close every task that can no longer progress")
	includeReview := fs.Bool("include-review", false, "with --orphans, also close reviewed work whose worker is gone")
	minAge := fs.Duration("min-age", 0, "with --orphans, skip tasks touched more recently than this")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *orphans {
		if fs.NArg() != 0 {
			fmt.Fprintln(stderr, "golder manager dismiss: --orphans takes no task id")
			return 2
		}
		closed, err := m.DismissOrphans(ctx, manager.DismissOrphansRequest{IncludeReview: *includeReview, MinAge: *minAge})
		if err != nil {
			fmt.Fprintln(stderr, "golder manager:", err)
			return 1
		}
		for _, task := range closed {
			if code := printTask(stdout, stderr, task, *jsonOut); code != 0 {
				return code
			}
		}
		if len(closed) == 0 {
			fmt.Fprintln(stdout, "no tasks to dismiss")
		}
		return 0
	}
	if *includeReview || *minAge != 0 {
		fmt.Fprintln(stderr, "golder manager dismiss: --include-review and --min-age require --orphans")
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "golder manager dismiss: task id required")
		return 2
	}
	task, err := m.DismissTask(ctx, fs.Arg(0))
	if err != nil {
		fmt.Fprintln(stderr, "golder manager:", err)
		return 1
	}
	return printTask(stdout, stderr, task, *jsonOut)
}

func runReopen(ctx context.Context, m *manager.Manager, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("manager reopen", flag.ContinueOnError)
	fs.SetOutput(stderr)
	wait := fs.Bool("wait", true, "wait until the worker settles again")
	timeout := fs.Duration("timeout", 30*time.Minute, "maximum wait")
	jsonOut := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "golder manager reopen: task id required")
		return 2
	}
	task, err := m.ReopenTask(ctx, fs.Arg(0))
	if err != nil {
		fmt.Fprintln(stderr, "golder manager:", err)
		return 1
	}
	if *wait {
		task, err = waitForTask(ctx, m, task.ID, *timeout)
		if err != nil {
			fmt.Fprintln(stderr, "golder manager:", err)
			return 1
		}
	}
	return printTask(stdout, stderr, task, *jsonOut)
}

func waitForTask(ctx context.Context, m *manager.Manager, taskID string, timeout time.Duration) (manager.Task, error) {
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	task, err := m.Wait(waitCtx, taskID)
	if err != nil {
		return task, fmt.Errorf("waiting for task %s: %w", taskID, err)
	}
	return task, nil
}

func printTask(stdout, stderr io.Writer, task manager.Task, jsonOut bool) int {
	if jsonOut {
		return writeJSON(stdout, task, stderr)
	}
	fmt.Fprintf(stdout, "%s  %s  %s\n", task.ID, task.Status, task.Goal)
	return 0
}

func splitCSV(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	out := parts[:0]
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func runLifecycle(ctx context.Context, m *manager.Manager, action string, args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintf(stderr, "golder manager %s: worker id required\n", action)
		return 2
	}
	var err error
	switch action {
	case "start":
		err = m.StartWorker(ctx, args[0])
	case "stop":
		err = m.StopWorker(ctx, args[0])
	}
	if err != nil {
		fmt.Fprintln(stderr, "golder manager:", err)
		return 1
	}
	fmt.Fprintf(stdout, "%s %s\n", action, args[0])
	return 0
}

func runDestroy(ctx context.Context, m *manager.Manager, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("manager destroy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	force := fs.Bool("force", false, "destroy even when tasks are active")
	instance := fs.String("instance", "", "exact worker instance from manager list --json")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 || *instance == "" {
		fmt.Fprintln(stderr, "golder manager destroy: --instance and worker id are required; see manager list --json")
		return 2
	}
	if err := m.DestroyWorkerInstance(ctx, fs.Arg(0), *instance, *force); err != nil {
		fmt.Fprintln(stderr, "golder manager:", err)
		return 1
	}
	fmt.Fprintf(stdout, "destroyed %s\n", fs.Arg(0))
	return 0
}

// runTasksReadOnly answers the same query from the on-disk projection, without
// the writer lease. This is the form the CLI uses: taking the lease would refuse
// the read exactly when it is most wanted — while a manager owns the session.
func runTasksReadOnly(root string, args []string, stdout, stderr io.Writer) int {
	jsonOut, code := parseTasksFlags(args, stderr)
	if code != 0 {
		return code
	}
	tasks, err := manager.ReadTasks(root)
	if err != nil {
		fmt.Fprintln(stderr, "golder manager:", err)
		return 1
	}
	return printTasks(stdout, stderr, tasks, jsonOut)
}

func parseTasksFlags(args []string, stderr io.Writer) (bool, int) {
	fs := flag.NewFlagSet("manager tasks", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args); err != nil {
		return false, 2
	}
	return *jsonOut, 0
}

// printTasks is the single renderer both paths use, so a live read and a
// lock-free read can never disagree about what "tasks" prints.
func printTasks(stdout, stderr io.Writer, tasks []manager.Task, jsonOut bool) int {
	if jsonOut {
		return writeJSON(stdout, tasks, stderr)
	}
	w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "TASK\tSTATUS\tWORKER\tGOAL")
	for _, task := range tasks {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", task.ID, task.Status, task.Assignee, task.Goal)
	}
	_ = w.Flush()
	return 0
}

func writeWorkerTable(out io.Writer, workers []manager.Worker) {
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "WORKER\tSTATUS\tPROJECT\tMODEL")
	for _, worker := range workers {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", worker.ID, worker.Status, worker.Project, worker.Model)
	}
	_ = w.Flush()
}

func writeTaskTable(out io.Writer, tasks []manager.Task) {
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "TASK\tSTATUS\tWORKER\tGOAL")
	for _, task := range tasks {
		status := string(task.Status)
		if task.BlockedReason != "" {
			status += " (" + task.BlockedReason + ")"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", task.ID, status, task.Assignee, task.Goal)
	}
	_ = w.Flush()
}

func writeJSON(out io.Writer, value any, stderr io.Writer) int {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	if err := enc.Encode(value); err != nil {
		fmt.Fprintln(stderr, "golder manager:", err)
		return 1
	}
	return 0
}
