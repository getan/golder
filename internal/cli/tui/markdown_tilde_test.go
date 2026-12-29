package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func TestRenderStyledMarkdownKeepsTildeRangesLiteral(t *testing.T) {
	out := renderStyledMarkdown("安全舒适区：10~30 个并发 API 请求，约 20~50 个活跃用户。", 120)
	plain := ansi.Strip(out)
	if !strings.Contains(plain, "10~30") || !strings.Contains(plain, "20~50") {
		t.Fatalf("single-tilde ranges were not preserved: %q", plain)
	}
}

func TestRenderStyledMarkdownStillStrikesDoubleTilde(t *testing.T) {
	out := renderStyledMarkdown("~~已删除~~", 80)
	plain := ansi.Strip(out)
	if strings.Contains(plain, "~~") {
		t.Fatalf("double tildes should be consumed: %q", plain)
	}
	if !strings.Contains(plain, "已删除") {
		t.Fatalf("struck text should remain visible: %q", plain)
	}
}
