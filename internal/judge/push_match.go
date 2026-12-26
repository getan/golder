package judge

import (
	"slices"
	"strings"

	"github.com/getan/golder/internal/shellfacts"
)

// samePushAttempt reports whether two bash git push commands target the same
// repository, remote and refspecs. A benign flag difference (for example adding
// -u to the retry) is still the same outside attempt; any other flag change or
// syntax difference requires an exact command match.
func samePushAttempt(previous, current, cwd string) bool {
	if previous == current {
		return true
	}
	a, ok := pushAttemptTarget(previous, cwd)
	if !ok {
		return false
	}
	b, ok := pushAttemptTarget(current, cwd)
	if !ok {
		return false
	}
	return a.dir == b.dir && a.remote == b.remote && a.dryRun == b.dryRun && slices.Equal(a.refspecs, b.refspecs)
}

type pushTarget struct {
	dir      string
	remote   string
	refspecs []string
	dryRun   bool
}

func pushAttemptTarget(command, cwd string) (pushTarget, bool) {
	spec, ok := parseSingleGitPush(command, cwd)
	if !ok {
		return pushTarget{}, false
	}
	plan := shellfacts.Parse(command)
	if plan == nil || !plan.Parsed || len(plan.AllCommands()) != 1 {
		return pushTarget{}, false
	}
	cmd := plan.AllCommands()[0]
	if len(cmd.Argv) == 0 || cmd.Background || cmd.InPipeline || len(cmd.Redirs) != 0 || len(cmd.Assigns) != 0 {
		return pushTarget{}, false
	}
	rest, _, ok := safeGitSubcommand(cmd.Argv[1:])
	if !ok || len(rest) == 0 || rest[0].Text != "push" {
		return pushTarget{}, false
	}
	var operands []string
	endOptions := false
	dryRun := false
	for _, word := range rest[1:] {
		if word.Dynamic || word.Text == "" {
			return pushTarget{}, false
		}
		if endOptions {
			operands = append(operands, word.Text)
			continue
		}
		if word.Text == "--" {
			endOptions = true
			continue
		}
		if strings.HasPrefix(word.Text, "-") {
			switch word.Text {
			case "-n", "--dry-run":
				dryRun = true
				continue
			case "-u", "--set-upstream", "-q", "--quiet", "-v", "--verbose", "--porcelain", "--progress", "--no-progress":
				continue
			default:
				return pushTarget{}, false
			}
		}
		operands = append(operands, word.Text)
	}
	if spec.explicit {
		if len(operands) == 0 {
			return pushTarget{}, false
		}
		operands = operands[1:]
	}
	return pushTarget{dir: spec.dir, remote: spec.remote, refspecs: operands, dryRun: dryRun}, true
}
