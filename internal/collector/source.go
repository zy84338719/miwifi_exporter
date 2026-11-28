package collector

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/oekit/concurrency/singleflight"
	"github.com/oekit/logx"
	oerr "github.com/oekit/pkg/errors"

	"github.com/helloworlde/miwifi-exporter/internal/router"
)

// PullSource 在每次 scrape 时同步向路由器取值。
//
// 这是默认模式，语义与旧版完全一致：指标值永远是抓取那一刻的真实值。
// 解决的不是「准不准」而是「慢不慢」——十个端点并发、每次调用都有超时、
// 并发 scrape 会被 singleflight 折叠成一次真实采集。
type PullSource struct {
	client  *router.Client
	timeout time.Duration
	logger  logx.Logger

	flight singleflight.Flight[*router.Snapshot]
	// last 保留最近一份快照。scrape 超时时宁可导出旧值，也不要让 /metrics 空掉。
	last atomic.Pointer[router.Snapshot]
}

// PullSourceOptions 是 PullSource 的构造参数。
type PullSourceOptions struct {
	Client  *router.Client
	Timeout time.Duration
	Logger  logx.Logger
}

// NewPullSource 构造 PullSource。
func NewPullSource(opts PullSourceOptions) *PullSource {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	logger := opts.Logger
	if logger == nil {
		logger = logx.Delegating("collector")
	}
	return &PullSource{client: opts.Client, timeout: timeout, logger: logger}
}

// Mode 实现 Source。
func (p *PullSource) Mode() string { return "pull" }

// BreakerState 实现 Source。
func (p *PullSource) BreakerState() string { return p.client.BreakerState() }

// LastSuccessAge 实现 Source。
func (p *PullSource) LastSuccessAge() time.Duration { return p.client.LastSuccessAge() }

// StaleAges 实现 Source。
func (p *PullSource) StaleAges() map[string]float64 {
	return staleAgesOf(p.last.Load())
}

// Collect 实现 Source。
//
// 超时兜底的取舍：ctx 超时意味着这次采集没跑完。此时返回上一次成功的快照并
// 打一条 warn，而不是返回空——Prometheus 抓取会立刻重试，把空结果写进时序库
// 只会在图上留下一段空洞。
func (p *PullSource) Collect(ctx context.Context) *router.Snapshot {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	snap, err := p.flight.Do(ctx, "pull", func(cctx context.Context) (*router.Snapshot, error) {
		return p.client.FetchAll(cctx), nil
	})
	if err != nil {
		p.logger.CtxError(ctx, "采集超时或被取消", "timeout", p.timeout, logx.ErrKey, err.Error())
		if prev := p.last.Load(); prev != nil {
			return prev
		}
		return emptySnapshot()
	}
	if snap != nil {
		p.last.Store(snap)
	}
	return snap
}

// PollSource 由后台 goroutine 周期采集，scrape 只读内存快照。
//
// 路由器掉线或变慢时，/metrics 依然秒回——代价是指标的新鲜度取决于
// COLLECT_INTERVAL 而不是抓取时刻。适合把 exporter 放在 K8s 集群里、
// 而路由器是家用宽带上的不稳定环节的场景。
type PollSource struct {
	interval time.Duration
	client   *router.Client
	logger   logx.Logger

	current atomic.Pointer[router.Snapshot]
	// ready 在首轮采集完成后置位，/readyz 据此判断。
	ready atomic.Bool
}

// PollSourceOptions 是 PollSource 的构造参数。
type PollSourceOptions struct {
	Client   *router.Client
	Interval time.Duration
	Logger   logx.Logger
}

// NewPollSource 构造 PollSource。
func NewPollSource(opts PollSourceOptions) (*PollSource, error) {
	if opts.Client == nil {
		return nil, oerr.NewBadRequestError("poll 模式需要提供路由器客户端")
	}
	if opts.Interval <= 0 {
		return nil, oerr.NewBadRequestError("poll 模式的采集间隔必须大于 0")
	}
	logger := opts.Logger
	if logger == nil {
		logger = logx.Delegating("collector")
	}
	return &PollSource{interval: opts.Interval, client: opts.Client, logger: logger}, nil
}

// Mode 实现 Source。
func (p *PollSource) Mode() string { return "poll" }

// BreakerState 实现 Source。
func (p *PollSource) BreakerState() string { return p.client.BreakerState() }

// LastSuccessAge 实现 Source。
func (p *PollSource) LastSuccessAge() time.Duration { return p.client.LastSuccessAge() }

// StaleAges 实现 Source。
func (p *PollSource) StaleAges() map[string]float64 {
	return staleAgesOf(p.current.Load())
}

// startupScrapeBudget 是 poll 模式「首轮还没跑完时」的兜底采集预算。
//
// 为什么要有预算：兜底采集的本质是「别让 /metrics 空着」，不是「无视超时」。
// 真机实测（影棚 RP04 的 httpd 卡死）：没有预算时，一次 scrape 会一直挂着
// 直到采集自己放弃（45s+），而 Prometheus 的 scrape_timeout 只有 10s——
// 超时即判定 target down ⇒ up{job="miwifi-exporter"} 变成 0 ⇒
// MiwifiExporterDown 这条「采集机挂了」的告警**误报**。
//
// 3s 的取法：够一台健康路由器在局域网内完成登录 + 几个端点；
// 又远小于 scrape_timeout（默认 10s），留足余量。
// 真到采集不完时返回的是**部分快照**，照样比空着强。
const startupScrapeBudget = 3 * time.Second

// Collect 实现 Source：优先只读快照；首轮未完成时才同步采一次（有预算）。
func (p *PollSource) Collect(ctx context.Context) *router.Snapshot {
	if snap := p.current.Load(); snap != nil {
		return snap
	}
	// 首轮还没跑完时 scrape：同步采一次，避免 /readyz 之前的窗口里
	// /metrics 完全是空的。这条路径只会在启动初期命中。
	//
	// **必须把 ctx 传下去并给预算**（过去写的是 context.Background()）：
	// ctx 带着客户端断开信号，预算保证这次 scrape 不会拖垮 Prometheus。
	budget := startupScrapeBudget
	if dl, ok := ctx.Deadline(); ok {
		if remain := time.Until(dl); remain < budget {
			budget = remain
		}
	}
	if budget <= 0 {
		return emptySnapshot()
	}
	cctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	return p.client.FetchAll(cctx)
}

// Ready 报告是否已经完成过至少一轮采集。
func (p *PollSource) Ready() bool { return p.ready.Load() }

// Run 是后台采集循环，由 bootstrap 的 GoBackground 托管，ctx 取消即退出。
func (p *PollSource) Run(ctx context.Context) {
	p.logger.Info("启动后台采集", "interval", p.interval)

	// 先立刻采一轮再进入 ticker 循环，否则启动后的第一个间隔内全是空快照。
	p.pollOnce(ctx)

	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			p.logger.Info("后台采集退出")
			return
		case <-ticker.C:
			p.pollOnce(ctx)
		}
	}
}

// pollOnce 执行一轮采集并落盘快照。
//
// 这里刻意不打印成败日志：Client 已经在 FetchAll 末尾汇总过一轮结果，
// 而且信息更全（逐端点错误 + 耗时）。两处都打的话，路由器宕机时每轮
// 会出现两条内容重复的 WARN。
//
// 「后台循环还活着吗」这个问题由 miwifi_exporter_snapshot_age_seconds 回答，
// 比翻日志可靠得多。
func (p *PollSource) pollOnce(ctx context.Context) {
	snap := p.client.FetchAll(ctx)
	p.current.Store(snap)
	p.ready.Store(true)
}

// staleAgesOf 从快照里挑出「正在沿用陈旧值」的端点及其陈旧时长。
//
// 只看快照而不是客户端的内部留档：被 profile 停采的端点不在快照里，
// 因此不会被算成「陈旧」——停采是「不再问它」，不是「它的值旧了」。
func staleAgesOf(snap *router.Snapshot) map[string]float64 {
	if snap == nil {
		return nil
	}
	var out map[string]float64
	for name, st := range snap.Endpoint {
		if !st.Stale {
			continue
		}
		if out == nil {
			out = make(map[string]float64)
		}
		out[name] = st.StaleAge.Seconds()
	}
	return out
}

// emptySnapshot 是一份全零快照，用于「从未成功采集过」的场景。
//
// 导出全零而不是什么都不导出：Prometheus 的 staleness 判定基于「序列消失」，
// 空响应会被当作 target down，而全零值配合 exporter_router_up=0 语义更清楚。
func emptySnapshot() *router.Snapshot {
	return &router.Snapshot{CollectedAt: time.Now()}
}
