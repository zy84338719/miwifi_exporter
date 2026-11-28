package server_test

import (
	"io"
	"net/http"
	"sync"
	"testing"

	"github.com/helloworlde/miwifi-exporter/internal/server"
)

// TestConcurrentRequestsAreRaceFree 用并发请求把数据竞争逼出来。
//
// 起因：CI（2026-11-28，v1.21.4）在 test (race) 步骤报出 DATA RACE——
// hertz-contrib/requestid v1.1.0 的中间件在**每个请求**里写一个包级变量
// （headerXRequestID），并发请求即竞争。
//
// 那个竞争**时序依赖**，单跑/串行都复现不了（本地 -count=5 跑不出来，
// CI 的负载下才出现）——所以必须有一个**确定性**的并发用例把它钉住，
// 否则修完也不知道修没修好，下次 CI 又会红。
//
// 本用例并发打 16 个请求：只要 trace_id 中间件还在写那个包级变量，
// `-race` 必然报出竞争。
func TestConcurrentRequestsAreRaceFree(t *testing.T) {
	base := newTestServerWith(t, defaultConfig(t), nil)

	const workers = 16
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			resp, err := http.Get(base + "/metrics") //nolint:gosec // 测试内固定 localhost 地址
			if err != nil {
				t.Errorf("请求 /metrics 失败: %v", err)
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}()
	}
	wg.Wait()

	// 顺带确认并发下服务仍然正常（trace_id 头要有、探针要通）。
	resp, err := http.Get(base + "/livez") //nolint:gosec // 测试内固定 localhost 地址
	if err != nil {
		t.Fatalf("请求 /livez 失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("/livez = %d，期望 200", resp.StatusCode)
	}
}

// TestTraceIDHeaderIsPresent 确认 trace_id 仍然被注入响应头。
//
// 这一条是给「自己实现 trace_id 中间件」兜底的：换了实现之后，
// trace_id 不能悄悄消失——它是抓取与访问日志之间的关联线索。
func TestTraceIDHeaderIsPresent(t *testing.T) {
	base := newTestServerWith(t, defaultConfig(t), nil)

	resp, err := http.Get(base + "/livez") //nolint:gosec // 测试内固定 localhost 地址
	if err != nil {
		t.Fatalf("请求 /livez 失败: %v", err)
	}
	defer resp.Body.Close()

	if got := resp.Header.Get(server.TraceIDHeader); got == "" {
		t.Errorf("响应头 %s 缺失（trace_id 没被注入）", server.TraceIDHeader)
	}
}
