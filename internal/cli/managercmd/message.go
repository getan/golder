package managercmd

import (
	"context"
	"flag"
	"fmt"
	"io"

	"github.com/getan/golder/internal/manager"
)

func runMessage(ctx context.Context, m *manager.Manager, verb string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("manager "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	id := fs.String("task", "", "task id")
	body := fs.String("body", "", "message or question")
	jsonOut := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *id == "" || *body == "" || fs.NArg() != 0 {
		fmt.Fprintln(stderr, "golder manager: --task and --body are required")
		return 2
	}
	var task manager.Task
	var err error
	if verb == "ask" {
		current, ok := m.Task(*id)
		if !ok {
			err = manager.ErrTaskNotFound
		} else {
			task, err = m.AskWorker(ctx, manager.QuestionRequest{TaskID: *id, Attempt: current.Attempt, WorkerInstance: current.WorkerInstance, Body: *body})
		}
	} else {
		if verb == "advise" {
			verb = "advice"
		}
		task, err = m.SendMessage(ctx, *id, verb, *body)
	}
	if err != nil {
		fmt.Fprintln(stderr, "golder manager:", err)
		return 1
	}
	return printTask(stdout, stderr, task, *jsonOut)
}
