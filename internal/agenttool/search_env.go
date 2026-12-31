package agenttool

import (
	"os"
	"strings"
	"sync"
)

// The desktop GUI stores search keys outside the environment. A process-local
// override lets WebSearchTool read them without exporting secrets to every
// child process; a missing key still falls back to the environment, which keeps
// the CLI/TUI behavior unchanged.
var (
	searchEnvMu sync.RWMutex
	searchEnvFn func(string) string
)

// SetSearchEnv installs the key lookup used when a WebSearchTool has no
// injected getenv. Nil restores the environment-only default.
func SetSearchEnv(fn func(string) string) {
	searchEnvMu.Lock()
	searchEnvFn = fn
	searchEnvMu.Unlock()
}

func defaultSearchEnv(name string) string {
	searchEnvMu.RLock()
	fn := searchEnvFn
	searchEnvMu.RUnlock()
	if fn != nil {
		if value := fn(name); value != "" {
			return value
		}
	}
	return os.Getenv(name)
}

// selectDefaultSearchBackend preserves search keys saved in the desktop app:
// an environment-only Keenable key must not override those stored credentials.
func selectDefaultSearchBackend() searchBackend {
	searchEnvMu.RLock()
	fn := searchEnvFn
	searchEnvMu.RUnlock()
	if fn != nil {
		for _, name := range []string{"TAVILY_API_KEY", "EXA_API_KEY", "DEEPSEEK_API_KEY"} {
			if strings.TrimSpace(fn(name)) != "" {
				return selectSearchBackend(func(key string) string {
					if key == "KEENABLE_API_KEY" {
						return ""
					}
					return defaultSearchEnv(key)
				})
			}
		}
	}
	return selectSearchBackend(defaultSearchEnv)
}
