package agenttool

import (
	"os"
	"path/filepath"
	"testing"
)

// withExecutable points the bundled lookup at a stand-in binary, so a test can
// build a package layout without installing one.
func withExecutable(t *testing.T, exe string) {
	t.Helper()
	previous := executablePath
	executablePath = func() (string, error) { return exe, nil }
	t.Cleanup(func() { executablePath = previous })
}

func writeBundled(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestBundledRGFindsTheShippedCopyNextToTheExecutable(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "golder-gui")
	writeBundled(t, exe)
	bundled := filepath.Join(dir, "bin", rgProgramName())
	writeBundled(t, bundled)
	withExecutable(t, exe)

	if got := bundledRG(); got != bundled {
		t.Fatalf("bundledRG = %q, want %q", got, bundled)
	}
	if got, err := lookupRG("rg"); err != nil || got != bundled {
		t.Fatalf("lookupRG = %q, %v; want the shipped copy", got, err)
	}
}

func TestBundledRGFindsTheMacOSBundleLayout(t *testing.T) {
	bundle := t.TempDir()
	exe := filepath.Join(bundle, "Contents", "MacOS", "golder-gui")
	writeBundled(t, exe)
	bundled := filepath.Join(bundle, "Contents", "Resources", "bin", "rg")
	writeBundled(t, bundled)
	withExecutable(t, exe)

	if got := bundledRG(); got != bundled {
		t.Fatalf("bundledRG = %q, want %q", got, bundled)
	}
}

func TestLookRGHonorsTheExplicitOverride(t *testing.T) {
	dir := t.TempDir()
	manual := filepath.Join(dir, "manual-rg")
	writeBundled(t, manual)
	t.Setenv("GOLDER_RG", manual)
	withExecutable(t, filepath.Join(dir, "golder-gui"))

	if got, err := lookupRG("rg"); err != nil || got != manual {
		t.Fatalf("lookupRG = %q, %v; want the GOLDER_RG override", got, err)
	}
}

func TestBundledRGReportsNothingWithoutAPackage(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "golder-gui")
	writeBundled(t, exe)
	withExecutable(t, exe)

	if got := bundledRG(); got != "" {
		t.Fatalf("bundledRG = %q, want none", got)
	}
}
