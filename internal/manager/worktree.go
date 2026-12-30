package manager

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/getan/golder/internal/golderhome"
	"github.com/getan/golder/internal/permissions"
)

type limitedOutput struct {
	buf   bytes.Buffer
	limit int
}

func (b *limitedOutput) Write(p []byte) (int, error) {
	if b.limit > 0 && b.buf.Len() < b.limit {
		take := min(len(p), b.limit-b.buf.Len())
		_, _ = b.buf.Write(p[:take])
	}
	return len(p), nil
}

const (
	WorkspaceModeShared   = "shared"
	WorkspaceModeWorktree = "worktree"
)

type workerWorkspaceInfo struct {
	Mode       string
	Worktree   string
	Project    string
	Source     string
	Branch     string
	BaseCommit string
	GitDir     string
	CommonDir  string
}

// WorktreeSnapshot is the immutable Git object set reviewed for one worktree
// task. Project is the path below the worktree root that the task owns.
type WorktreeSnapshot struct {
	Head    string `json:"head,omitempty"`
	Commit  string `json:"commit,omitempty"`
	Tree    string `json:"tree,omitempty"`
	Project string `json:"project,omitempty"`
}

var worktreeNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,47}$`)

var reservedBoardNames = map[string]bool{
	"you": true, "all": true, "coordinator": true, "monitor": true,
}

func validateWorkerName(name string) error {
	if !worktreeNameRE.MatchString(name) {
		return errors.New("manager: invalid worker name")
	}
	if reservedBoardNames[strings.ToLower(name)] {
		return fmt.Errorf("manager: worker name %q is reserved", name)
	}
	return nil
}

func runGitEnv(ctx context.Context, dir string, extraEnv []string, args ...string) (string, error) {
	return gitOutput(ctx, dir, extraEnv, 64<<10, args...)
}

func gitOutput(ctx context.Context, dir string, extraEnv []string, limit int, args ...string) (string, error) {
	safeArgs := []string{"-C", dir, "--literal-pathspecs", "-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false", "-c", "commit.gpgsign=false"}
	cmd := exec.CommandContext(ctx, "git", append(safeArgs, args...)...)
	// Never let an inherited Git invocation redirect the checkout or index.
	for _, item := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(item), "GIT_") {
			cmd.Env = append(cmd.Env, item)
		}
	}
	cmd.Env = append(cmd.Env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=",
		"GIT_SSH_COMMAND=false",
	)
	cmd.Env = append(cmd.Env, extraEnv...)
	out, diagnostic := &limitedOutput{limit: limit}, &limitedOutput{limit: 4096}
	cmd.Stdout, cmd.Stderr = out, diagnostic
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, Brief(diagnostic.buf.String(), 200))
	}
	return strings.TrimSpace(out.buf.String()), nil
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	return runGitEnv(ctx, dir, nil, args...)
}

func runGitLimited(ctx context.Context, dir string, limit int, args ...string) (string, error) {
	return gitOutput(ctx, dir, nil, limit, args...)
}

func checkNoSymlinkAncestor(path string) error {
	current := path
	for {
		info, err := os.Lstat(current)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return errors.New("manager: worktree parent contains a symlink")
			}
			resolved, err := filepath.EvalSymlinks(current)
			if err != nil || resolved != current {
				return errors.New("manager: worktree parent contains a symlink")
			}
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return nil
		}
		current = parent
	}
}

func (m *Manager) prepareWorkerWorkspace(ctx context.Context, req *CreateWorkerRequest) (workerWorkspaceInfo, func(), error) {
	if err := validateWorkerName(req.Name); err != nil {
		return workerWorkspaceInfo{}, nil, err
	}
	mode := req.WorkspaceMode
	if mode == "" {
		mode = WorkspaceModeShared
	}
	if mode != WorkspaceModeShared && mode != WorkspaceModeWorktree {
		return workerWorkspaceInfo{}, nil, fmt.Errorf("manager: workspace mode must be %s or %s", WorkspaceModeShared, WorkspaceModeWorktree)
	}
	if mode == WorkspaceModeShared {
		return workerWorkspaceInfo{Mode: mode}, nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	root, err := runGit(ctx, req.Project, "rev-parse", "--show-toplevel")
	if err != nil {
		return workerWorkspaceInfo{}, nil, errors.New("manager: worktree mode requires a git repository")
	}
	base, err := runGit(ctx, root, "rev-parse", "HEAD")
	if err != nil {
		return workerWorkspaceInfo{}, nil, errors.New("manager: worktree mode requires an initial commit")
	}
	absProject, err := filepath.Abs(req.Project)
	if err != nil {
		return workerWorkspaceInfo{}, nil, err
	}
	if resolved, err := filepath.EvalSymlinks(absProject); err == nil {
		absProject = resolved
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return workerWorkspaceInfo{}, nil, err
	}
	if resolved, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = resolved
	}
	root = absRoot
	rel, err := filepath.Rel(root, absProject)
	if err != nil || strings.HasPrefix(rel, "..") {
		return workerWorkspaceInfo{}, nil, errors.New("manager: worker project is outside its git repository")
	}
	// Keep working copies outside the repository and outside Golder's private
	// state directory: a sibling of the repository root is visible to the user
	// as a real checkout and cannot widen the original project's grant.
	session := filepath.Base(m.root)
	if !worktreeNameRE.MatchString(session) {
		return workerWorkspaceInfo{}, nil, errors.New("manager: invalid manager session name for worktree")
	}
	dest := filepath.Join(filepath.Dir(root), ".golder-worktrees", session, req.Name)
	dest = filepath.Clean(dest)
	if permissions.InsideResolved(root, dest) {
		return workerWorkspaceInfo{}, nil, errors.New("manager: worktree target is inside the project repository")
	}
	if state := golderhome.Dir(); state != "" && permissions.InsideResolved(state, dest) {
		return workerWorkspaceInfo{}, nil, errors.New("manager: worktree target is inside Golder state")
	}
	if info, err := os.Lstat(dest); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return workerWorkspaceInfo{}, nil, errors.New("manager: worktree target is a symlink")
		}
		return workerWorkspaceInfo{}, nil, fmt.Errorf("manager: worktree %s already exists", Brief(dest, 160))
	} else if !errors.Is(err, os.ErrNotExist) {
		return workerWorkspaceInfo{}, nil, err
	}
	sum := sha256.Sum256([]byte(m.root + "\x00" + req.Name))
	branch := "swarm/" + req.Name + "-" + hex.EncodeToString(sum[:3])
	if err := checkNoSymlinkAncestor(filepath.Dir(dest)); err != nil {
		return workerWorkspaceInfo{}, nil, err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return workerWorkspaceInfo{}, nil, err
	}
	resolvedParent, err := filepath.EvalSymlinks(filepath.Dir(dest))
	if err != nil || resolvedParent != filepath.Dir(dest) {
		return workerWorkspaceInfo{}, nil, errors.New("manager: worktree parent contains a symlink")
	}
	if _, err := runGit(ctx, root, "worktree", "add", "-b", branch, dest, "HEAD"); err != nil {
		return workerWorkspaceInfo{}, nil, errors.New("manager: create worker worktree failed: " + Brief(err.Error(), 180))
	}
	project := dest
	if rel != "." && rel != "" {
		project = filepath.Join(dest, rel)
		info, err := os.Stat(project)
		if err != nil || !info.IsDir() {
			_, _ = runGit(context.Background(), root, "worktree", "remove", "--force", dest)
			_, _ = runGit(context.Background(), root, "branch", "-D", branch)
			return workerWorkspaceInfo{}, nil, errors.New("manager: worktree does not contain the project subdirectory")
		}
		resolvedProject, err := filepath.EvalSymlinks(project)
		if err != nil || resolvedProject != project || !permissions.InsideResolved(dest, project) {
			_, _ = runGit(context.Background(), root, "worktree", "remove", "--force", dest)
			_, _ = runGit(context.Background(), root, "branch", "-D", branch)
			return workerWorkspaceInfo{}, nil, errors.New("manager: worktree project escapes its checkout")
		}
	}
	req.Project = project
	cleanup := func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _ = runGit(cleanupCtx, root, "worktree", "remove", "--force", dest)
		_, _ = runGit(cleanupCtx, root, "branch", "-D", branch)
	}
	gitDir, err := runGit(ctx, dest, "rev-parse", "--path-format=absolute", "--git-dir")
	if err != nil {
		_, _ = runGit(context.Background(), root, "worktree", "remove", "--force", dest)
		_, _ = runGit(context.Background(), root, "branch", "-D", branch)
		return workerWorkspaceInfo{}, nil, errors.New("manager: resolve worker worktree git dir: " + Brief(err.Error(), 180))
	}
	commonDir, err := runGit(ctx, dest, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		_, _ = runGit(context.Background(), root, "worktree", "remove", "--force", dest)
		_, _ = runGit(context.Background(), root, "branch", "-D", branch)
		return workerWorkspaceInfo{}, nil, errors.New("manager: resolve worker worktree common dir: " + Brief(err.Error(), 180))
	}
	return workerWorkspaceInfo{Mode: mode, Worktree: dest, Project: project, Source: absProject, Branch: branch, BaseCommit: base,
		GitDir: filepath.Clean(gitDir), CommonDir: filepath.Clean(commonDir)}, cleanup, nil
}

func worktreePathGrants(worker Worker) []PathGrant {
	if worker.WorkspaceMode != WorkspaceModeWorktree || worker.Worktree == "" {
		return nil
	}
	var out []PathGrant
	if worker.WorktreeGitDir != "" {
		out = append(out, PathGrant{Path: worker.WorktreeGitDir, Allow: "r", Scope: "dir", WorkerID: worker.ID, Source: "worktree gitdir read"})
	}
	if worker.WorktreeCommonDir != "" {
		common := worker.WorktreeCommonDir
		out = append(out,
			PathGrant{Path: filepath.Join(common, "config"), Allow: "r", Scope: "file", WorkerID: worker.ID, Source: "worktree git config read"},
			PathGrant{Path: filepath.Join(common, "config.worktree"), Allow: "r", Scope: "file", WorkerID: worker.ID, Source: "worktree git config read"},
			PathGrant{Path: filepath.Join(common, "HEAD"), Allow: "r", Scope: "file", WorkerID: worker.ID, Source: "worktree git head read"},
			PathGrant{Path: filepath.Join(common, "packed-refs"), Allow: "r", Scope: "file", WorkerID: worker.ID, Source: "worktree git refs read"},
			PathGrant{Path: filepath.Join(common, "info"), Allow: "r", Scope: "dir", WorkerID: worker.ID, Source: "worktree git info read"},
			PathGrant{Path: filepath.Join(common, "objects"), Allow: "r", Scope: "dir", WorkerID: worker.ID, Source: "worktree git objects read"},
			PathGrant{Path: filepath.Join(common, "refs"), Allow: "r", Scope: "dir", WorkerID: worker.ID, Source: "worktree git refs read"},
			PathGrant{Path: filepath.Join(common, "logs"), Allow: "r", Scope: "dir", WorkerID: worker.ID, Source: "worktree git logs read"},
		)
	}
	return out
}

func validateWorkerCheckout(req CreateWorkerRequest, info workerWorkspaceInfo, worker Worker) error {
	if info.Mode == WorkspaceModeWorktree {
		if info.Worktree == "" || info.Project == "" || info.Source == "" ||
			!permissions.InsideResolved(info.Worktree, info.Project) ||
			permissions.Canonical(worker.Project) != permissions.Canonical(info.Project) {
			return errors.New("manager: worker project does not match its approved worktree checkout")
		}
		return nil
	}
	if req.Project == "" || !permissions.InsideResolved(req.Project, worker.Project) {
		return errors.New("manager: worker project is outside its approved checkout")
	}
	return nil
}

func validateWorktreeTaskAssignment(worker Worker, task Task) error {
	if worker.WorkspaceMode != WorkspaceModeWorktree {
		return nil
	}
	if _, err := worktreeProjectRel(worker); err != nil || worker.WorktreeSource == "" {
		return errors.New("manager: worktree worker project no longer matches its checkout")
	}
	if task.WriteScope.Mode == "write" && (task.WriteScope.Repo == "" || permissions.Canonical(task.WriteScope.Repo) != permissions.Canonical(worker.Project)) {
		return errors.New("manager: worktree task repository is outside the worker checkout")
	}
	return nil
}

func worktreeProjectRel(worker Worker) (string, error) {
	root := permissions.Canonical(worker.Worktree)
	project := permissions.Canonical(worker.Project)
	if root == "" || project == "" || root != worker.Worktree || project != worker.Project || !permissions.InsideResolved(root, project) {
		return "", errors.New("manager: worktree project is outside its checkout")
	}
	rel, err := filepath.Rel(root, project)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", errors.New("manager: worktree project is outside its checkout")
	}
	return rel, nil
}

func checkWorktreeBinding(ctx context.Context, worker Worker) error {
	dir, err := runGit(ctx, worker.Worktree, "rev-parse", "--absolute-git-dir")
	if err != nil || dir != worker.WorktreeGitDir {
		return errors.New("manager: worktree Git directory changed")
	}
	ref, err := runGit(ctx, worker.Worktree, "symbolic-ref", "HEAD")
	if err != nil || ref != "refs/heads/"+worker.WorktreeBranch {
		return errors.New("manager: worktree branch changed")
	}
	return nil
}

func worktreeSnapshotTree(ctx context.Context, worker Worker, head, rel string) (string, error) {
	dir, err := os.MkdirTemp("", "golder-worktree-index-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(dir, "index")}
	if _, err := runGitEnv(ctx, worker.Worktree, env, "read-tree", head); err != nil {
		return "", err
	}
	if rel == "." || rel == "" {
		_, err = runGitEnv(ctx, worker.Worktree, env, "add", "-A")
	} else {
		_, err = runGitEnv(ctx, worker.Worktree, env, "add", "-A", "--", rel)
	}
	if err != nil {
		return "", err
	}
	return runGitEnv(ctx, worker.Worktree, env, "write-tree")
}

func (m *Manager) worktreeSnapshotForReview(ctx context.Context, worker Worker, taskID string) (WorktreeSnapshot, string, error) {
	if worker.WorkspaceMode != WorkspaceModeWorktree || worker.Worktree == "" {
		return WorktreeSnapshot{}, "", nil
	}
	snapshotCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	rel, err := worktreeProjectRel(worker)
	if err != nil {
		return WorktreeSnapshot{}, "", err
	}
	if err := checkWorktreeBinding(snapshotCtx, worker); err != nil {
		return WorktreeSnapshot{}, "", err
	}
	head, err := runGit(snapshotCtx, worker.Worktree, "rev-parse", "HEAD")
	if err != nil {
		return WorktreeSnapshot{}, "", err
	}
	tree, err := worktreeSnapshotTree(snapshotCtx, worker, head, rel)
	if err != nil {
		return WorktreeSnapshot{}, "", err
	}
	commit, err := runGit(snapshotCtx, worker.Worktree,
		"-c", "user.name=Golder Coordinator", "-c", "user.email=coordinator@golder.local",
		"commit-tree", tree, "-p", head, "-m", "Swarm task "+Brief(taskID, 40)+" snapshot")
	if err != nil {
		return WorktreeSnapshot{}, "", err
	}
	stat, _ := runGitLimited(snapshotCtx, worker.Worktree, 4096, "diff", "--no-ext-diff", "--stat", head, tree)
	diff, err := runGitLimited(snapshotCtx, worker.Worktree, 64_000, "diff", "--no-ext-diff", head, tree)
	if err != nil {
		return WorktreeSnapshot{}, "", err
	}
	text := strings.TrimSpace(strings.Join([]string{stat, diff}, "\n"))
	return WorktreeSnapshot{Head: head, Commit: commit, Tree: tree, Project: rel}, TruncateUTF8(text, 32_000), nil
}

func verifyWorktreeSnapshot(ctx context.Context, task Task, worker Worker) error {
	verifyCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	snap := task.WorktreeSnapshot
	if snap.Head == "" || snap.Commit == "" || snap.Tree == "" {
		return errors.New("review snapshot is missing; submit review again")
	}
	rel, err := worktreeProjectRel(worker)
	if err != nil {
		return err
	}
	if snap.Project != rel {
		return errors.New("review snapshot project no longer matches the worker checkout")
	}
	if err := checkWorktreeBinding(verifyCtx, worker); err != nil {
		return err
	}
	head, err := runGit(verifyCtx, worker.Worktree, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	// A previous approval may have published the ref before task persistence failed.
	if head != snap.Head && head != snap.Commit {
		return errors.New("worktree branch changed since review; submit review again")
	}
	tree, err := worktreeSnapshotTree(verifyCtx, worker, snap.Head, rel)
	if err != nil {
		return err
	}
	if tree != snap.Tree {
		return errors.New("worktree changed since review; submit review again")
	}
	identity, err := runGit(verifyCtx, worker.Worktree, "show", "-s", "--format=%P %T", snap.Commit)
	if err != nil || identity != snap.Head+" "+snap.Tree {
		return errors.New("review snapshot parent or tree mismatch; submit review again")
	}
	return nil
}

func applyWorktreeSnapshot(ctx context.Context, task Task, worker Worker) error {
	applyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	snap := task.WorktreeSnapshot
	if err := checkWorktreeBinding(applyCtx, worker); err != nil {
		return err
	}
	ref := "refs/heads/" + worker.WorktreeBranch
	head, err := runGit(applyCtx, worker.Worktree, "rev-parse", ref)
	if err != nil || (head != snap.Head && head != snap.Commit) {
		return errors.New("worktree branch changed since review")
	}
	// Never reset HEAD or discard unrelated staged files. Only synchronize the
	// approved path, and only if its index still matches the original parent.
	path := filepath.ToSlash(snap.Project)
	if _, err := runGit(applyCtx, worker.Worktree, "diff", "--cached", "--quiet", snap.Head, "--", path); err != nil {
		if head == snap.Commit {
			_, err = runGit(applyCtx, worker.Worktree, "diff", "--cached", "--quiet", snap.Commit, "--", path)
			return err
		}
		return errors.New("worktree index changed; inspect staged files before approval")
	}
	if head != snap.Commit {
		if _, err := runGit(applyCtx, worker.Worktree, "update-ref", ref, snap.Commit, snap.Head); err != nil {
			return err
		}
	}
	_, err = runGit(applyCtx, worker.Worktree, "reset", "-q", snap.Commit, "--", path)
	return err
}

func ensureWorktreeClean(ctx context.Context, worker Worker) error {
	checkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := checkWorktreeBinding(checkCtx, worker); err != nil {
		return err
	}
	status, err := runGit(checkCtx, worker.Worktree, "status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		return fmt.Errorf("manager: inspect worktree state before dispatch: %w", err)
	}
	if strings.TrimSpace(status) != "" {
		return errors.New("manager: worktree has uncommitted changes from a prior task; inspect it or recreate the worker")
	}
	return nil
}

func preserveWorkerWorkspaceMetadata(dst *Worker, src Worker) {
	if dst == nil {
		return
	}
	if src.Name != "" {
		dst.Name = src.Name
	}
	dst.NameFresh = src.NameFresh
	dst.NameForTask = src.NameForTask
	if src.WorkspaceMode == WorkspaceModeWorktree {
		dst.WorkspaceMode = src.WorkspaceMode
		dst.Project = src.Project
		dst.Worktree = src.Worktree
		dst.WorktreeBranch = src.WorktreeBranch
		dst.WorktreeBase = src.WorktreeBase
		dst.WorktreeGitDir = src.WorktreeGitDir
		dst.WorktreeCommonDir = src.WorktreeCommonDir
		dst.WorktreeSource = src.WorktreeSource
		return
	}
	if dst.WorkspaceMode == "" {
		dst.WorkspaceMode = src.WorkspaceMode
	}
	if dst.Worktree == "" {
		dst.Worktree = src.Worktree
	}
	if dst.WorktreeBranch == "" {
		dst.WorktreeBranch = src.WorktreeBranch
	}
	if dst.WorktreeBase == "" {
		dst.WorktreeBase = src.WorktreeBase
	}
	if dst.WorktreeGitDir == "" {
		dst.WorktreeGitDir = src.WorktreeGitDir
	}
	if dst.WorktreeCommonDir == "" {
		dst.WorktreeCommonDir = src.WorktreeCommonDir
	}
	if dst.WorktreeSource == "" {
		dst.WorktreeSource = src.WorktreeSource
	}
}

// WorkerWorkspaceNote explains a worker's dedicated copy in its task context.
func WorkerWorkspaceNote(worker Worker) string {
	if worker.WorkspaceMode != WorkspaceModeWorktree {
		return ""
	}
	return fmt.Sprintf("\n\nWorkspace: your own git worktree at %s on branch %s (base %s). Work in this checkout and run tests; do not run git commit. The coordinator reviews the task snapshot and approving it records the controlled commit.",
		worker.Project, worker.WorktreeBranch, Brief(worker.WorktreeBase, 16))
}

// WithWorkerWorkspace appends the worktree context to a task goal while
// preserving the bounded task goal contract.
func WithWorkerWorkspace(goal string, worker Worker) string {
	note := WorkerWorkspaceNote(worker)
	if note == "" {
		return goal
	}
	const maxGoal = 4096
	if len(goal)+len(note) <= maxGoal {
		return goal + note
	}
	limit := maxGoal - len(note)
	if limit < 0 {
		return note
	}
	for limit > 0 && (goal[limit]&0xC0) == 0x80 {
		limit--
	}
	return goal[:limit] + note
}
