package router_test

import (
	"context"
	"testing"
	"time"

	"github.com/oekit/concurrency/retry"

	"github.com/helloworlde/miwifi-exporter/internal/router"
	"github.com/helloworlde/miwifi-exporter/internal/testutil"
)

// TestBreakerOpensAndReportsState 验证熔断真的会跳闸，且跳闸这件事可观测。
//
// 这是「路由器宕机 → 熔断打开 → 后续请求被本地拒绝」这条链路的端到端验证：
// 服务端下线后请求变成传输层错误（连接被拒），连续失败达到阈值即跳闸。
//
// 断言两件事：
//  1. BreakerState() 能读到跳闸后的状态——这是 exporter 自监控指标的原料；
//  2. 状态迁移回调被触发——这是「熔断什么时候跳的」最准确的时间来源。
func TestBreakerOpensAndReportsState(t *testing.T) {
	fake := testutil.NewFakeRouter(t)

	type transition struct {
		from, to string
	}
	var transitions []transition

	c, err := router.New(router.Options{
		BaseURL:  fake.URL(),
		Password: "pw",
		Timeout:  2 * time.Second,
		Retry:    retry.Config{Attempts: 1},
		Host:     "h1",
		OnBreakerStateChange: func(from, to string) {
			transitions = append(transitions, transition{from: from, to: to})
		},
	})
	if err != nil {
		t.Fatalf("构造 Client 失败: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })

	if got := c.BreakerState(); got != "closed" {
		t.Fatalf("初始熔断状态 = %q，期望 closed", got)
	}

	// 服务端下线：后续请求全部变成传输层错误。
	fake.Server.Close()

	for i := 0; i < 20; i++ {
		_ = c.FetchAll(context.Background())
		if c.BreakerState() == "open" {
			break
		}
	}

	if got := c.BreakerState(); got != "open" {
		t.Fatalf("服务端下线后熔断状态 = %q，期望 open", got)
	}

	if len(transitions) == 0 {
		t.Fatal("熔断跳闸时没有触发状态迁移回调")
	}
	last := transitions[len(transitions)-1]
	if last.to != "open" {
		t.Errorf("最后一次迁移 = %s→%s，期望迁移到 open", last.from, last.to)
	}
}
