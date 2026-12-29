package ui

import (
	"bytes"
	"strings"
	"testing"

	"github.com/charmbracelet/glamour/styles"
	"github.com/charmbracelet/x/ansi"
	"github.com/yuin/goldmark"
)

func renderMarkdownHTMLForTest(t *testing.T, src string) string {
	t.Helper()
	md := goldmark.New(goldmark.WithExtensions(MarkdownExtensions()...))
	var buf bytes.Buffer
	if err := md.Convert([]byte(src), &buf); err != nil {
		t.Fatalf("convert %q: %v", src, err)
	}
	return buf.String()
}

func TestDoubleTildeStrikethroughLeavesTildeRangesLiteral(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  string
		want string
	}{
		{
			name: "range sentence",
			src:  "安全舒适区：10~30 个并发 API 请求，约 20~50 个活跃用户。",
			want: "<p>安全舒适区：10~30 个并发 API 请求，约 20~50 个活跃用户。</p>\n",
		},
		{
			name: "about prefix",
			src:  "about ~200 keys. See",
			want: "<p>about ~200 keys. See</p>\n",
		},
		{
			name: "double tilde still strikes",
			src:  "~~已删除~~ 和 10~30",
			want: "<p><del>已删除</del> 和 10~30</p>\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := renderMarkdownHTMLForTest(t, tc.src); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMarkdownRendererKeepsTildeRangesLiteral(t *testing.T) {
	r := NewMarkdownRenderer(WithoutCodeBlockErrorChip(styles.DarkStyleConfig), 80)
	out, err := r.Render("安全舒适区：10~30 个并发 API 请求，约 20~50 个活跃用户。\n\n~~已删除~~")
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	plain := ansi.Strip(out)
	if !strings.Contains(plain, "10~30") || !strings.Contains(plain, "20~50") {
		t.Fatalf("tilde ranges lost in rendered output: %q", plain)
	}
	if strings.Contains(plain, "~~") {
		t.Fatalf("explicit double-tilde markers should still be consumed as strikethrough: %q", plain)
	}
}
