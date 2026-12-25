package extensions

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/getan/golder/internal/golderhome"
)

// removeManagedSourceState removes only the state root owned by one MCP source.
// It refuses paths outside the protected Golder root and never follows a
// symlink, so market uninstall cannot become an arbitrary recursive delete.
func removeManagedSourceState(ref SourceRef) error {
	root := golderhome.Dir()
	if root == "" {
		return errors.New("golder state root unavailable")
	}
	base := filepath.Join(root, "extensions", ref.Kind+"-"+ref.ID)
	cleanRoot := filepath.Clean(root)
	cleanBase := filepath.Clean(base)
	rel, err := filepath.Rel(cleanRoot, cleanBase)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return errors.New("refusing source state removal outside Golder state root")
	}
	info, err := os.Lstat(cleanBase)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("refusing non-directory source state")
	}
	return os.RemoveAll(cleanBase)
}
