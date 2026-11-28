// Command miwifi-exporter 是一个 Prometheus exporter，用于采集小米路由器（MiWiFi）状态。
//
// 采集链路走 oekit（github.com/oekit/*）的模块矩阵：logx 日志门面、pkg/errors 错误、
// concurrency 的并发/重试/熔断/单飞、core/config 配置加载、bootstrap 生命周期、
// middleware 中间件栈、hertz HTTP 运行时。
package main

import (
	"flag"
	"fmt"
	"os"
	"runtime"
	"time"

	"github.com/cloudwego/hertz/pkg/common/hlog"
	"github.com/oekit/bootstrap"
	"github.com/oekit/bootstrap/healthz"
	ekithertz "github.com/oekit/hertz"
	"github.com/oekit/logx"
	oerr "github.com/oekit/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/helloworlde/miwifi-exporter/internal/collector"
	"github.com/helloworlde/miwifi-exporter/internal/config"
	"github.com/helloworlde/miwifi-exporter/internal/server"
	"github.com/helloworlde/miwifi-exporter/internal/shutdown"
)

// version 由构建时 -ldflags "-X main.version=..." 注入。
var version = "dev"

// buildDate 由构建时 -ldflags "-X main.buildDate=..." 注入。
var buildDate = "unknown"

func main() {
	if err := run(); err != nil {
		// 此时 logx 可能尚未初始化，双写一份到 stderr 保证原因不丢。
		fmt.Fprintf(os.Stderr, "miwifi-exporter 启动失败: %v\n", err)
		logx.Error("启动失败", logx.ErrKey, err.Error())
		os.Exit(1)
	}
}

func run() error {
	var (
		configFile   = flag.String("config", config.DefaultConfigFile, "配置文件路径（JSON）")
		metricsPath  = flag.String("web.telemetry-path", "", "暴露指标的路径，覆盖 METRICS_PATH")
		namespace    = flag.String("metric.namespace", "", "Prometheus 指标 namespace 前缀，覆盖 METRICS_NAMESPACE")
		collectMode  = flag.String("collect-mode", "", "采集模式 pull（scrape 时实时取数）或 poll（后台轮询缓存）")
		showVersion  = flag.Bool("version", false, "打印版本后退出")
		validateOnly = flag.Bool("validate-config", false, "只校验配置，不启动服务")
	)
	flag.Parse()

	if *showVersion {
		fmt.Printf("miwifi-exporter %s (%s, built %s)\n", version, runtime.Version(), buildDate)
		return nil
	}

	cfg, err := loadConfig(*configFile, config.Overrides{
		MetricsPath: *metricsPath,
		Namespace:   *namespace,
		CollectMode: *collectMode,
	})
	if err != nil {
		return err
	}
	if err := config.ValidateRouterHost(cfg.RouterHost); err != nil {
		return err
	}

	// 配错 LOG_LEVEL 不该换来一个「什么都不打」的进程，也没人需要为此崩溃。
	// 用 ParseLogLevelOr：认不出来就用 info，但把问题说出来。
	level := logx.ParseLogLevelOr(cfg.LogLevel, logx.LevelInfo)
	if _, err := logx.ParseLogLevel(cfg.LogLevel); err != nil {
		logx.Warn("LOG_LEVEL 无法识别，已回退到 info", "value", cfg.LogLevel, logx.ErrKey, err.Error())
	}
	logx.SetDefault(logx.NewStdLogger(server.ServiceName, level))
	// Hertz 框架自身的日志（连接异常、路由警告）接回 logx，否则会绕过日志门面
	// 直接打到 stderr，且不带 service 与结构化字段。
	//
	// 放在**进程启动**处而不是 server.New 里：hlog.SetLogger 写的是进程级全局，
	// 构造函数改全局状态 ⇒ 并发调用 New、或前一个 server 还在服务（它的 goroutine
	// 正在读那个全局 logger）就是数据竞争。CI 的 -race 在 2026-11-28 报出过：
	//   Write at ... by goroutine 250: hlog.SetSystemLogger() ← server.New()
	//
	// 这里必须传 slog/std 后端，绝不能传 hlog 背端的 Logger——那会形成
	// adapter → logx → hlog → adapter 的无限递归，直接把进程打到栈溢出。
	hlog.SetLogger(ekithertz.NewLogger(logx.NewStdLogger(server.ServiceName+"-http", level)))

	logger := logx.WithService(server.ServiceName)
	healthz.SetCheckTimeout(cfg.RouterTimeout)
	logger.Info("miwifi-exporter 启动中",
		"version", version, "go", runtime.Version(), "build_date", buildDate,
		"mode", cfg.CollectMode, "config", cfg)

	if *validateOnly {
		logger.Info("配置校验通过")
		return nil
	}

	return serve(cfg, logger, level)
}

// loadConfig 加载配置并应用命令行覆盖。flag 优先级最高。
//
// 路径归一化交给 config.Apply 统一处理——main 里自己再写一份斜杠剥离逻辑，
// 早晚会和 normalize() 走偏。
func loadConfig(path string, overrides config.Overrides) (*config.Config, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	if err := cfg.Apply(overrides); err != nil {
		return nil, oerr.Wrap(err, "命令行参数校验失败")
	}
	return cfg, nil
}

// serve 装配采集链路与 HTTP 服务，并交给 bootstrap 托管生命周期。
func serve(cfg *config.Config, logger logx.Logger, level logx.Level) error {
	specs, err := buildSpecs(cfg)
	if err != nil {
		return err
	}

	set, err := collector.NewSet(specs, collector.SetOptions{
		Namespace: cfg.Namespace,
		Version:   version,
		Logger:    logx.Delegating("collector"),
	})
	if err != nil {
		return oerr.Wrap(err, "初始化采集器失败")
	}
	// 端点集合差异按成因分级记录：固件能力差异属正常事实（不同型号的路由器
	// 固件能力本就不同，跨台比较时按 endpoint_supported 过滤即可），
	// 配置差异与故障差异才需要人处理。
	//
	// 这里只报启动那一刻已经成立的差异；「固件不提供」「连续失败停采」
	// 要等第一轮采集后才判定得出，由运行期巡检（Set.ReportSchemaChange）
	// 在差异出现时补报。
	set.ReportSchemaChange()
	for _, inst := range set.Instances() {
		logger.Info("路由器已接入",
			"host", inst.Spec.Host, "ip", inst.Spec.IP,
			"profile", inst.Client.Profile().Name(),
			"endpoints", inst.Client.Profile().DescribeEndpoints(),
			"mode", inst.Source.Mode())
	}

	registry := prometheus.NewRegistry()
	// 只注册业务指标：exporter 自身的 Go runtime / process 指标会引入
	// go_* / process_* 一大票与路由器无关的序列，污染小型 Prometheus 的存储。
	if err := set.Register(registry); err != nil {
		return oerr.Wrap(err, "注册指标失败")
	}

	h, err := server.New(server.Options{
		Config:           cfg,
		Registry:         registry,
		ReadyCheck:       set.Ready,
		ContextCollector: set,
		RouterStatus:     func() any { return set.Status() },
		Logger:           logx.Delegating("server"),
		LogLevel:         level,
	})
	if err != nil {
		return oerr.Wrap(err, "装配 HTTP 服务失败")
	}

	b, err := bootstrap.New(
		bootstrap.WithServiceName(server.ServiceName),
		bootstrap.WithShutdownTimeout(cfg.ShutdownTimeout),
	)
	if err != nil {
		return oerr.Wrap(err, "初始化 bootstrap 失败")
	}

	return b.Run(func(app *bootstrap.App) error {
		// 关停一开始就把探针打成不健康：/readyz 与 /healthz 立刻返 503，
		// 让上游（K8s Service / 反向代理 / 负载均衡）先把这个实例摘掉，
		// 再慢慢收尾——否则会出现「还在接流量但已经在关停」的窗口。
		//
		// 上游 bootstrap v0.7.x 的 healthz.MarkClosed 就是为这个场景准备的。
		//
		// **注册顺序很关键**：lifecycle 的 closer 按注册顺序关闭，
		// 先注册的先关。这个必须排在 HTTP server 之前——反过来注册的话，
		// server 已经停了，探针也就没人问了。
		app.AddResource("healthz-closed", shutdown.MarkHealthzClosed)
		app.AddResource("routers", set.Close)
		set.StartBackground(app)

		ekithertz.RunServer(app, "http", h)
		app.Ready()

		logger.Info("miwifi-exporter 已启动",
			"routers", cfg.RouterStrings(),
			"metrics", fmt.Sprintf("http://localhost:%d%s", cfg.Port, cfg.MetricsPath))

		// 硬规则：userFn 返回即服务结束，长驻服务必须阻塞在这里。
		<-app.Context().Done()
		logger.Info("miwifi-exporter 收到关停信号")
		return nil
	})
}

// buildSpecs 把配置翻译成采集层的实例规格。
func buildSpecs(cfg *config.Config) ([]collector.RouterSpec, error) {
	globalTimeouts, err := cfg.ParsedEndpointTimeouts()
	if err != nil {
		return nil, err
	}

	specs := make([]collector.RouterSpec, 0, len(cfg.Routers))
	for _, r := range cfg.Routers {
		perRouterTimeouts, err := r.ParsedEndpointTimeouts()
		if err != nil {
			return nil, err
		}
		// 按台覆盖与全局覆盖合并，按台优先。
		merged := make(map[string]time.Duration, len(globalTimeouts)+len(perRouterTimeouts))
		for k, v := range globalTimeouts {
			merged[k] = v
		}
		for k, v := range perRouterTimeouts {
			merged[k] = v
		}

		mode := r.EffectiveCollectMode(cfg.CollectMode)
		interval := r.EffectiveInterval(cfg.CollectInterval)
		if mode == collector.ModePoll && interval <= 0 {
			interval = cfg.CollectInterval
		}

		specs = append(specs, collector.RouterSpec{
			Host:             r.Host,
			IP:               r.IP,
			BaseURL:          r.BaseURL(),
			Password:         r.Password,
			Profile:          r.EffectiveProfile(cfg.RouterProfile),
			Timeout:          r.EffectiveTimeout(cfg.RouterTimeout),
			ScrapeTimeout:    cfg.ScrapeTimeout,
			Mode:             mode,
			Interval:         interval,
			ExcludeEndpoints: r.ExcludeEndpoints,
			EndpointTimeouts: merged,
			TimeoutThreshold: cfg.EndpointTimeoutThreshold,
		})
	}
	return specs, nil
}
