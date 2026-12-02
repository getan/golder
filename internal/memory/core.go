package memory

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/getan/golder/internal/redact"
	"gopkg.in/yaml.v3"
)

// CoreReader exposes small, durable core-memory blocks on demand. It never
// renders them into a prompt: callers list metadata first and read one block
// only when the model asks for it.
type CoreReader struct {
	Root      string
	ProjectID string
}

// CoreBlock is the metadata returned by CoreReader.List. Name is the stable
// reference accepted by CoreReader.Read, e.g. "global/preferences" or
// "project/constraints".
type CoreBlock struct {
	Name        string `json:"name"`
	Scope       Scope  `json:"scope"`
	ScopeID     string `json:"scope_id,omitempty"`
	Path        string `json:"path"`
	Description string `json:"description,omitempty"`
	Size        int64  `json:"size"`
}

// CoreContent is one loaded block plus the exact truncation state.
type CoreContent struct {
	Block     CoreBlock `json:"block"`
	Body      string    `json:"body"`
	Truncated bool      `json:"truncated"`
}

const (
	coreMaxList        = 50
	coreDefaultRead    = 4000
	coreMaxRead        = 8000
	coreDescriptionMax = 140
)

// List returns core blocks from the global scope and the current project only.
// Other projects' core directories are intentionally invisible.
func (r CoreReader) List() ([]CoreBlock, error) {
	if strings.TrimSpace(r.Root) == "" {
		return nil, nil
	}
	var blocks []CoreBlock
	globalDir := filepath.Join(r.Root, "global", "core")
	if err := appendCoreDir(&blocks, globalDir, ScopeGlobal, ""); err != nil {
		return nil, err
	}
	if strings.TrimSpace(r.ProjectID) != "" {
		projectDir := filepath.Join(r.Root, "projects", r.ProjectID, "core")
		if err := appendCoreDir(&blocks, projectDir, ScopeProjects, r.ProjectID); err != nil {
			return nil, err
		}
	}
	sort.SliceStable(blocks, func(i, j int) bool {
		if blocks[i].Scope != blocks[j].Scope {
			return blocks[i].Scope == ScopeGlobal
		}
		return blocks[i].Name < blocks[j].Name
	})
	if len(blocks) > coreMaxList {
		blocks = blocks[:coreMaxList]
	}
	return blocks, nil
}

func appendCoreDir(out *[]CoreBlock, dir string, scope Scope, scopeID string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("memory: read core dir %q: %w", dir, err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !entry.Type().IsRegular() || !isMarkdown(entry.Name()) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		body, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("memory: read core block %q: %w", path, err)
		}
		stem := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		if stem == "" {
			continue
		}
		name := coreName(scope, stem)
		*out = append(*out, CoreBlock{
			Name:        name,
			Scope:       scope,
			ScopeID:     scopeID,
			Path:        filepath.Clean(path),
			Description: coreDescription(string(body), stem),
			Size:        int64(len(body)),
		})
	}
	return nil
}

func coreName(scope Scope, stem string) string {
	if scope == ScopeGlobal {
		return "global/" + stem
	}
	return "project/" + stem
}

func coreDescription(body, fallback string) string {
	if block, ok := frontmatterBlock(body); ok {
		var fm struct {
			Description string `yaml:"description"`
		}
		if err := yaml.Unmarshal([]byte(block), &fm); err == nil && strings.TrimSpace(fm.Description) != "" {
			return truncateRunes(collapseWhitespace(fm.Description), coreDescriptionMax)
		}
	}
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(strings.TrimLeft(line, "#"))
		if line == "" || line == "---" {
			continue
		}
		return truncateRunes(collapseWhitespace(line), coreDescriptionMax)
	}
	return fallback
}

// Read loads one block named as returned by List. maxChars <= 0 uses the
// default; values are capped. Content is redacted and frontmatter is omitted
// from the returned body.
func (r CoreReader) Read(name string, maxChars int) (CoreContent, error) {
	scope, stem, err := parseCoreName(name)
	if err != nil {
		return CoreContent{}, err
	}
	if scope == ScopeProjects && strings.TrimSpace(r.ProjectID) == "" {
		return CoreContent{}, fmt.Errorf("memory_core: no current project")
	}
	dir := filepath.Join(r.Root, "global", "core")
	scopeID := ""
	if scope == ScopeProjects {
		dir = filepath.Join(r.Root, "projects", r.ProjectID, "core")
		scopeID = r.ProjectID
	}
	path := filepath.Join(dir, stem+".md")
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return CoreContent{}, fmt.Errorf("memory_core: block %q not found", name)
		}
		return CoreContent{}, fmt.Errorf("memory_core: read %q: %w", name, err)
	}
	body := coreBody(string(raw))
	if rd := redact.Default(); rd != nil {
		body = rd.Text(redact.SeamMemory, "", body)
	}
	if maxChars <= 0 {
		maxChars = coreDefaultRead
	}
	if maxChars > coreMaxRead {
		maxChars = coreMaxRead
	}
	truncated := false
	if len([]rune(body)) > maxChars {
		body = string([]rune(body)[:maxChars])
		truncated = true
	}
	return CoreContent{
		Block: CoreBlock{
			Name:        coreName(scope, stem),
			Scope:       scope,
			ScopeID:     scopeID,
			Path:        filepath.Clean(path),
			Description: coreDescription(string(raw), stem),
			Size:        int64(len(raw)),
		},
		Body:      body,
		Truncated: truncated,
	}, nil
}

func parseCoreName(name string) (Scope, string, error) {
	name = strings.TrimSpace(name)
	name = strings.TrimSuffix(name, ".md")
	parts := strings.SplitN(name, "/", 2)
	if len(parts) != 2 {
		return "", "", fmt.Errorf("memory_core: use a name from action=list (global/<name> or project/<name>)")
	}
	var scope Scope
	switch parts[0] {
	case "global":
		scope = ScopeGlobal
	case "project", "projects":
		scope = ScopeProjects
	default:
		return "", "", fmt.Errorf("memory_core: unknown core scope %q", parts[0])
	}
	stem := parts[1]
	if stem == "" || strings.ContainsAny(stem, `/\`) || strings.Contains(stem, "..") {
		return "", "", fmt.Errorf("memory_core: unsafe core name %q", name)
	}
	if err := assertSafeComponent(stem); err != nil {
		return "", "", err
	}
	return scope, stem, nil
}

func coreBody(body string) string {
	block, ok := frontmatterBlock(body)
	if !ok {
		return strings.TrimSpace(body)
	}
	rest := strings.ReplaceAll(body, "\r\n", "\n")
	rest = strings.TrimPrefix(rest, "---\n")
	rest = rest[len(block):]
	rest = strings.TrimPrefix(rest, "\n---")
	rest = strings.TrimPrefix(rest, "\n")
	return strings.TrimSpace(rest)
}

func truncateRunes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit]) + "…"
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
