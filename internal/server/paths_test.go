package server

import (
	"testing"

	"github.com/oekit/middleware"
)

// TestMergePathsDedupe 验证豁免路径清单去重且保留首次出现的顺序。
//
// 去重不是洁癖：cfg.MetricsPath 默认就是 "/metrics"，而它已经在
// mw.InfraPaths() 里了。不去重虽然不影响匹配结果，但清单里出现两条一样的
// 路径会让后来读代码的人以为「有两个不同的豁免规则」。
func TestMergePathsDedupe(t *testing.T) {
	got := mergePaths(mw.InfraPaths(), []string{"/metrics", "/routers", "/"})

	seen := make(map[string]int, len(got))
	for _, p := range got {
		seen[p]++
	}
	for p, n := range seen {
		if n > 1 {
			t.Errorf("路径 %q 出现了 %d 次，期望 1 次", p, n)
		}
	}

	// 顺序：上游清单在前，项目自有路径在后。
	first := mw.InfraPaths()[0]
	if got[0] != first {
		t.Errorf("首个路径 = %q，期望上游清单的首项 %q", got[0], first)
	}
	for _, want := range []string{"/metrics", "/healthz", "/livez", "/readyz", "/routers", "/"} {
		if seen[want] == 0 {
			t.Errorf("豁免清单缺少 %q，实际: %v", want, got)
		}
	}
}

// TestMergePathsSkipsEmpty 验证空串路径被丢弃。
func TestMergePathsSkipsEmpty(t *testing.T) {
	got := mergePaths([]string{"/a", "", "/b"}, []string{"", "/c"})
	want := []string{"/a", "/b", "/c"}
	if len(got) != len(want) {
		t.Fatalf("合并结果 = %v，期望 %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("第 %d 项 = %q，期望 %q", i, got[i], want[i])
		}
	}
}
