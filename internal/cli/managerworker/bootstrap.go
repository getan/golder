package managerworker

import (
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/cli/run"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/provider"
	"github.com/getan/golder/internal/redact"
)

// configure builds the worker only after the owner has verified its pane and
// sent the selected provider tuple over the authenticated control channel.
func (w *worker) configure(raw json.RawMessage) error {
	var launch manager.WorkerLaunch
	if len(raw) > 64<<10 || json.Unmarshal(raw, &launch) != nil {
		return errors.New("manager-worker: invalid bootstrap")
	}
	spec, ok := provider.LookupProviderSpec(launch.Provider)
	if !ok || spec.Name != launch.Provider || strings.TrimSpace(launch.Model) == "" || len(launch.APIKey) > 16<<10 {
		return errors.New("manager-worker: invalid bootstrap provider or model")
	}
	mode, ok := permissions.Parse(launch.Permissions)
	if !ok || !slices.Contains([]string{"off", "auto", "enforce"}, launch.Sandbox) {
		return errors.New("manager-worker: invalid bootstrap permissions")
	}
	allowedEnv := provider.WorkerProviderEnvNames(spec)
	for key, value := range launch.ProviderEnv {
		if !slices.Contains(allowedEnv, key) || len(value) > 16<<10 {
			return errors.New("manager-worker: invalid provider bootstrap environment")
		}
	}
	w.mu.Lock()
	if w.configured || w.configuring || w.stopping || w.running {
		w.mu.Unlock()
		return errors.New("manager-worker: bootstrap already used or worker stopping")
	}
	w.configuring = true
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.configuring = false
		w.mu.Unlock()
	}()
	if r := redact.Default(); r != nil {
		r.AddKnown(launch.APIKey, launch.ProxyURL)
		registerURLCredentials(r, launch.ProxyURL)
		registerURLCredentials(r, launch.BaseURL)
		for _, value := range launch.ProviderEnv {
			r.AddKnown(value)
		}
	}
	// The worker is a dedicated process. Only the non-secret sandbox mode is
	// installed in its environment so tools inherit the parent's boundary.
	if err := os.Setenv("GOLDER_SANDBOX", launch.Sandbox); err != nil {
		return errors.New("manager-worker: cannot configure sandbox")
	}
	if err := os.Setenv("GOLDER_PERMISSIONS", launch.Permissions); err != nil {
		return errors.New("manager-worker: cannot configure permissions")
	}
	provider.SetProcessProxyURL(&launch.ProxyURL)
	lookup := func(name string) string { return launch.ProviderEnv[name] }
	env, err := run.SetupEnv(launch.Model, launch.BaseURL, launch.Protocol, launch.Provider, launch.APIKey,
		false, w.config.NoSkills, w.config.SystemPrompt, nil, false, run.ToolPolicy{},
		run.SetupOptions{Cwd: w.project, NoExtensions: true, ProviderEnv: lookup, NoAmbientCredentials: true})
	if err != nil {
		return errors.New("manager-worker: provider setup failed; check the selected model, endpoint and authentication")
	}
	if env.ProviderName != launch.Provider {
		closeWorkerEnv(env)
		return errors.New("manager-worker: bootstrap provider did not match the selected route")
	}
	env.Permissions.Set(mode)
	tools := make([]agentcore.AgentTool, 0, len(env.Tools)+7)
	for _, tool := range env.Tools {
		if slices.Contains(launch.AllowedTools, tool.Name()) {
			switch tool.Name() {
			case "schedule_create", "schedule_list", "schedule_delete":
				tools = append(tools, &workerScheduleTool{worker: w, template: tool})
			default:
				tools = append(tools, tool)
			}
		}
	}
	tools = append(tools, &managerAskTool{worker: w}, &managerExplainTool{worker: w}, &managerAnswerTool{worker: w}, &boardPostTool{worker: w})
	for _, name := range []string{"task_progress", "task_evidence", "task_submit_review"} {
		tools = append(tools, taskReportTool{worker: w, name: name})
	}
	env.Tools = tools
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopping {
		closeWorkerEnv(env)
		return errors.New("manager-worker: worker is stopping")
	}
	w.env, w.tools, w.model, w.thinking = env, tools, launch.Model, launch.Thinking
	w.project, w.configured = env.Cwd, true
	w.allowAnonymous = launch.PermitsAnonymous()
	w.providerReady = w.allowAnonymous || strings.TrimSpace(launch.APIKey) != ""
	w.providerIssue = ""
	if !w.providerReady {
		w.providerIssue = "no credential resolved for provider " + launch.Provider
	}
	return nil
}

func registerURLCredentials(r *redact.Redactor, raw string) {
	if u, err := url.Parse(raw); err == nil && u.User != nil {
		password, _ := u.User.Password()
		r.AddKnown(u.User.Username(), password)
	}
}

func scrubInheritedProviderSecrets() error {
	return scrubProviderSecrets(os.Unsetenv)
}

func scrubProviderSecrets(unset func(string) error) error {
	names := map[string]bool{
		"GOLDER_PROXY": true, "AWS_ACCESS_KEY_ID": true, "AWS_SECRET_ACCESS_KEY": true,
		"GOLDER_READABLE_ROOTS": true, "GOLDER_SANDBOX_READABLE": true, "GOLDER_SANDBOX_NETWORK": true,
		"GOLDER_PERMISSIONS": true, "GOLDER_JUDGE": true,
	}
	for _, spec := range provider.ProviderSpecs() {
		for _, name := range spec.EnvVars {
			names[name] = true
		}
		names[strings.ToUpper(spec.Name)+"_API_KEY"] = true
	}
	for name := range names {
		if err := unset(name); err != nil {
			return err
		}
	}
	return nil
}

func (w *worker) updateCredential(raw json.RawMessage) error {
	var req struct {
		Provider string `json:"provider"`
		APIKey   string `json:"apiKey"`
	}
	if len(raw) > 20<<10 || json.Unmarshal(raw, &req) != nil || len(req.APIKey) > 16<<10 {
		return errors.New("manager-worker: invalid credential refresh")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.configured || w.running || w.stopping || req.Provider != w.env.ProviderName {
		return errors.New("manager-worker: credential refresh does not match an idle configured worker")
	}
	w.env.Credentials.ClearOverride(req.Provider)
	if req.APIKey != "" {
		w.env.Credentials.SetOverride(req.Provider, req.APIKey)
		if r := redact.Default(); r != nil {
			r.AddKnown(req.APIKey)
		}
	}
	w.providerReady = w.allowAnonymous || strings.TrimSpace(req.APIKey) != ""
	w.providerIssue = ""
	if !w.providerReady {
		w.providerIssue = "no credential resolved for provider " + req.Provider
	}
	return nil
}

func closeWorkerEnv(env run.Env) {
	if env.Extensions != nil {
		_ = env.Extensions.Close()
	}
	if env.Memory != nil {
		_ = env.Memory.Close()
	}
}

func (w *worker) closeEnvironment() {
	w.mu.Lock()
	env := w.env
	w.env = run.Env{}
	w.mu.Unlock()
	closeWorkerEnv(env)
}
