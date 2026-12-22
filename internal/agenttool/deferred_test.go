package agenttool

import "testing"

type explicitDeferredTool struct {
	stubTool
	deferred bool
}

func (e explicitDeferredTool) DeferSchema() bool { return e.deferred }

func TestDeferredSchemaInterfaceAndBuiltins(t *testing.T) {
	if !DeferredSchema(stubTool{name: "browser"}) {
		t.Fatal("browser should be deferred by name")
	}
	if DeferredSchema(stubTool{name: "read"}) {
		t.Fatal("read should stay always available")
	}
	if DeferredSchema(explicitDeferredTool{stubTool: stubTool{name: "browser"}, deferred: false}) {
		t.Fatal("explicit DeferSchema(false) must override the name policy")
	}
	if !DeferredSchema(explicitDeferredTool{stubTool: stubTool{name: "custom"}, deferred: true}) {
		t.Fatal("explicit DeferSchema(true) should defer a custom tool")
	}
}
