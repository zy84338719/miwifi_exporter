package collector_test

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/helloworlde/miwifi-exporter/internal/collector"
	"github.com/helloworlde/miwifi-exporter/internal/router"
)

// mutableSource 是一个熔断状态可变的 Source 替身。
//
// 真实熔断器要靠连续失败才会跳闸，测试里等它跳闸既慢又不稳；
// 这里直接把状态摆出来，专注验证「状态 → 指标」这段映射。
type mutableSource struct {
	state string
}

func (m *mutableSource) Collect(context.Context) *router.Snapshot { return nil }
func (m *mutableSource) Mode() string                             { return "pull" }
func (m *mutableSource) BreakerState() string                     { return m.state }
func (m *mutableSource) LastSuccessAge() time.Duration            { return 0 }
func (m *mutableSource) StaleAges() map[string]float64            { return nil }
func (m *mutableSource) LoginState() router.LoginState            { return router.LoginState{} }

// TestBreakerStateMetric 验证熔断状态会变成可监控的指标。
//
// 这一族指标存在的理由：「路由器采不到数据」有两种完全不同的形态——
// 熔断前是「请求发出去了但失败」，熔断后是「本地直接拒绝、压根没发请求」。
// 不把它们分开，只能在 /routers 里读到一句 "circuit breaker is open"。
func TestBreakerStateMetric(t *testing.T) {
	src := &mutableSource{state: "closed"}
	c, err := collector.New(collector.CollectorOptions{
		Namespace: "miwifi", Host: "h1", Version: "test", Source: src,
	})
	if err != nil {
		t.Fatalf("构造 Collector 失败: %v", err)
	}

	reg := prometheus.NewRegistry()
	if err := reg.Register(c); err != nil {
		t.Fatalf("注册 Collector 失败: %v", err)
	}
	if err := reg.Register(c.Self()); err != nil {
		t.Fatalf("注册自监控指标失败: %v", err)
	}

	// 初始状态：closed（0），且没有发生过迁移。
	fams := gather(t, reg)
	if v, ok := lookup(t, fams, "miwifi_exporter_breaker_state", map[string]string{"host": "h1"}); !ok || v != 0 {
		t.Fatalf("初始 breaker_state = %v (ok=%v)，期望 0", v, ok)
	}
	if fam, ok := fams["miwifi_exporter_breaker_transitions_total"]; ok && len(fam.GetMetric()) > 0 {
		t.Fatalf("首次抓取不应产生熔断迁移计数，实际有 %d 条", len(fam.GetMetric()))
	}

	// 熔断打开。
	src.state = "open"
	fams = gather(t, reg)
	if v, ok := lookup(t, fams, "miwifi_exporter_breaker_state", map[string]string{"host": "h1"}); !ok || v != 1 {
		t.Fatalf("熔断打开后 breaker_state = %v (ok=%v)，期望 1", v, ok)
	}
	if v, ok := lookup(t, fams, "miwifi_exporter_breaker_transitions_total",
		map[string]string{"host": "h1", "from": "closed", "to": "open"}); !ok || v != 1 {
		t.Fatalf("迁移计数 = %v (ok=%v)，期望 1", v, ok)
	}

	// 保持 open：状态不变，不应重复计迁移。
	fams = gather(t, reg)
	if v, ok := lookup(t, fams, "miwifi_exporter_breaker_transitions_total",
		map[string]string{"host": "h1", "from": "closed", "to": "open"}); !ok || v != 1 {
		t.Fatalf("状态未变时迁移计数 = %v (ok=%v)，期望仍是 1", v, ok)
	}

	// 熔断恢复。
	src.state = "closed"
	fams = gather(t, reg)
	if v, ok := lookup(t, fams, "miwifi_exporter_breaker_transitions_total",
		map[string]string{"host": "h1", "from": "open", "to": "closed"}); !ok || v != 1 {
		t.Fatalf("恢复迁移计数 = %v (ok=%v)，期望 1", v, ok)
	}
}

// TestScrapeSharedCounterExists 验证「复用了并发中的采集结果」这个信号被计了下来。
//
// 这个计数此前拿不到：Prometheus 不保证同一 target 不会被并发拉取，
// 而每轮真采集都会打十个路由器接口。折叠到底生效没有，
// 过去只能靠耗时猜——上游 concurrency#18 补的 DoShared 给了确定信号。
func TestScrapeSharedCounterExists(t *testing.T) {
	src := &mutableSource{state: "closed"}
	c, err := collector.New(collector.CollectorOptions{
		Namespace: "miwifi", Host: "h1", Version: "test", Source: src,
	})
	if err != nil {
		t.Fatalf("构造 Collector 失败: %v", err)
	}
	reg := prometheus.NewRegistry()
	if err := reg.Register(c); err != nil {
		t.Fatalf("注册 Collector 失败: %v", err)
	}
	if err := reg.Register(c.Self()); err != nil {
		t.Fatalf("注册自监控指标失败: %v", err)
	}

	fams := gather(t, reg)
	fam, ok := fams["miwifi_exporter_scrape_shared_total"]
	if !ok {
		t.Fatal("缺少 miwifi_exporter_scrape_shared_total 指标")
	}
	if len(fam.GetMetric()) != 1 {
		t.Fatalf("scrape_shared_total 序列数 = %d，期望 1", len(fam.GetMetric()))
	}
	m := fam.GetMetric()[0]
	if got := m.GetLabel()[0].GetValue(); got != "h1" {
		t.Fatalf("host 标签 = %q，期望 h1", got)
	}
	if v := m.GetCounter().GetValue(); v != 0 {
		t.Fatalf("未发生折叠时计数 = %v，期望 0", v)
	}
}
