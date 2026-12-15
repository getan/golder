package larkmcp

import (
	"strings"
	"testing"
)

func catalogDefinition(t *testing.T, name string) definition {
	t.Helper()
	for _, d := range definitions() {
		if d.Name == name {
			return d
		}
	}
	t.Fatalf("missing tool definition %q", name)
	return definition{}
}

func optionInt(t *testing.T, d definition, option, field string) int {
	t.Helper()
	value, ok := d.Options[option].(map[string]any)
	if !ok {
		t.Fatalf("%s.%s is not an object: %+v", d.Name, option, d.Options[option])
	}
	number, ok := value[field].(int)
	if !ok {
		t.Fatalf("%s.%s.%s is not an int: %+v", d.Name, option, field, value[field])
	}
	return number
}

func TestMessagePageSizeMatchesCLI(t *testing.T) {
	for _, name := range []string{"message_search", "chat_history", "chat_search"} {
		d := catalogDefinition(t, name)
		if got := optionInt(t, d, "page_size", "maximum"); got != 50 {
			t.Fatalf("%s page_size maximum = %d, want 50", name, got)
		}
	}
}

// TestChatListMatchesCLI pins the chat_list surface: p2p private chats are only
// reachable through im +chat-list with --types, and its flags have different
// bounds than the message tools (page size up to 100, page limit up to 1000,
// delay 0-60000 ms).
func TestChatListMatchesCLI(t *testing.T) {
	d := catalogDefinition(t, "chat_list")
	if got := d.Operations["run"].Command; len(got) != 2 || got[0] != "im" || got[1] != "+chat-list" {
		t.Fatalf("chat_list command = %v, want im +chat-list", got)
	}
	if got := optionInt(t, d, "page_size", "maximum"); got != 100 {
		t.Fatalf("chat_list page_size maximum = %d, want 100", got)
	}
	if got := optionInt(t, d, "page_limit", "maximum"); got != 1000 {
		t.Fatalf("chat_list page_limit maximum = %d, want 1000", got)
	}
	if got := optionInt(t, d, "page_delay", "minimum"); got != 0 {
		t.Fatalf("chat_list page_delay minimum = %d, want 0", got)
	}
	if got := optionInt(t, d, "page_delay", "maximum"); got != 60000 {
		t.Fatalf("chat_list page_delay maximum = %d, want 60000", got)
	}
	for _, key := range []string{"exclude_muted", "page_all"} {
		value, ok := d.Options[key].(map[string]any)
		if !ok || value["type"] != "boolean" {
			t.Fatalf("chat_list %s = %+v, want boolean", key, d.Options[key])
		}
	}
	if value, ok := d.Options["types"].(map[string]any); !ok || value["type"] != "string" {
		t.Fatalf("chat_list types = %+v, want a comma-separated string", d.Options["types"])
	}
}

func TestSheetCreateIndexAllowsZero(t *testing.T) {
	d := catalogDefinition(t, "sheet_structure")
	if got := optionInt(t, d, "index", "minimum"); got != 0 {
		t.Fatalf("sheet_structure.index minimum = %d, want 0", got)
	}
	if got := optionInt(t, d, "index", "maximum"); got != 200 {
		t.Fatalf("sheet_structure.index maximum = %d, want 200", got)
	}
}

func TestChatToolDescriptionsWarnAboutLimits(t *testing.T) {
	for name, phrase := range map[string]string{
		"chat_search":    "cannot find a one-to-one (p2p) chat",
		"message_search": "rejects display names",
		"chat_history":   "cannot find a chat by display name",
	} {
		d := catalogDefinition(t, name)
		if !strings.Contains(d.Description, phrase) {
			t.Fatalf("%s description = %q, want it to mention %q", name, d.Description, phrase)
		}
	}
}

func TestBaseSchemaOmitsUnsupportedPagination(t *testing.T) {
	d := catalogDefinition(t, "base_schema")
	for _, option := range []string{"page_size", "page_token", "offset"} {
		if _, ok := d.Options[option]; ok {
			t.Fatalf("base_schema exposes unsupported option %q", option)
		}
	}
}
