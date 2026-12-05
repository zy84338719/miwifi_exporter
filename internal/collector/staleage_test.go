package collector_test

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/helloworlde/miwifi-exporter/internal/collector"
	"github.com/helloworlde/miwifi-exporter/internal/router"
	"github.com/helloworlde/miwifi-exporter/internal/testutil"
)

// staleSnapshotSource 是一个能返回指定快照的 Source 替身。
type staleSnapshotSource struct {
	snap   *router.Snapshot
	age    time.Duration
	shared bool
}

func (s *staleSnapshotSource) Collect(context.Context) *router.Snapshot { return s.snap }
func (s *staleSnapshotSource) Mode() string                             { return "poll" }
func (s *staleSnapshotSource) BreakerState() string                     { return "closed" }
func (s *staleSnapshotSource) LastSuccessAge() time.Duration            { return s.age }
func (s *staleSnapshotSource) LoginState() router.LoginState            { return router.LoginState{} }
func (s *staleSnapshotSource) StaleAges() map[string]float64 {
	if s.snap == nil {
		return nil
	}
	out := map[string]float64{}
	for name, st := range s.snap.Endpoint {
		if st.Stale {
			out[name] = st.StaleAge.Seconds()
		}
	}
	return out
}

// TestValueAgeMetrics 验证「数据有多旧」这件事在指标层看得见。
//
// 背景（真机案例）：影棚的路由器 httpd 卡死 12 小时，poll 模式下
// 每轮仍新建快照，于是 snapshot_age_seconds 一直显示「几秒前更新」——
// **看起来很新鲜**，而真实数据已经 12 小时没更新了。
// 只有 endpoint_stale_age_seconds 与 last_success_age_seconds 能说出真相。
func TestValueAgeMetrics(t *testing.T) {
	src := &staleSnapshotSource{
		age: 43200 * time.Second, // 12 小时
		snap: &router.Snapshot{
			CollectedAt: time.Now(),
			Endpoint: map[string]router.EndpointState{
				"status":   {OK: false, Stale: true, StaleAge: 43200 * time.Second},
				"lan_info": {OK: true},
			},
		},
	}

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

	// 逐端点：只有正在沿用陈旧值的端点才有年龄，且年龄就是那个值。
	if v, ok := lookup(t, fams, "miwifi_exporter_endpoint_stale_age_seconds",
		map[string]string{"host": "h1", "endpoint": "status"}); !ok || v != 43200 {
		t.Errorf("status 的 stale_age = %v (ok=%v)，期望 43200", v, ok)
	}
	if v, ok := lookup(t, fams, "miwifi_exporter_endpoint_stale_age_seconds",
		map[string]string{"host": "h1", "endpoint": "lan_info"}); !ok || v != 0 {
		t.Errorf("lan_info（刚采到）的 stale_age = %v (ok=%v)，期望 0", v, ok)
	}

	// 整机维度：最后一次成功采集距今多久。
	if v, ok := lookup(t, fams, "miwifi_exporter_last_success_age_seconds",
		map[string]string{"host": "h1"}); !ok || v != 43200 {
		t.Errorf("last_success_age = %v (ok=%v)，期望 43200", v, ok)
	}
}

// TestStaleEndpointsInRouterStatus 验证 /routers 里能直接看到陈旧端点与时长。
//
// 排障路径不该要求 ssh：指标能说「哪个端点旧了多久」，
// /routers 要能说「哪个端点旧了 + 旧了多久 + 熔断开没开」。
func TestStaleEndpointsInRouterStatus(t *testing.T) {
	fake := testutil.NewFakeRouter(t)

	set, err := collector.NewSet([]collector.RouterSpec{{
		Host: "h1", IP: fake.URL(), BaseURL: fake.URL(), Password: "pw",
		Timeout: 2 * time.Second,
	}}, collector.SetOptions{Namespace: "miwifi", Version: "test"})
	if err != nil {
		t.Fatalf("构造 Set 失败: %v", err)
	}
	inst := set.Instances()[0]

	// 先成功一轮产生留档，再让 lan_info 失败。
	inst.Source.Collect(context.Background())
	fake.SetFail("api/xqnetwork/lan_info", true)
	time.Sleep(1100 * time.Millisecond)
	inst.Source.Collect(context.Background())

	status := set.Status()
	if len(status) != 1 {
		t.Fatalf("Status() 返回 %d 台，期望 1", len(status))
	}
	st := status[0]

	if st.BreakerState == "" {
		t.Error("RouterStatus.BreakerState 不应为空")
	}
	if st.LastSuccessAgeSeconds <= 0 {
		t.Errorf("RouterStatus.LastSuccessAgeSeconds = %v，期望 >0（这一轮有端点失败）", st.LastSuccessAgeSeconds)
	}
	age, ok := st.StaleEndpoints["lan_info"]
	if !ok {
		t.Errorf("RouterStatus.StaleEndpoints 缺少 lan_info，实际: %v", st.StaleEndpoints)
	} else if age < 1 {
		t.Errorf("lan_info 的陈旧时长 = %v，期望 ≥1 秒", age)
	}
}
