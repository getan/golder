package extensions

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
)

func marketTestArchive(t *testing.T, name string, body []byte) string {
	t.Helper()
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o700, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "plugin.tar.gz")
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestMarketInstallAndUninstallGenericPlugin(t *testing.T) {
	home := t.TempDir()
	t.Setenv("GOLDER_HOME", home)
	manager, err := New(Options{ConfigPath: filepath.Join(home, "config.toml"), Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	market, err := NewMarketService(manager)
	if err != nil {
		t.Fatal(err)
	}
	archive := marketTestArchive(t, "golder-docx", []byte("market fixture"))
	if err := market.InstallAndEnable(context.Background(), "docx", MarketInstallOptions{Artifact: archive}, nil); err != nil {
		t.Fatalf("InstallAndEnable: %v", err)
	}
	snapshot, ok := manager.Source(SourceRef{Kind: "mcp", ID: "docx"})
	if !ok || !snapshot.Enabled || snapshot.Trust != "approved" {
		t.Fatalf("market source = %+v, present=%t", snapshot, ok)
	}
	if _, ok := InstalledManagedPackage("docx"); !ok {
		t.Fatal("market package was not installed")
	}
	if err := market.Uninstall(context.Background(), "docx", MarketUninstallOptions{}, nil); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if manager.HasSource(SourceRef{Kind: "mcp", ID: "docx"}) {
		t.Fatal("market source survived uninstall")
	}
	if _, ok := InstalledManagedPackage("docx"); ok {
		t.Fatal("market package survived uninstall")
	}
}

func TestVerifyMarketCatalogSignature(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"schema":1,"plugins":[]}`)
	signature := ed25519.Sign(private, raw)
	if err := VerifyMarketCatalog(raw, []byte(base64.StdEncoding.EncodeToString(signature)), public); err != nil {
		t.Fatalf("VerifyMarketCatalog: %v", err)
	}
	signature[0] ^= 1
	if err := VerifyMarketCatalog(raw, signature, public); err == nil {
		t.Fatal("accepted a modified market signature")
	}
}
