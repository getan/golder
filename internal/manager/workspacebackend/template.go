package workspacebackend

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/getan/golder/internal/golderhome"
	"github.com/getan/golder/internal/privatepath"
	"github.com/getan/golder/internal/provider"
)

var safeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,47}$`)

// Templates are operator-owned data. There is deliberately no executable,
// environment, argument vector or permission-mode field in the format.
func resolveTemplate(req CreateWorkerRequest) (CreateWorkerRequest, error) {
	if !safeName.MatchString(req.Name) {
		return req, errors.New("manager: invalid worker name")
	}
	var defaults struct {
		Provider, Model, Thinking, Role string
		Capabilities                    []string
	}
	switch req.Template {
	case "", "coding":
		defaults.Capabilities = []string{"read", "write"}
	case "read-only":
		defaults.Capabilities = []string{"read"}
	default:
		if !safeName.MatchString(req.Template) {
			return req, errors.New("manager: invalid template name")
		}
		data, err := privatepath.ReadFile(golderhome.File(filepath.Join("manager", "templates", req.Template+".json")), 0o600, 8192)
		if err != nil {
			return req, fmt.Errorf("manager: load worker template: %w", err)
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&defaults); err != nil {
			return req, fmt.Errorf("manager: invalid worker template: %w", err)
		}
		if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
			return req, errors.New("manager: expected a single template object")
		}
		if len(defaults.Capabilities) == 0 {
			defaults.Capabilities = []string{"read"}
		}
	}
	if req.Provider == "" {
		req.Provider = defaults.Provider
	}
	if req.Model == "" {
		req.Model = defaults.Model
	}
	if req.Thinking == "" {
		req.Thinking = defaults.Thinking
	}
	if req.Role == "" {
		req.Role = defaults.Role
	}
	if len(req.Capabilities) == 0 {
		req.Capabilities = defaults.Capabilities
	}
	for _, capability := range req.Capabilities {
		if (capability != "read" && capability != "write") || !slices.Contains(defaults.Capabilities, capability) {
			return req, fmt.Errorf("manager: capability %q is not allowed by the template", capability)
		}
	}
	if req.Provider != "" {
		if _, ok := provider.LookupProviderSpec(req.Provider); !ok {
			return req, errors.New("manager: unknown worker provider")
		}
	}
	if strings.ContainsAny(req.Model, "\r\n\t \x00") || len(req.Model) > 160 {
		return req, errors.New("manager: invalid model id")
	}
	switch req.Thinking {
	case "", "off", "minimal", "low", "medium", "high", "xhigh", "max":
	default:
		return req, errors.New("manager: invalid thinking level")
	}
	info, err := os.Stat(req.Project)
	if err != nil || !info.IsDir() {
		return req, errors.New("manager: worker project must be an existing directory")
	}
	project, err := filepath.Abs(req.Project)
	if err != nil {
		return req, err
	}
	req.Project, err = filepath.EvalSymlinks(project)
	if err != nil {
		return req, fmt.Errorf("manager: resolve worker project: %w", err)
	}
	return req, nil
}
