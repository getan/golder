package hostdeps

import (
	"strings"
	"testing"
)

func TestReportNamesWhatIsMissing(t *testing.T) {
	report := Report("windows", Paths{Ripgrep: `C:\app\bin\rg.exe`, Git: `C:\Program Files\Git\cmd\git.exe`})
	if len(report) != 3 {
		t.Fatalf("report has %d rows, want ripgrep, git and git bash", len(report))
	}
	if !report[0].Found || report[0].Path != `C:\app\bin\rg.exe` {
		t.Fatalf("ripgrep row = %+v", report[0])
	}
	if report[2].Name != "git bash" || report[2].Found {
		t.Fatalf("git bash row = %+v, want a missing optional row", report[2])
	}
	if !strings.Contains(report[2].Hint, "winget install Git.Git") {
		t.Fatalf("git bash hint = %q", report[2].Hint)
	}
}

func TestReportIsPlatformSpecific(t *testing.T) {
	linux := Report("linux", Paths{})
	if len(linux) != 3 || linux[2].Name != "bubblewrap" {
		t.Fatalf("linux report = %+v, want ripgrep, git and bubblewrap", linux)
	}
	if !linux[2].Required {
		t.Fatal("bubblewrap is a hard requirement on Linux")
	}
	mac := Report("darwin", Paths{})
	if len(mac) != 2 {
		t.Fatalf("darwin report = %+v, want ripgrep and git only", mac)
	}
	if mac[0].Hint != "brew install ripgrep" {
		t.Fatalf("darwin ripgrep hint = %q", mac[0].Hint)
	}
}
