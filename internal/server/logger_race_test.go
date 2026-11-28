package server_test

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/helloworlde/miwifi-exporter/internal/collector"
	appcfg "github.com/helloworlde/miwifi-exporter/internal/config"
	"github.com/helloworlde/miwifi-exporter/internal/router"
	"github.com/helloworlde/miwifi-exporter/internal/server"
	"github.com/helloworlde/miwifi-exporter/internal/testutil"
)

// TestServerCreationDoesNotMutateGlobalLogger 验证「创建 server 不会改全局 logger」。
//
// 起因：CI 的 -race 报出（2026-11-28，v1.21.5）：
//
//	Write at 0x... by goroutine 250:
//	  github.com/cloudwego/hertz/pkg/common/hlog.SetSystemLogger()
//	  github.com/helloworlde/miwifi-exporter/internal/server.New()
//	Previous read at 0x... by goroutine 234:
//	  github.com/cloudwego/hertz/pkg/app/server.(*Hertz).Spin()

// 根因：`hlog.SetLogger` 写的是**进程级全局**，而它被放在了**构造函数**里——
// 于是「A server 正在 Spin（读那个全局 logger）」与
// 「B server.New 把它改掉」构成数据竞争。
// 生产环境只有一个 server 所以看不出来；测试里每个用例都建一个就炸，
// 而且是**时序依赖** ⇒ 偶发 ⇒ 极易被当成偶发问题放过。
//
// 本用例并发地建多个 server（各自 New + Spin），把「写」与「读」逼到重叠：
// 旧实现下**确定性**报出 DATA RACE，修复后通过。
//
// 修法：全局变更移到进程启动（main.go 的 run()），构造函数不再碰它。
func TestServerCreationDoesNotMutateGlobalLogger(t *testing.T) {
	const servers = 8
	ports := freePorts(t, servers)

	var wg sync.WaitGroup
	wg.Add(servers)
	for i := 0; i < servers; i++ {
		go func(port int) {
			defer wg.Done()
			fake := testutil.NewFakeRouter(t)
			client, err := router.New(router.Options{
				BaseURL: fake.URL(), Password: "pw", Timeout: 3 * time.Second,
			})
			if err != nil {
				return
			}
			defer func() { _ = client.Close(context.Background()) }()

			c, err := collector.New(collector.CollectorOptions{
				Namespace: "miwifi", Host: "racehost", Version: "test",
				Source: collector.NewPullSource(collector.PullSourceOptions{
					Client: client, Timeout: 5 * time.Second,
				}),
			})
			if err != nil {
				return
			}
			reg := prometheus.NewRegistry()
			if err := reg.Register(c); err != nil {
				return
			}
			if err := reg.Register(c.Self()); err != nil {
				return
			}

			h, err := server.New(server.Options{
				Config:   cfgForPort(port),
				Registry: reg,
			})
			if err != nil {
				return
			}
			go h.Spin()
			time.Sleep(80 * time.Millisecond)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = h.Shutdown(ctx)
		}(ports[i])
	}
	wg.Wait()
}

// freePorts 取 n 个互不相同的空闲端口。
//
// 关键是**先全部占住再一起释放**：边取边放会拿到重复端口（同一端口被两个
// server 同时绑定 → "address already in use" 的 panic），把并发用例变成
// 端口冲突的假失败。
func freePorts(t *testing.T, n int) []int {
	t.Helper()
	listeners := make([]net.Listener, 0, n)
	ports := make([]int, 0, n)
	for i := 0; i < n; i++ {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("分配端口失败: %v", err)
		}
		listeners = append(listeners, l)
		ports = append(ports, l.Addr().(*net.TCPAddr).Port)
	}
	for _, l := range listeners {
		_ = l.Close()
	}
	return ports
}

// cfgForPort 造一个只关心端口的最小配置。
func cfgForPort(port int) *appcfg.Config {
	return &appcfg.Config{
		Port:            port,
		MetricsPath:     "/metrics",
		Namespace:       "miwifi",
		RouterHost:      "racehost",
		CollectMode:     "pull",
		RouterTimeout:   2 * time.Second,
		ShutdownTimeout: time.Second,
	}
}
