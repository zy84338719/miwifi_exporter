package collector_test

import (
	"context"
	"testing"
	"time"

	"github.com/helloworlde/miwifi-exporter/internal/collector"
	"github.com/helloworlde/miwifi-exporter/internal/router"
	"github.com/helloworlde/miwifi-exporter/internal/testutil"
)

// TestPollSourceRespectsContext 验证 poll 模式的首轮兜底采集**有预算**。
//
// 背景（真机实测）：影棚那台 RP04 的 httpd 卡死后，poll 模式的首轮兜底
// 采集用的是 context.Background()，完全不受 scrape deadline 约束——
// /metrics 一直挂到采集自己放弃（45s+），而 Prometheus 的 scrape_timeout
// 只有 10s。超时即判定 target down ⇒ up 变成 0 ⇒ MiwifiExporterDown
// 这条「采集机挂了」的告警**误报**。
//
// 兜底采集的用意是「启动初期别让 /metrics 空着」，不是无视超时。
func TestPollSourceRespectsContext(t *testing.T) {
	// 假路由器每个响应延迟 30s —— 模拟 httpd 卡死（接连接但不回话）。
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

	// 无 deadline 的 ctx：此时应该由兜底采集自己的预算兜住。
	start := time.Now()
	_ = src.Collect(context.Background())
	elapsed := time.Since(start)

	if elapsed > 10*time.Second {
		t.Errorf("兜底采集耗时 %v，远超 3s 预算（采集器假装路由器每响应延迟 30s）", elapsed)
	}
	if elapsed < time.Second {
		t.Errorf("兜底采集耗时 %v，短得可疑——预算逻辑可能没生效", elapsed)
	}

	// ctx 自带 deadline 时，预算应取两者中更小的那个。
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start = time.Now()
	_ = src.Collect(ctx)
	elapsed = time.Since(start)
	if elapsed > 3*time.Second {
		t.Errorf("带 deadline 的兜底采集耗时 %v，期望 ≤3s", elapsed)
	}
}
