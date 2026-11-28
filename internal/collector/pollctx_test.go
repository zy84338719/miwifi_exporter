package collector_test

import (
	"context"
	"testing"
	"time"

	"github.com/helloworlde/miwifi-exporter/internal/collector"
	"github.com/helloworlde/miwifi-exporter/internal/router"
	"github.com/helloworlde/miwifi-exporter/internal/testutil"
)

// TestPollSourceNeverTouchesNetwork 验证 poll 模式的 scrape 路径**不发网络请求**。
//
// 这是 poll 模式的契约：后台 goroutine 负责采集，scrape 只读缓存。
//
// 过去这里有个「首轮还没跑完就同步采一次」的兜底，想让启动窗口里的
// /metrics 不空着。代价是（影棚 RP04 的 httpd 卡死场景）：
//
//   - 兜底采集排在后台轮询后面抢登录锁（loginMu 不可被 ctx 取消），
//     要等它把十个端点的登录尝试串行做完（实测 45s+）；
//   - 而 Prometheus 的 scrape_timeout 只有 10s ⇒ 超时即判定 target down
//     ⇒ up{job="miwifi-exporter"} 变 0 ⇒ MiwifiExporterDown 误报。
//
// 「空着」只是面板少几个点，「超时」却等于「采集机挂了」。
func TestPollSourceNeverTouchesNetwork(t *testing.T) {
	// 假路由器每个响应延迟 30s —— 模拟 httpd 卡死（接连接但不回话）。
	// 只要 Collect 碰了网络，这个测试就会拖到 30s 以上。
	fake := testutil.NewFakeRouterWithDelay(t, 30*time.Second)
	c, err := router.New(router.Options{
		BaseURL: fake.URL(), Password: "pw", Timeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("构造 router.Client 失败: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })

	src, err := collector.NewPollSource(collector.PollSourceOptions{
		Client: c, Interval: time.Hour,
	})
	if err != nil {
		t.Fatalf("构造 PollSource 失败: %v", err)
	}

	// 后台采集还没跑过 ⇒ 没有快照。此时 Collect 必须**立即**返回 nil。
	start := time.Now()
	snap := src.Collect(context.Background())
	elapsed := time.Since(start)

	if elapsed > time.Second {
		t.Errorf("Collect 耗时 %v —— poll 模式的 scrape 路径碰了网络", elapsed)
	}
	if snap != nil {
		t.Errorf("首轮未完成时 Collect 应返回 nil（还没采到），实际返回了快照")
	}
}
