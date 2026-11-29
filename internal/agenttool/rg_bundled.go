package agenttool

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// executablePath is a package variable so a test can stand in for the running
// binary and check the bundled lookup without installing a package.
var executablePath = os.Executable

// rgProgramName is the ripgrep program name on this platform.
func rgProgramName() string {
	if runtime.GOOS == "windows" {
		return "rg.exe"
	}
	return "rg"
}

// bundledRG returns the ripgrep the desktop package ships, or "". MyGo copies
// resources/<goos>-<goarch>/ next to the executable on Windows and Linux and
// into Contents/Resources on macOS, so both layouts are checked.
func bundledRG() string {
	exe, err := executablePath()
	if err != nil || strings.TrimSpace(exe) == "" {
		return ""
	}
	dir := filepath.Dir(exe)
	for _, candidate := range []string{
		filepath.Join(dir, "bin", rgProgramName()),
		filepath.Join(dir, "..", "Resources", "bin", "rg"),
	} {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return ""
}

// lookupRG prefers the binary shipped with the app, so a Windows user who
// installed nothing still gets search. PATH stays the fallback, and GOLDER_RG
// wins over both for development.
func lookupRG(name string) (string, error) {
	if override := strings.TrimSpace(os.Getenv("GOLDER_RG")); override != "" {
		if info, err := os.Stat(override); err == nil && !info.IsDir() {
			return override, nil
		}
	}
	if path := bundledRG(); path != "" {
		return path, nil
	}
	return exec.LookPath(name)
}

// RipgrepPath reports the ripgrep binary golder will run, or "" when the
// machine has none. The Settings dependency report uses it so it names the same
// binary search will use, bundled copy included.
func RipgrepPath() string {
	if path, err := rgLookPath("rg"); err == nil {
		return path
	}
	return ""
}
