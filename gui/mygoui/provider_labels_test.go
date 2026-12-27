package mygoui

import (
	"reflect"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/getan/golder/gui/appsession"
	"github.com/getan/golder/internal/provider"
)

func TestDisplayProviderOptions(t *testing.T) {
	names := []string{provider.GolderGatewayProvider, "openai", "custom"}
	want := []string{"Golder Gateway", "openai", "custom"}
	if got := displayProviderOptions(names); !reflect.DeepEqual(got, want) {
		t.Fatalf("displayProviderOptions = %v, want %v", got, want)
	}
	for i, label := range want {
		if got := provider.ProviderNameForDisplay(label); got != names[i] {
			t.Errorf("ProviderNameForDisplay(%q) = %q, want %q", label, got, names[i])
		}
	}
}

func TestGolderGatewayNameInProviderSettings(t *testing.T) {
	t.Setenv("GOLDER_HOME", t.TempDir())
	a := testApp()
	a.installSettings(appsession.ProviderSettings{Provider: provider.GolderGatewayProvider, Model: "m", Providers: []string{provider.GolderGatewayProvider, "openai"}})
	tester := ui.NewTester(a.providerSettingsView, 1000, 1100)
	if !tester.HasText("Golder Gateway") {
		t.Fatalf("settings do not display Golder Gateway: %q", tester.Texts())
	}
	if a.settingsEdit.Provider != provider.GolderGatewayProvider {
		t.Fatalf("display label changed the stored provider ID: %q", a.settingsEdit.Provider)
	}
}
