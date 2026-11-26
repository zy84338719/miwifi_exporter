package collector_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/oekit/concurrency/retry"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/expfmt"

	"github.com/helloworlde/miwifi-exporter/internal/collector"
	"github.com/helloworlde/miwifi-exporter/internal/router"
	"github.com/helloworlde/miwifi-exporter/internal/testutil"
)

// TestBreakerTransitionMetricAppearsInRegistry 端到端验证熔断迁移指标。
//
// 与 TestBreakerStateMetric（直接摆状态）互补：这里用**真的**客户端与
// **真的**熔断器——服务端下线 → 传输层失败 → 熔断跳闸 → 指标落进
// 真的 Prometheus registry。于是 miwifi_exporter_breaker_transitions_total
// 的指标名与 label 形状是被真实 gather 出来的，不是手写断言出来的。
func TestBreakerTransitionMetricAppearsInRegistry(t *testing.T) {
	fake := testutil.NewFakeRouter(t)

	c, err := router.New(router.Options{
		BaseURL:  fake.URL(),
		Password: "pw",
		Timeout:  2 * time.Second,
		Retry:    retry.Config{Attempts: 1},
		Host:     "h1",
	})
	if err != nil {
		t.Fatalf("构造 router.Client 失败: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })

	col, err := collector.New(collector.CollectorOptions{
		Namespace: "miwifi",
		Host:      "h1",
		Version:   "test",
		Source: collector.NewPullSource(collector.PullSourceOptions{
			Client:  c,
			Timeout: 2 * time.Second,
		}),
	})
	if err != nil {
		t.Fatalf("构造 Collector 失败: %v", err)
	}

	reg := prometheus.NewRegistry()
	if err := reg.Register(col); err != nil {
		t.Fatalf("注册 Collector 失败: %v", err)
	}
	if err := reg.Register(col.Self()); err != nil {
		t.Fatalf("注册自监控指标失败: %v", err)
	}

	// 第一次 gather：此时熔断器还是 closed，collector 由此开始「盯着」它。
	fams := gather(t, reg)
	if v, ok := lookup(t, fams, "miwifi_exporter_breaker_state", map[string]string{"host": "h1"}); !ok || v != 0 {
		t.Fatalf("初始 breaker_state = %v (ok=%v)，期望 0", v, ok)
	}

	// 服务端下线：后续请求变成传输层错误，熔断跳闸。
	fake.Server.Close()
	for i := 0; i < 20; i++ {
		_ = c.FetchAll(context.Background())
		if c.BreakerState() == "open" {
			break
		}
	}
	if got := c.BreakerState(); got != "open" {
		t.Fatalf("熔断状态 = %q，期望 open", got)
	}

	// 第二次 gather：状态变了，迁移计数落库。
	fams = gather(t, reg)
	if v, ok := lookup(t, fams, "miwifi_exporter_breaker_state", map[string]string{"host": "h1"}); !ok || v != 1 {
		t.Fatalf("熔断后 breaker_state = %v (ok=%v)，期望 1", v, ok)
	}
	v, ok := lookup(t, fams, "miwifi_exporter_breaker_transitions_total",
		map[string]string{"host": "h1", "from": "closed", "to": "open"})
	if !ok {
		t.Fatal("registry 里没有 miwifi_exporter_breaker_transitions_total 指标")
	}
	if v < 1 {
		t.Fatalf("熔断迁移计数 = %v，期望 ≥1", v)
	}

	// 指标名与 label 形状直接对着 exposition 文本断言——
	// 这是 dashboard 面板与告警规则引用的**完全相同**的字符串。
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather 失败: %v", err)
	}
	var buf bytes.Buffer
	enc := expfmt.NewEncoder(&buf, expfmt.NewFormat(expfmt.TypeTextPlain))
	for _, mf := range mfs {
		if err := enc.Encode(mf); err != nil {
			t.Fatalf("编码指标失败: %v", err)
		}
	}
	const want = `miwifi_exporter_breaker_transitions_total{from="closed",host="h1",to="open"}`
	if !strings.Contains(buf.String(), want) {
		t.Fatalf("exposition 里没有 %s\n实际输出:\n%s", want, buf.String())
	}
}
