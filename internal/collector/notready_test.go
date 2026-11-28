package collector_test

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/helloworlde/miwifi-exporter/internal/collector"
	"github.com/helloworlde/miwifi-exporter/internal/profile"
	"github.com/helloworlde/miwifi-exporter/internal/testutil"
)

// TestSetDoesNotCountNotReadyAsFailure 验证「还没采到」不被算成「采集失败」。
//
// 这是本次演进里踩得最深的坑，值得把路径记清楚：
//
//   - Set.Collect **不走** Collector.Collect——它自己起 goroutine 采集，
//     再逐台 Emit。自监控指标是最后统一 Collect 的。
//   - 因此「snap == nil 不计 failure」的判断如果只改在 Observe 里，
//     Set 这条路径上仍然会被 MarkUnreachable() 记成 failure。
//   - 后果：每次 exporter 重启的启动窗口里 scrape_total{result="failure"}
//     都会涨 ⇒ MiwifiCollectRepeatedFailure 误报。
//
// 断言：首轮后台采集还没跑完时 Gather，failure 计数必须是 0，
// 而 router_up 必须是 0（「没采到」这件事由它表达）。
func TestSetDoesNotCountNotReadyAsFailure(t *testing.T) {
	fake := testutil.NewFakeRouter(t)

	set, err := collector.NewSet([]collector.RouterSpec{{
		Host: "h1", IP: fake.URL(), BaseURL: fake.URL(), Password: "pw",
		Timeout:  2 * time.Second,
		Profile:  profile.NoScan,
		Mode:     collector.ModePoll,
		Interval: time.Hour,
	}}, collector.SetOptions{Namespace: "miwifi", Version: "test"})
	if err != nil {
		t.Fatalf("构造 Set 失败: %v", err)
	}

	reg := prometheus.NewRegistry()
	if err := reg.Register(set); err != nil {
		t.Fatalf("注册 Set 失败: %v", err)
	}

	// 没有启动后台采集 ⇒ 首轮还没跑完 ⇒ Source 返回 nil。
	fams := gather(t, reg)

	if v, ok := lookup(t, fams, "miwifi_exporter_scrape_total",
		map[string]string{"host": "h1", "mode": "poll", "result": "failure"}); !ok || v != 0 {
		t.Errorf("「还没采到」被记成了 failure=%v，期望 0", v)
	}
	if v, ok := lookup(t, fams, "miwifi_exporter_router_up",
		map[string]string{"host": "h1"}); !ok || v != 0 {
		t.Errorf("router_up = %v (ok=%v)，期望 0（没采到数据）", v, ok)
	}

	// /readyz 应当是「未就绪」——这才是「还没采到」的正确表达方式。
	if set.Ready(context.Background()) == nil {
		t.Error("首轮未完成时 Ready 应当返回错误")
	}
}
