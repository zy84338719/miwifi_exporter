package router_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/oekit/concurrency/retry"

	"github.com/helloworlde/miwifi-exporter/internal/router"
	"github.com/helloworlde/miwifi-exporter/internal/testutil"
)

// TestLoginStateRecordsFailure 验证「登录失败」这件事能被看见。
//
// 起因（2026-12-06）：影棚 RP04 的 CGI 挂了 —— 静态路径 58ms 就回，
// 但凡进 /cgi-bin/luci 就一个字节都不回。指标上只有 router_up=0 与
// breaker=open，**看不出根因在登录阶段**，排查花了半小时
// （翻容器日志 + 手工 curl 逐个路径试）。
//
// 有了 LoginState，「登录失败」与「端点坏了」就能一眼分开。
func TestLoginStateRecordsFailure(t *testing.T) {
	// 一个什么都回 500 的假路由器：登录页取不到 ⇒ 登录必然失败。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	c, err := router.New(router.Options{
		BaseURL:  srv.URL,
		Password: "pw",
		Timeout:  200 * time.Millisecond,
		Retry:    retry.Config{Attempts: 1},
	})
	if err != nil {
		t.Fatalf("构造 Client 失败: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })

	if st := c.LoginState(); st.Attempted {
		t.Fatalf("还没采集过就不该有登录尝试记录: %+v", st)
	}

	c.FetchAll(context.Background())

	st := c.LoginState()
	if !st.Attempted {
		t.Fatal("采集过了却没有登录尝试记录")
	}
	if st.OK {
		t.Error("登录页取不到，login_ok 应该是 0")
	}
	if st.Failures < 1 {
		t.Errorf("登录失败次数 = %d，期望 ≥ 1", st.Failures)
	}
}

// TestLoginStateRecordsSuccess 验证正常登录会被记成成功，且失败计数不增长。
func TestLoginStateRecordsSuccess(t *testing.T) {
	fake := testutil.NewFakeRouter(t)
	c := newRetryClient(t, fake, router.Options{})

	c.FetchAll(context.Background())

	st := c.LoginState()
	if !st.Attempted {
		t.Fatal("采集过了却没有登录尝试记录")
	}
	if !st.OK {
		t.Errorf("登录应当成功: %+v", st)
	}
	if st.Failures != 0 {
		t.Errorf("登录失败次数 = %d，期望 0", st.Failures)
	}
	if st.Duration <= 0 {
		t.Errorf("登录耗时 = %v，期望 > 0", st.Duration)
	}
}
