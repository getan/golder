// Package hostdeps reports the external programs golder relies on and how to
// install the ones that are missing. It decides nothing: the caller resolves
// each path with the same lookup the feature uses, and this package turns the
// answer into an operator-facing report.
package hostdeps

import "runtime"

// Paths is what the caller resolved. An empty string means "not found".
type Paths struct {
	Ripgrep    string
	Git        string
	Bash       string // Git Bash on Windows
	Bubblewrap string // Linux sandbox
}

// Status is one row of the dependency report.
type Status struct {
	Name     string
	Found    bool
	Path     string
	Required bool
	Hint     string
}

// Report turns resolved paths into the ordered list Settings shows.
func Report(goos string, paths Paths) []Status {
	if goos == "" {
		goos = runtime.GOOS
	}
	status := func(name, path string, required bool, hint string) Status {
		return Status{Name: name, Found: path != "", Path: path, Required: required, Hint: hint}
	}
	out := []Status{
		status("ripgrep", paths.Ripgrep, true, installHint(goos, "ripgrep")),
		status("git", paths.Git, true, installHint(goos, "git")),
	}
	if goos == "windows" {
		out = append(out, status("git bash", paths.Bash, false, installHint(goos, "bash")))
	}
	if goos == "linux" {
		out = append(out, status("bubblewrap", paths.Bubblewrap, true, installHint(goos, "bubblewrap")))
	}
	return out
}

// installHint is what the person can paste, per platform family. The Linux
// hints name the common package managers rather than pretending one exists
// everywhere.
func installHint(goos, name string) string {
	switch goos {
	case "windows":
		switch name {
		case "ripgrep":
			return "winget install BurntSushi.ripgrep.MSVC"
		case "git":
			return "winget install Git.Git"
		case "bash":
			return "Install Git for Windows (winget install Git.Git); the terminal uses Git Bash when it is present"
		}
	case "darwin":
		switch name {
		case "ripgrep":
			return "brew install ripgrep"
		case "git":
			return "xcode-select --install"
		}
	case "linux":
		switch name {
		case "ripgrep":
			return "sudo apt install ripgrep  (dnf/pacman/zypper/apk: the same package name)"
		case "git":
			return "sudo apt install git  (or your distribution's package manager)"
		case "bubblewrap":
			return "sudo apt install bubblewrap  (the sandbox refuses to run without it)"
		}
	}
	return ""
}
