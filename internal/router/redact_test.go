package router_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/oekit/concurrency/retry"

	"github.com/helloworlde/miwifi-exporter/internal/router"
	"github.com/helloworlde/miwifi-exporter/internal/testutil"
)

// TestStokNotLeakedInEndpointErrors 验证会话凭据 stok 不会随错误消息流出去。
//
// 真实泄漏路径 (2026-11-28 在 Home-RA70 上实测到): 端点超时 ⇒ Go 的
// http.Client 返回 *url.Error, 其文本带完整 URL ⇒ URL 里带 stok ⇒
// 错误文本进 collector 的 EndpointErrors ⇒ /routers (**无认证**的 HTTP 接口)
// 直接把会话凭据写进响应体。
//
// 这里让假路由器的延迟大于客户端超时, 逼出传输层错误 (*url.Error)。
func TestStokNotLeakedInEndpointErrors(t *testing.T) {
	const secret = "SECRET-STOK-must-never-appear"

	fake := testutil.NewFakeRouterWithDelay(t, 2*time.Second)
	fake.SetStok(secret)

	c, err := router.New(router.Options{
		BaseURL:  fake.URL(),
		Password: "pw",
		Timeout:  300 * time.Millisecond,
		Retry:    retry.Config{Attempts: 1},
	})
	if err != nil {
		t.Fatalf("构造 router.Client 失败: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })

	c.FetchAll(context.Background())

	errs := c.LastErrors()
	if len(errs) == 0 {
		t.Fatal("应当有端点失败(超时), 实际一条错误都没有 —— 测试没打到点上")
	}
	for name, text := range errs {
		if strings.Contains(text, secret) {
			t.Fatalf("端点 %s 的失败原因泄露了 stok: %s", name, text)
		}
		// 抹掉凭据不能连诊断信息一起抹掉: 端点名仍要看得见。
		if !strings.Contains(text, "stok=***") {
			t.Fatalf("端点 %s 的失败原因里找不到抹过的 stok 标记: %s", name, text)
		}
	}
}
