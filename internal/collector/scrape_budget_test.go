package collector_test

import (
	"context"
	"testing"
	"time"

	"github.com/helloworlde/miwifi-exporter/internal/collector"
	"github.com/helloworlde/miwifi-exporter/internal/profile"
	"github.com/helloworlde/miwifi-exporter/internal/router"
	"github.com/helloworlde/miwifi-exporter/internal/testutil"
)

// TestPullModeUsesScrapeTimeoutAsWholeRoundBudget 验证 pull 模式的整轮采集预算
// 用的是 SCRAPE_TIMEOUT，而不是单请求的 ROUTER_TIMEOUT。
//
// 为什么重要：SCRAPE_TIMEOUT 曾被解析却从未使用（README 却写着它是
// 「pull 模式单次采集上限」，排障表还让人「调大它」——照做完全无效）。
// 实际后果是整轮 ctx 只有 ROUTER_TIMEOUT（默认 5s），于是
// ENDPOINT_TIMEOUTS=wifi_list=20s 这类**显式放宽**在 pull 模式下永远无效——
// 整轮的 ctx 只有 5s，端点再宽也超不出去。
func TestPullModeUsesScrapeTimeoutAsWholeRoundBudget(t *testing.T) {
	// 假路由器每个响应延迟 3s。
	//   - 登录本身受 ROUTER_TIMEOUT（5s）约束 ⇒ 3s 内能拿到 stok；
	//   - 整轮预算 5s（= ROUTER_TIMEOUT）⇒ 登录 3s + 请求 3s = 6s > 5s，超时被砍；
	//   - 整轮预算 15s（SCRAPE_TIMEOUT）⇒ 6s < 15s，采集成功。
	fake := testutil.NewFakeRouterWithDelay(t, 3*time.Second)

	newSet := func(scrapeBudget time.Duration) *collector.Set {
		set, err := collector.NewSet([]collector.RouterSpec{{
			Host: "h1", IP: fake.URL(), BaseURL: fake.URL(), Password: "pw",
			Timeout:       5 * time.Second,
			ScrapeTimeout: scrapeBudget,
			Profile:       profile.Minimal,
			Mode:          "pull",
		}}, collector.SetOptions{Namespace: "miwifi", Version: "test"})
		if err != nil {
			t.Fatalf("构造 Set 失败: %v", err)
		}
		return set
	}

	// 预算 = 单请求超时（5s）：整轮被砍断，采集失败。
	set := newSet(5 * time.Second)
	inst := set.Instances()[0]
	start := time.Now()
	snap, err := inst.Metrics.SnapshotFor(context.Background())
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("SnapshotFor 失败: %v", err)
	}
	if snap == nil || len(snap.Endpoint) == 0 {
		t.Fatalf("预算 5s 时应采不到数据，实际耗时 %v", elapsed)
	}

	// 预算 = SCRAPE_TIMEOUT（15s）：端点能拿到响应，采集成功。
	set2 := newSet(15 * time.Second)
	inst2 := set2.Instances()[0]
	snap2, err := inst2.Metrics.SnapshotFor(context.Background())
	if err != nil {
		t.Fatalf("SnapshotFor 失败: %v", err)
	}
	if snap2 == nil || len(snap2.Endpoint) == 0 {
		t.Fatalf("预算 15s 时应采到数据（登录+请求共需 6s）")
	}
	for name, st := range snap2.Endpoint {
		if !st.OK {
			t.Errorf("端点 %s 未成功: %v", name, st.Err)
		}
	}
}

// TestRouterSpecCarriesScrapeTimeout 兜底：spec 里的 ScrapeTimeout 必须真的
// 被 pull 模式用上（没有它时回退到 Timeout）。
func TestRouterSpecCarriesScrapeTimeout(t *testing.T) {
	_ = router.Snapshot{} // 保持 import 可见性（本测试不直接用 router 包）
	fake := testutil.NewFakeRouter(t)
	set, err := collector.NewSet([]collector.RouterSpec{{
		Host: "h1", IP: fake.URL(), BaseURL: fake.URL(), Password: "pw",
		Timeout: 3 * time.Second, ScrapeTimeout: 7 * time.Second,
		Profile: profile.Minimal, Mode: "pull",
	}}, collector.SetOptions{Namespace: "miwifi", Version: "test"})
	if err != nil {
		t.Fatalf("构造 Set 失败: %v", err)
	}
	if got := set.Instances()[0].Spec.ScrapeTimeout; got != 7*time.Second {
		t.Errorf("Spec.ScrapeTimeout = %v，期望 7s", got)
	}
}
