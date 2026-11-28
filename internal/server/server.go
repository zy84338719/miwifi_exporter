// Package server 负责 HTTP 暴露层：/metrics、健康探针与首页。
//
// 底座是 oekit 的 Hertz 集成（middleware 标准栈 + bootstrap 生命周期 +
// bootstrap/healthz 探针），路由本身保持极薄——采集逻辑一律在 internal/collector。
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"reflect"
	"strconv"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	"github.com/oekit/bootstrap/healthz"
	hertzmetrics "github.com/oekit/hertz/metrics"
	"github.com/oekit/logx"
	mw "github.com/oekit/middleware"
	oerr "github.com/oekit/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/helloworlde/miwifi-exporter/internal/config"
)

// ServiceName 是日志与 healthz 中使用的服务名。
const ServiceName = "miwifi-exporter"

// contextCollector 是「愿意接收请求 context」的采集器能力。
//
// 刻意定义成接口而不是直接依赖 collector.Collector：
// server 包不应该知道采集器长什么样，只要它能接住 context 就行。
type contextCollector interface {
	SetRequestContext(ctx context.Context)
}

// Options 是 HTTP 服务的构造参数。
type Options struct {
	Config *config.Config
	// Registry 是暴露在 /metrics 上的注册表（包含路由器指标与 exporter 自监控指标）。
	Registry *prometheus.Registry
	// ReadyCheck 可选，用于 /readyz 汇报 exporter 自身是否已就绪。
	ReadyCheck func(context.Context) error
	// RouterStatus 可选：返回逐台路由器的状态结构（可 JSON 序列化），
	// 供 /routers 端点与首页使用。
	//
	// 刻意用 `func() any` 而不是具体的类型：server 层不该知道采集层的
	// 状态结构长什么样，只负责把它呈现出来。
	RouterStatus func() any
	// ContextCollector 可选：实现了 SetRequestContext 的采集器。
	//
	// 注入请求 context 后，Prometheus 到了 scrape_timeout 断开时，
	// exporter 会真的停下来，而不是把十个接口白跑完。
	ContextCollector contextCollector
	// Logger 覆盖默认 logger。
	Logger logx.Logger
	// LogLevel 决定框架日志的级别。
	LogLevel logx.Level
}

// New 构造并装配 Hertz 实例（尚未启动）。
func New(opts Options) (*server.Hertz, error) {
	cfg := opts.Config
	if cfg == nil {
		return nil, oerr.NewBadRequestError("server: Config 不能为空")
	}
	if opts.Registry == nil {
		return nil, oerr.NewBadRequestError("server: Registry 不能为空")
	}

	logger := opts.Logger
	if logger == nil {
		logger = logx.Delegating("server")
	}

	h := server.New(
		server.WithHostPorts(fmt.Sprintf(":%d", cfg.Port)),
		server.WithExitWaitTime(cfg.ShutdownTimeout),
	)
	// Hertz 框架自身的日志（连接异常、路由警告）接回 logx，否则会绕过日志门面
	// 直接打到 stderr，且不带 service 与结构化字段。
	//
	// ⚠ 但**不在这里接**——hlog.SetLogger 写的是**进程级全局**，
	// 而构造函数不该改全局状态：并发调用 New（或前一个 server 还在服务、
	// 它的 goroutine 正在读那个全局 logger）就是数据竞争。
	// CI 的 -race 在 2026-11-28 报出过：
	//   Write at ... by goroutine 250: hlog.SetSystemLogger() ← server.New()
	// 全局变更属于**进程启动**——已移到 main.go 的 run() 里，进程内只做一次。
	//
	// 这里必须传 slog/std 后端，绝不能传 hlog 背端的 Logger——那会形成
	// adapter → logx → hlog → adapter 的无限递归，直接把进程打到栈溢出。

	// 标准栈：TraceID → Recovery → Response → AccessLog。
	//
	// 这里曾手搓整条栈，只因为当时的 mw.DefaultMiddleware 把 StackConfig.SkipPaths
	// 只喂给 AccessLog，Response 仍会把 /metrics 包成 {code,data,...} 信封。
	// middleware v0.8.0 起 SkipPaths 已贯通 Response（见 oekit/middleware#15），
	// 「一键标准栈」终于能直接用在带标准协议端点的服务上了。
	//
	// 探活与标准协议端点用上游 mw.InfraPaths() 给出的单一清单
	// （/metrics /healthz /livez /readyz /ping /health /ready /buildVersion），
	// 本项目再补上自己的 /routers 与首页。
	//
	// 走上游清单而不是自己抄一份：探活路径是「所有中间件共用同一份豁免面」的
	// 契约（middleware#187 起 SkipPaths 语义在 Response / AccessLog /
	// RateLimit 三处同源），上游新增标准路径时不必再手工同步一遍。
	//
	// /routers 必须豁免：它返回裸 JSON 数组，被包壳后 curl | jq 就不好用。
	//
	// 但**不再用 mw.DefaultMiddleware**：它内部的 hmw 走 hertz-contrib/requestid，
	// 那个包每个请求都写一个包级变量 ⇒ 并发请求即数据竞争
	//（2026-11-28 CI 的 -race 报出，详见 traceid.go 的说明）。
	// 于是这里自己拼栈：trace_id 用我们自己的实现（traceid.go），
	// 其余三件（Recovery / Response / AccessLog）直接用上游的，
	// 语义与 mw.DefaultMiddleware 等价（我们没开 Prometheus 中间件与
	// AccessLog 附加选项，也没关响应包壳）。
	//
	// ⚠ **栈里必须有 Recovery**：Hertz 引擎级 recover 仅在 PanicHandler 非 nil 时
	// 挂 defer（server.New 不设默认值），netpoll 连接层同样不 recover——
	// 没有 Recovery 的 handler panic 会直接断连甚至带崩进程。
	skipPaths := mergePaths(mw.InfraPaths(), []string{cfg.MetricsPath, "/routers", "/"})
	stack := []app.HandlerFunc{
		traceIDMiddleware(),
		mw.RecoveryMiddleware(),
		mw.ResponseMiddleware(mw.WithSkipPaths(skipPaths...)),
		mw.AccessLogMiddleware(mw.WithAccessLogSkipPaths(skipPaths...)),
	}
	for _, m := range stack {
		h.Use(m)
	}

	// /metrics 走 oekit 的 metrics 适配器：它会把 Accept-Encoding / Accept
	// 透传给 promhttp，gzip 压缩与 OpenMetrics 协商因此能正常工作。
	metricsHandler := hertzmetrics.MetricsHandlerFor(opts.Registry)
	if opts.ContextCollector != nil {
		injector := opts.ContextCollector
		h.GET(cfg.MetricsPath, func(ctx context.Context, c *app.RequestContext) {
			injector.SetRequestContext(ctx)
			metricsHandler(ctx, c)
		})
	} else {
		h.GET(cfg.MetricsPath, metricsHandler)
	}

	h.GET("/healthz", healthHandler)
	h.GET("/readyz", healthHandler)
	// /livez 只看进程存活，恒 200 —— 探活绝不能依赖路由器，否则路由器重启
	// 会连带把 exporter 一起重启。
	h.GET("/livez", func(_ context.Context, c *app.RequestContext) {
		c.Data(200, "application/json; charset=utf-8", []byte(`{"status":"ok"}`))
	})
	h.GET("/", landingHandler(cfg, logger, opts.RouterStatus))
	// /routers：现场排障用。指标能告诉你「出问题了」，但看不出
	// 「是哪台、哪个端点、被谁跳过、为什么」——这个端点补上那段信息。
	if opts.RouterStatus != nil {
		h.GET("/routers", routerStatusHandler(opts.RouterStatus))
	}

	// 把就绪判据挂进 healthz 的全局注册表，/healthz 与 /readyz 都会带上它。
	//
	// healthz 用的是包级 singleton，因此 New 每个进程应当只调一次；
	// 重复调用会让同名 check 被追加多次（测试里会看到 check 数量增长）。
	if opts.ReadyCheck != nil {
		healthz.RegisterCheck(readyCheckName, healthz.Check(opts.ReadyCheck))
	}

	logger.Info("HTTP 服务已装配", "port", cfg.Port, "metrics_path", cfg.MetricsPath)
	return h, nil
}

// readyCheckName 是 readiness 检查在 healthz 注册表里的名字。
const readyCheckName = "exporter"

// mergePaths 合并多组路径并去重，保留首次出现的顺序。
//
// 去重不是洁癖：cfg.MetricsPath 默认就是 "/metrics"，而它已经在
// mw.InfraPaths() 里了。不去重虽然不影响匹配结果，但清单里出现两条一样的
// 路径会让后来读代码的人以为「有两个不同的豁免规则」。
func mergePaths(groups ...[]string) []string {
	seen := make(map[string]struct{})
	out := make([]string, 0, len(groups)*4)
	for _, g := range groups {
		for _, p := range g {
			if p == "" {
				continue
			}
			if _, ok := seen[p]; ok {
				continue
			}
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	return out
}

// healthHandler 处理 /healthz 与 /readyz。
//
// 刻意**不**把「路由器是否可达」做成探针失败：exporter 的价值恰恰在于
// 路由器出问题时仍能把「出问题」这件事暴露成指标。把探针绑到路由器上，
// K8s 会把 Pod 摘出 Service，结果是连告警指标都抓不到了。
// 路由器健康度请看 miwifi_exporter_router_up 与 miwifi_exporter_endpoint_up。
func healthHandler(ctx context.Context, c *app.RequestContext) {
	status, body := healthz.Handle(ctx)
	c.Data(status, "application/json; charset=utf-8", []byte(body))
}

// landingHandler 是首页。
//
// 多路由器之后，首页最有用的信息是「我在采哪几台、各自什么状态」，
// 所以直接渲染成一张表，而不是只丢一个 Metrics 链接。
func landingHandler(cfg *config.Config, logger logx.Logger, status func() any) app.HandlerFunc {
	return func(_ context.Context, c *app.RequestContext) {
		c.Data(consts.StatusOK, "text/html; charset=utf-8", []byte(renderIndex(cfg, status)))
	}
}

func renderIndex(cfg *config.Config, status func() any) string {
	var b strings.Builder
	b.WriteString(`<html><head><title>miwifi-exporter</title>
<meta name="viewport" content="width=device-width,initial-scale=1"></head><body>
<h1>miwifi-exporter</h1>
<p>Prometheus exporter for Xiaomi MiWiFi routers.</p>
<ul>
	<li><a href="` + cfg.MetricsPath + `">Metrics</a></li>`)
	if status != nil {
		b.WriteString(`<li><a href="/routers">Routers</a></li>`)
	}
	b.WriteString(`<li><a href="/healthz">Health</a></li>
	<li><a href="/readyz">Ready</a></li>
	<li><a href="/livez">Live</a></li>
</ul>`)

	if status != nil {
		b.WriteString("<h2>Routers</h2>\n")
		b.WriteString(renderRouterTable(status()))
	}
	b.WriteString("</body></html>")
	return b.String()
}

// renderRouterTable 把逐台状态渲染成表格。
//
// 用反射而不是让 server 依赖 collector 的具体类型：server 是最外层，
// 依赖倒置在这里比少写一个 import 重要。
func renderRouterTable(status any) string {
	v := reflect.ValueOf(status)
	if !v.IsValid() || v.Kind() != reflect.Slice {
		return ""
	}

	cell := func(item reflect.Value, name string) string {
		f := item.FieldByName(name)
		if !f.IsValid() {
			return ""
		}
		switch f.Kind() {
		case reflect.String:
			return html.EscapeString(f.String())
		case reflect.Bool:
			if f.Bool() {
				return "yes"
			}
			return "no"
		case reflect.Int, reflect.Int64:
			return strconv.FormatInt(f.Int(), 10)
		case reflect.Slice:
			parts := make([]string, 0, f.Len())
			for j := 0; j < f.Len(); j++ {
				parts = append(parts, html.EscapeString(f.Index(j).String()))
			}
			return strings.Join(parts, ", ")
		default:
			return ""
		}
	}

	var b strings.Builder
	b.WriteString(`<table border="1" cellpadding="4" cellspacing="0">
<tr><th>host</th><th>ip</th><th>profile</th><th>mode</th><th>ready</th>` +
		`<th>schema</th><th>enabled endpoints</th><th>disabled</th><th>timeouts</th></tr>`)

	for i := 0; i < v.Len(); i++ {
		item := v.Index(i)
		fmt.Fprintf(&b,
			"<tr><td>%s</td><td>%s</td><td>%s</td><td>%s</td><td>%s</td><td>%s</td><td>%s</td><td>%s</td><td>%s</td></tr>",
			cell(item, "Host"), cell(item, "IP"), cell(item, "Profile"), cell(item, "Mode"),
			cell(item, "Ready"), cell(item, "SchemaAligned"),
			cell(item, "Endpoints"), cell(item, "Disabled"), cell(item, "Timeouts"))
	}
	b.WriteString("</table>")
	return b.String()
}

// routerStatusHandler 提供 /routers 的 JSON 输出。
func routerStatusHandler(status func() any) app.HandlerFunc {
	return func(_ context.Context, c *app.RequestContext) {
		body, err := json.Marshal(status())
		if err != nil {
			c.Data(consts.StatusInternalServerError, "application/json; charset=utf-8",
				[]byte(`{"error":"marshal router status failed"}`))
			return
		}
		c.Data(consts.StatusOK, "application/json; charset=utf-8", body)
	}
}
