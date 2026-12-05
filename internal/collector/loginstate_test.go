package collector_test

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/helloworlde/miwifi-exporter/internal/collector"
	"github.com/helloworlde/miwifi-exporter/internal/router"
)

// loginSource 是一个登录状态可变的 Source 替身。
type loginSource struct {
	st router.LoginState
}

func (l *loginSource) Collect(context.Context) *router.Snapshot { return nil }
func (l *loginSource) Mode() string                             { return "pull" }
func (l *loginSource) BreakerState() string                     { return "closed" }
func (l *loginSource) LastSuccessAge() time.Duration            { return 0 }
func (l *loginSource) StaleAges() map[string]float64            { return nil }
func (l *loginSource) LoginState() router.LoginState            { return l.st }

// TestLoginStateMetrics 验证「登录失败」会变成可监控的指标。
//
// 这一族指标存在的理由：2026-12-06 排查影棚 RP04 时，指标上只有
// router_up=0 与 breaker=open，看不出根因在登录阶段（设备的 CGI 挂了，
// 登录页一个字节都不回），只能翻容器日志再手工 curl 逐个路径试，耗时半小时。
//
// 现在这两种形态直接可分：login_ok=1 ⇒ 登录没问题；login_ok=0 ⇒ 卡在登录。
func TestLoginStateMetrics(t *testing.T) {
	src := &loginSource{}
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

	// 还没登录过：不产出指标 —— 不能把「还没试」说成「试了并失败」。
	fams := gather(t, reg)
	if fam, ok := fams["miwifi_exporter_login_ok"]; ok && len(fam.GetMetric()) > 0 {
		t.Fatalf("还没尝试过登录就不该产出 login_ok，实际有 %d 条", len(fam.GetMetric()))
	}

	// 登录失败。
	src.st = router.LoginState{Attempted: true, OK: false, Duration: 5 * time.Second, Failures: 7}
	fams = gather(t, reg)
	if v, ok := lookup(t, fams, "miwifi_exporter_login_ok", map[string]string{"host": "h1"}); !ok || v != 0 {
		t.Fatalf("login_ok = %v (ok=%v)，期望 0", v, ok)
	}
	if v, ok := lookup(t, fams, "miwifi_exporter_login_duration_seconds", map[string]string{"host": "h1"}); !ok || v != 5 {
		t.Fatalf("login_duration_seconds = %v (ok=%v)，期望 5", v, ok)
	}
	if v, ok := lookup(t, fams, "miwifi_exporter_login_failures_total", map[string]string{"host": "h1"}); !ok || v != 7 {
		t.Fatalf("login_failures_total = %v (ok=%v)，期望 7", v, ok)
	}

	// 登录恢复：login_ok 回到 1，累计失败数**不再增加**（counter 只增不减）。
	src.st = router.LoginState{Attempted: true, OK: true, Duration: 200 * time.Millisecond, Failures: 7}
	fams = gather(t, reg)
	if v, ok := lookup(t, fams, "miwifi_exporter_login_ok", map[string]string{"host": "h1"}); !ok || v != 1 {
		t.Fatalf("恢复后 login_ok = %v (ok=%v)，期望 1", v, ok)
	}
	if v, ok := lookup(t, fams, "miwifi_exporter_login_failures_total", map[string]string{"host": "h1"}); !ok || v != 7 {
		t.Fatalf("恢复后 login_failures_total = %v (ok=%v)，期望仍是 7（counter 只能增不能减）", v, ok)
	}
}
