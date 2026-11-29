package appsession

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	pathpkg "path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/getan/golder/internal/proc"
)

const (
	// maxPatchBytes bounds the diff handed to the view and the subprocess output
	// retained in memory.
	maxPatchBytes = 2 << 20
	// The file list is useful well before an enormous generated tree is. Keep
	// status bounded and let the user narrow the repository outside the GUI.
	maxGitStatusBytes = 4 << 20
	maxChangedFiles   = 2000
)

// Changes returns the project's unstaged status list. File patches are loaded
// separately through FileDiff so opening the drawer never builds every diff.
// A directory that is not a Git repository reports so instead of an error,
// because the drawer is always available.
func (c *Controller) Changes(ctx context.Context) (Changes, error) {
	return c.ChangesFor(ctx, ChangesUnstaged)
}

// ChangesFor returns either working-tree (unstaged) or index (staged) changes.
// Keeping those views separate mirrors Git and prevents a combined HEAD diff
// from making a file look accepted when it still has unstaged edits.
func (c *Controller) ChangesFor(ctx context.Context, view ChangeView) (Changes, error) {
	if view != ChangesStaged {
		view = ChangesUnstaged
	}
	c.mu.Lock()
	cwd := c.cwd
	c.mu.Unlock()
	if cwd == "" {
		return Changes{View: view, NotGitRepo: true}, nil
	}
	repoRoot, err := runGit(ctx, cwd, "rev-parse", "--show-toplevel")
	if err != nil {
		return Changes{Project: cwd, View: view, NotGitRepo: true}, nil
	}
	repoRoot = strings.TrimSpace(repoRoot)
	if repoRoot == "" {
		return Changes{Project: cwd, View: view, NotGitRepo: true}, nil
	}

	out := Changes{Project: cwd, RepoRoot: repoRoot, View: view}
	// The branch, its upstream and the divergence between them come back with the
	// status list instead of from three more Git processes: each one is only a
	// process spawn before it has read anything, and on Windows that spawn alone
	// costs a sixth of a second.
	status, err := runGitBounded(ctx, repoRoot, maxGitStatusBytes,
		"status", "--porcelain=v1", "--branch", "-z", "--untracked-files=all")
	if err != nil {
		return out, err
	}
	header, status := splitStatusHeader(status)
	out.Branch, out.Upstream, out.Ahead, out.Behind = parseStatusBranch(header)
	if out.Branch == "" {
		// A detached HEAD has no branch name in the header; the short commit is
		// what the drawer shows instead, and only that case pays for it.
		if commit, commitErr := runGit(ctx, repoRoot, "rev-parse", "--short", "HEAD"); commitErr == nil {
			out.Branch = strings.TrimSpace(commit)
		}
	}
	out.TotalFiles = statusFileCount(status)
	out.StagedFiles = len(parseStatusView(status, ChangesStaged))
	out.Files = parseStatusView(status, view)
	if len(status) >= maxGitStatusBytes || len(out.Files) > maxChangedFiles {
		out.Truncated = true
	}
	if len(out.Files) > maxChangedFiles {
		out.Files = out.Files[:maxChangedFiles]
	}
	numstatArgs := []string{"diff", "--numstat", "-z"}
	if view == ChangesStaged {
		numstatArgs = append(numstatArgs, "--cached")
	}
	stats := map[string][2]int{}
	if numstat, statErr := runGit(ctx, repoRoot, numstatArgs...); statErr == nil {
		stats = parseNumstat(numstat)
	}
	for i := range out.Files {
		if stat, ok := stats[out.Files[i].Path]; ok {
			out.Files[i].Added, out.Files[i].Deleted = stat[0], stat[1]
		}
		out.Added += out.Files[i].Added
		out.Deleted += out.Files[i].Deleted
	}
	return out, nil
}

// splitStatusHeader separates the branch header that --branch puts first in a
// NUL-delimited status: "## main...origin/main [ahead 1, behind 2]".
func splitStatusHeader(status string) (header, rest string) {
	if !strings.HasPrefix(status, "## ") {
		return "", status
	}
	if i := strings.IndexByte(status, 0); i >= 0 {
		return strings.TrimPrefix(status[:i], "## "), status[i+1:]
	}
	return strings.TrimPrefix(status, "## "), ""
}

// parseStatusBranch reads the branch header into the branch, its upstream and
// how far the two have diverged. An unborn or detached HEAD yields no branch, so
// the caller can fall back to naming the commit.
func parseStatusBranch(header string) (branch, upstream string, ahead, behind int) {
	if header == "" || strings.HasPrefix(header, "HEAD (no branch)") {
		return "", "", 0, 0
	}
	header = strings.TrimSpace(strings.TrimPrefix(header, "No commits yet on "))
	header = strings.TrimSpace(strings.TrimPrefix(header, "Initial commit on "))
	var counts string
	if i := strings.Index(header, " ["); i >= 0 {
		counts = strings.TrimSuffix(header[i+2:], "]")
		header = header[:i]
	}
	branch = header
	if i := strings.Index(header, "..."); i >= 0 {
		branch, upstream = header[:i], header[i+3:]
	}
	for _, part := range strings.Split(counts, ",") {
		fields := strings.Fields(part)
		if len(fields) != 2 {
			continue
		}
		n, err := strconv.Atoi(fields[1])
		if err != nil {
			continue
		}
		switch fields[0] {
		case "ahead":
			ahead = n
		case "behind":
			behind = n
		}
	}
	return branch, upstream, ahead, behind
}

// FileDiff lazily loads one file only. It never builds a repository-wide patch,
// and the subprocess writer discards bytes beyond maxPatchBytes.
func (c *Controller) FileDiff(ctx context.Context, view ChangeView, path string) (FileDiff, error) {
	if view != ChangesStaged {
		view = ChangesUnstaged
	}
	path = cleanRepositoryPath(path)
	if !validRepositoryPath(path) {
		return FileDiff{}, errors.New("invalid repository path")
	}
	repoRoot, err := c.repoRoot(ctx)
	if err != nil {
		return FileDiff{}, err
	}
	var patch string
	if view == ChangesUnstaged {
		if _, trackedErr := runGit(ctx, repoRoot, "ls-files", "--error-unmatch", "--", path); trackedErr != nil {
			if ctx.Err() != nil {
				return FileDiff{}, ctx.Err()
			}
			patch, err = runGitNoIndex(ctx, repoRoot, maxPatchBytes, path)
		} else {
			paths := c.statusPaths(ctx, repoRoot, path)
			args := append([]string{"diff", "--no-color", "--unified=3", "--"}, paths...)
			patch, err = runGitBounded(ctx, repoRoot, maxPatchBytes, args...)
		}
	} else {
		paths := c.statusPaths(ctx, repoRoot, path)
		args := append([]string{"diff", "--no-color", "--unified=3", "--cached", "--"}, paths...)
		patch, err = runGitBounded(ctx, repoRoot, maxPatchBytes, args...)
	}
	if err != nil {
		return FileDiff{}, err
	}
	added, deleted := countDiffLines(patch)
	return FileDiff{Path: path, Patch: patch, Added: added, Deleted: deleted, Truncated: len(patch) >= maxPatchBytes}, nil
}

func parseStatusView(status string, view ChangeView) []FileStatus {
	records := strings.Split(status, "\x00")
	files := make([]FileStatus, 0, len(records))
	for i := 0; i < len(records); i++ {
		record := records[i]
		if len(record) < 4 {
			continue
		}
		code, path := record[:2], record[3:]
		if code[0] == 'R' || code[0] == 'C' || code[1] == 'R' || code[1] == 'C' {
			// Porcelain -z emits the old path as the next NUL record. The first
			// record carries the destination, which is the actionable path.
			i++
		}
		var state byte
		if view == ChangesStaged {
			if code[0] != ' ' && code[0] != '?' {
				state = code[0]
			}
		} else if code == "??" {
			state = '?'
		} else if code[1] != ' ' {
			state = code[1]
		}
		if state != 0 {
			files = append(files, FileStatus{Path: path, Status: string(state)})
		}
	}
	return files
}

func statusFileCount(status string) int {
	records := strings.Split(status, "\x00")
	count := 0
	for i := 0; i < len(records); i++ {
		record := records[i]
		if len(record) < 4 {
			continue
		}
		count++
		code := record[:2]
		if code[0] == 'R' || code[0] == 'C' || code[1] == 'R' || code[1] == 'C' {
			i++
		}
	}
	return count
}

func parseNumstat(numstat string) map[string][2]int {
	stats := map[string][2]int{}
	records := strings.Split(numstat, "\x00")
	for i := 0; i < len(records); i++ {
		fields := strings.SplitN(records[i], "\t", 3)
		if len(fields) != 3 {
			continue
		}
		path := fields[2]
		if path == "" && i+2 < len(records) {
			path = records[i+2]
			i += 2
		}
		added, _ := strconv.Atoi(fields[0])
		deleted, _ := strconv.Atoi(fields[1])
		stats[path] = [2]int{added, deleted}
	}
	return stats
}

func runGitNoIndex(ctx context.Context, repoRoot string, limit int, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := proc.CommandContext(ctx, "git", "diff", "--no-index", "--no-color", "--unified=3", "--", os.DevNull, path)
	cmd.Dir = repoRoot
	cmd.Env = append(cmd.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_PAGER=cat", "GIT_TERMINAL_PROMPT=0")
	stdout := boundedBuffer{limit: limit}
	cmd.Stdout = &stdout
	err := cmd.Run()
	var exitErr *exec.ExitError
	if err != nil && (!errors.As(err, &exitErr) || exitErr.ExitCode() != 1) {
		return "", err
	}
	return stdout.String(), nil
}

// SetAllStaged stages or unstages every path in the active repository without
// modifying working-tree contents.
func (c *Controller) SetAllStaged(ctx context.Context, staged bool) error {
	repoRoot, err := c.repoRoot(ctx)
	if err != nil {
		return err
	}
	if staged {
		_, err = runGit(ctx, repoRoot, "add", "-A", "--", ".")
		return err
	}
	return unstage(ctx, repoRoot, ".")
}

// SetFileStaged stages or unstages one status path from the active repository.
func (c *Controller) SetFileStaged(ctx context.Context, path string, staged bool) error {
	path = cleanRepositoryPath(path)
	if !validRepositoryPath(path) {
		return errors.New("invalid repository path")
	}
	repoRoot, err := c.repoRoot(ctx)
	if err != nil {
		return err
	}
	paths := c.statusPaths(ctx, repoRoot, path)
	if staged {
		args := append([]string{"add", "-A", "--"}, paths...)
		_, err = runGit(ctx, repoRoot, args...)
		return err
	}
	return unstage(ctx, repoRoot, paths...)
}

func (c *Controller) statusPaths(ctx context.Context, repoRoot, path string) []string {
	status, err := runGit(ctx, repoRoot, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return []string{path}
	}
	records := strings.Split(status, "\x00")
	for i := 0; i < len(records); i++ {
		record := records[i]
		if len(record) < 4 {
			continue
		}
		code, current := record[:2], record[3:]
		renamed := code[0] == 'R' || code[0] == 'C' || code[1] == 'R' || code[1] == 'C'
		if renamed && i+1 < len(records) {
			original := cleanRepositoryPath(records[i+1])
			i++
			if current == path && validRepositoryPath(original) {
				return []string{path, original}
			}
		}
	}
	return []string{path}
}

// cleanRepositoryPath normalizes a Git path to slash form. Git reports paths
// with '/', including on Windows; filepath.Clean would turn them into '\' and
// break the lazy-diff selection guard that compares the result with the status
// list.
func cleanRepositoryPath(raw string) string {
	return pathpkg.Clean(filepath.ToSlash(strings.TrimSpace(raw)))
}

func validRepositoryPath(path string) bool {
	path = filepath.ToSlash(path)
	return path != "" && path != "." && path != ".." &&
		!filepath.IsAbs(path) && !pathpkg.IsAbs(path) &&
		!strings.HasPrefix(path, "../") && strings.IndexByte(path, 0) < 0
}

func (c *Controller) repoRoot(ctx context.Context) (string, error) {
	c.mu.Lock()
	cwd := c.cwd
	c.mu.Unlock()
	root, err := runGit(ctx, cwd, "rev-parse", "--show-toplevel")
	if err != nil || strings.TrimSpace(root) == "" {
		return "", errors.New("current project is not a Git repository")
	}
	return strings.TrimSpace(root), nil
}

func unstage(ctx context.Context, repoRoot string, paths ...string) error {
	if _, err := runGit(ctx, repoRoot, "rev-parse", "--verify", "HEAD"); err == nil {
		args := append([]string{"reset", "-q", "HEAD", "--"}, paths...)
		_, err = runGit(ctx, repoRoot, args...)
		return err
	}
	args := append([]string{"rm", "--cached", "-r", "-q", "--ignore-unmatch", "--"}, paths...)
	_, err := runGit(ctx, repoRoot, args...)
	return err
}

// ChangedFiles returns just the file list, for a cheap status refresh.
func (c *Controller) ChangedFiles(ctx context.Context) ([]FileStatus, error) {
	ch, err := c.Changes(ctx)
	if err != nil {
		return nil, err
	}
	return ch.Files, nil
}

func countDiffLines(patch string) (added, deleted int) {
	for _, line := range strings.Split(patch, "\n") {
		switch {
		case strings.HasPrefix(line, "+++"), strings.HasPrefix(line, "---"):
			continue
		case strings.HasPrefix(line, "+"):
			added++
		case strings.HasPrefix(line, "-"):
			deleted++
		}
	}
	return added, deleted
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	return runGitBounded(ctx, dir, 1<<20, args...)
}

func runGitBounded(ctx context.Context, dir string, limit int, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := proc.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	// Local status/diff commands need neither a credential prompt nor a pager.
	cmd.Env = append(cmd.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_PAGER=cat", "GIT_TERMINAL_PROMPT=0", "GIT_LITERAL_PATHSPECS=1")
	stdout := boundedBuffer{limit: limit}
	stderr := boundedBuffer{limit: 64 << 10}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), err
	}
	return stdout.String(), nil
}

type boundedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	original := len(p)
	remaining := b.limit - b.Len()
	if remaining > 0 {
		if len(p) > remaining {
			p = p[:remaining]
		}
		_, _ = b.Buffer.Write(p)
	}
	// Report the full input consumed so os/exec keeps draining the pipe while
	// bytes beyond the UI limit are discarded.
	return original, nil
}

// relPath renders a path relative to the project for display.
func relPath(root, path string) string {
	if rel, err := filepath.Rel(root, path); err == nil {
		return rel
	}
	return path
}

// timeNowMillis is the compaction checkpoint stamp.
func timeNowMillis() int64 { return time.Now().UnixMilli() }

// ParseDiffStat reads the summary line git prints after a diff, if present.
func ParseDiffStat(patch string) (files, added, deleted int) {
	for _, line := range strings.Split(patch, "\n") {
		if !strings.HasPrefix(line, " ") || !strings.Contains(line, "changed") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 4 {
			files, _ = strconv.Atoi(fields[0])
		}
	}
	return files, added, deleted
}
