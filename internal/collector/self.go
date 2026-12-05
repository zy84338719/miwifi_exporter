package collector

import (
	"runtime"
	"sync/atomic"
	"time"

	"github.com/oekit/logx"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/helloworlde/miwifi-exporter/internal/profile"
	"github.com/helloworlde/miwifi-exporter/internal/router"
)

// selfMetrics 是 exporter 自身的可观测指标。
//
// 这一族是本次重构新增的：旧版只有「路由器数据」，exporter 自身是否健康、
// 哪些端点在拖后腿、拿到的数据有多旧，完全看不出来。路由器一旦掉线，
// 最需要知道的就是这组数字。
//
// 命名统一为 <ns>_exporter_*，与路由器指标同 namespace、前缀区分，互不重名。
type selfMetrics struct {
	logger logx.Logger

	scrapeDuration    *prometheus.GaugeVec
	scrapeTotal       *prometheus.CounterVec
	endpointUp        *prometheus.GaugeVec
	endpointStale     *prometheus.GaugeVec
	endpointErrors    *prometheus.CounterVec
	endpointDur       *prometheus.GaugeVec
	endpointSupported *prometheus.GaugeVec
	endpointDisabled  *prometheus.GaugeVec
	snapshotAge       *prometheus.GaugeVec
	routerUp          *prometheus.GaugeVec
	// breakerState 是熔断器当前状态；breakerTransitions 是状态迁移计数。
	//
	// 为什么值得单独一族：「路由器采不到数据」有两种完全不同的形态——
	// 熔断前是「请求发出去了但失败」（网络/路由器的问题），
	// 熔断后是「本地直接拒绝、压根没发请求」（重试无意义）。
	// 不把它们分开，只能在 /routers 里读到一句 "circuit breaker is open"。
	breakerState       *prometheus.GaugeVec
	breakerTransitions *prometheus.CounterVec
	// loginOK 是最近一次登录尝试是否成功；loginDuration 是它的耗时；
	// loginFailures 是累计登录失败次数。
	//
	// 为什么值得单独一族：「采不到数据」的原因分两层——**登录阶段就挂了**
	// 还是**登录成功、只是端点坏了**。不把它们分开，指标上只能看到
	// router_up=0 与 breaker=open，真因只能翻日志（2026-12-06 排查影棚
	// RP04 时就是这么花的半小时）。
	loginOK       *prometheus.GaugeVec
	loginDuration *prometheus.GaugeVec
	loginFailures *prometheus.CounterVec
	// loginStateFn 是登录状态的读取入口（见 selfMetricOptions.LoginState）。
	loginStateFn func() router.LoginState
	// lastLoginFailures 记住上一次观察到的累计失败数。
	//
	// 客户端给的是「累计值」，而 counter 只能 Add 不能 Set，
	// 所以这里存上次值、只把增量加上去。
	lastLoginFailures int64
	// breakerStateFn 是熔断状态的读取入口（见 selfMetricOptions.BreakerState）。
	breakerStateFn   func() string
	lastSuccessAgeFn func() time.Duration
	// lastBreakerState 记住上一次观察到的熔断状态，用来识别状态迁移。
	//
	// 初值 -1 表示「还没观察过」——首次采集不计入迁移次数，
	// 否则每次重启都会凭空多出一次「unknown→closed」的假迁移。
	lastBreakerState atomic.Int32

	// scrapeShared 统计「本次 scrape 复用了并发中的另一轮采集」的次数。
	//
	// Prometheus 并不保证同一 target 不会被并发拉取，而每轮真采集都会打
	// 十个路由器接口——对家用路由器是实打实的负担。折叠到底生效没有，
	// 此前只能靠耗时猜（上游 concurrency#18 补的 DoShared 给了确定信号）。
	scrapeShared *prometheus.CounterVec
	// endpointStaleAge 是「当前导出的这个端点的值有多旧」（秒）。
	// 刚采到是 0；沿用陈旧值时是上次成功取数距今的时间。
	//
	// 为什么必须有它：poll 模式下每轮都新建快照，snapshot_age_seconds
	// 一直显示「几秒前更新」——**看起来很新鲜**，而真实数据可能已经
	// 陈旧十几个小时（真机实测：路由器 httpd 卡死 12 小时，
	// snapshot_age 始终 < 30s，看不出数据早就没更新了）。
	endpointStaleAge *prometheus.GaugeVec
	// lastSuccessAge 是这台路由器最后一次成功采集距今多久（秒）。
	//
	// 与 endpointStaleAge 的区别：后者是逐端点的（某个接口坏了但别的还好），
	// 这个是整台维度的（「这台路由器最后正常是什么时候」）——告警里更想知道的
	// 通常是后者。0 表示从未成功采集过。
	lastSuccessAge *prometheus.GaugeVec
	// prof 用于在 Collect 时现算 endpoint_supported。
	//
	// 为什么不放在 Observe 里更新：Observe 是被**另一个** Collector
	// （Collector.Collect）调用的，注册表不保证两者的收集顺序，
	// 那样算出来的 gauge 会稳定滞后一拍——第一次抓取拿到的是初始值。
	prof *profile.Instance
	// host 是 host 标签值。多路由器时没有它就分不清是哪一台的问题。
	host string
	// mode 是采集模式（pull / poll），仅供异常路径记录用。
	mode string
}

// selfMetricOptions 是 selfMetrics 的构造参数。
type selfMetricOptions struct {
	Namespace string
	Mode      string
	Version   string
	Prof      *profile.Instance
	Host      string
	Logger    logx.Logger
	// BreakerState 返回底层熔断器当前状态（"closed"/"open"/"half-open"）。
	//
	// 刻意做成「由 selfMetrics 自己去拉」而不是「由 Collector.Collect 推过来」：
	// prometheus.Registry 用 map 存 collector，Gather 时的收集顺序**不确定**，
	// 推法会让指标随机滞后一拍（同一个坑 endpoint_supported 已经踩过）。
	// 自己拉就没有顺序问题。
	BreakerState func() string
	// LastSuccessAge 返回最近一次成功采集距今多久（0 = 从未成功过）。
	//
	// 与 BreakerState 同样做成「由 selfMetrics 自己去拉」——
	// 跨 collector 推值会因 prometheus.Registry 的收集顺序不确定而滞后一拍。
	LastSuccessAge func() time.Duration
	// LoginState 返回最近一次登录尝试的结果（见 router.LoginState）。
	//
	// 与 BreakerState 同样做成「由 selfMetrics 自己去拉」——跨 collector 推值
	// 会因 prometheus.Registry 的收集顺序不确定而滞后一拍。
	LoginState func() router.LoginState
}

// buildInfo 是 exporter 的构建信息。
//
// 它是**进程级事实**（Go 版本、构建版本），与采几台路由器无关，因此
// 放在顶层 collector 而不是每台的 selfMetrics 里——否则多机时每台各出
// 一份，报 `collected metric ... was collected before with the same name
// and label values`。standalone Collector 与 Set 各持有一份，
// 但同一个 registry 里只会注册其中一个。
type buildInfo struct {
	vec *prometheus.GaugeVec
}

func newBuildInfo(ns, version string) *buildInfo {
	v := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: ns, Subsystem: "exporter", Name: "build_info",
		Help: "exporter 构建信息，恒为 1",
	}, []string{"version", "go_version"})
	v.WithLabelValues(version, runtime.Version()).Set(1)
	return &buildInfo{vec: v}
}

func (b *buildInfo) Describe(ch chan<- *prometheus.Desc) { b.vec.Describe(ch) }

func (b *buildInfo) Collect(ch chan<- prometheus.Metric) { b.vec.Collect(ch) }

func newSelfMetrics(opts selfMetricOptions) *selfMetrics {
	ns := opts.Namespace

	logger := opts.Logger
	if logger == nil {
		logger = logx.Delegating("collector")
	}

	// 注意用 Subsystem="exporter" 而不是把 "exporter_" 拼进 Namespace：
	// prometheus.BuildFQName 用 "_" 连接非空的 namespace/subsystem/name，
	// 写成 Namespace:"miwifi_exporter_" 会得到 miwifi_exporter__router_up
	// 这种双下划线名字。
	const exporter = "exporter"

	m := &selfMetrics{
		logger: logger,
		scrapeDuration: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: ns, Subsystem: exporter, Name: "scrape_duration_seconds",
			Help: "最近一次采集耗时（秒）",
		}, []string{"host", "mode"}),
		scrapeTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: ns, Subsystem: exporter, Name: "scrape_total",
			Help: "采集触发次数，按结果分类",
		}, []string{"host", "mode", "result"}),
		endpointUp: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: ns, Subsystem: exporter, Name: "endpoint_up",
			Help: "端点最近一次采集是否成功（1=成功，0=失败）",
		}, []string{"host", "endpoint"}),
		endpointStale: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: ns, Subsystem: exporter, Name: "endpoint_stale",
			Help: "端点当前导出值是否为上一次成功留下的陈旧值（1/0）",
		}, []string{"host", "endpoint"}),
		endpointErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: ns, Subsystem: exporter, Name: "endpoint_errors_total",
			Help: "端点采集失败累计次数",
		}, []string{"host", "endpoint"}),
		endpointDur: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: ns, Subsystem: exporter, Name: "endpoint_duration_seconds",
			Help: "端点最近一次采集耗时（秒）",
		}, []string{"host", "endpoint"}),
		endpointSupported: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: ns, Subsystem: exporter, Name: "endpoint_supported",
			Help: "当前固件 profile 是否认为本机提供该端点（1=提供，0=已跳过）",
		}, []string{"host", "endpoint"}),
		endpointDisabled: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: ns, Subsystem: exporter, Name: "endpoint_disabled",
			Help: "端点是否已被停止采集（1=已停采，0=仍在采集）；reason 标签说明停采原因：not_supported=固件不提供、repeated_failure=连续失败、config=配置排除，空=未停采",
		}, []string{"host", "endpoint", "reason"}),
		snapshotAge: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: ns, Subsystem: exporter, Name: "snapshot_age_seconds",
			Help: "当前快照的年龄（秒）——poll 模式下即采集新鲜度",
		}, []string{"host"}),
		routerUp: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: ns, Subsystem: exporter, Name: "router_up",
			Help: "该路由器最近一次采集是否可达（1/0）",
		}, []string{"host"}),
		breakerState: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: ns, Subsystem: exporter, Name: "breaker_state",
			Help: "该路由器的熔断器状态（0=closed 正常放行，1=open 熔断中请求被本地拒绝，2=half-open 半开探测中）",
		}, []string{"host"}),
		breakerTransitions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: ns, Subsystem: exporter, Name: "breaker_transitions_total",
			Help: "熔断器状态迁移累计次数，按迁移两端（from/to）分类",
		}, []string{"host", "from", "to"}),
		scrapeShared: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: ns, Subsystem: exporter, Name: "scrape_shared_total",
			Help: "复用并发中采集结果的 scrape 次数（未真的去问路由器）",
		}, []string{"host", "mode"}),
		endpointStaleAge: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: ns, Subsystem: exporter, Name: "endpoint_stale_age_seconds",
			Help: "当前导出的该端点的值有多旧（秒）——刚采到为 0，沿用陈旧值时是上次成功取数距今的时间",
		}, []string{"host", "endpoint"}),
		lastSuccessAge: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: ns, Subsystem: exporter, Name: "last_success_age_seconds",
			Help: "该路由器最后一次成功采集距今多久（秒）——0 表示从未成功采集过",
		}, []string{"host"}),
		loginOK: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: ns, Subsystem: exporter, Name: "login_ok",
			Help: "最近一次登录尝试是否成功（1=成功，0=失败）——0 说明卡在登录阶段（登录页取不到/口令被拒），不是端点的问题",
		}, []string{"host"}),
		loginDuration: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: ns, Subsystem: exporter, Name: "login_duration_seconds",
			Help: "最近一次登录尝试的耗时（秒）——比平时慢一个数量级通常是设备开始卡住的早期信号",
		}, []string{"host"}),
		loginFailures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: ns, Subsystem: exporter, Name: "login_failures_total",
			Help: "登录失败累计次数",
		}, []string{"host"}),
		prof:             opts.Prof,
		host:             opts.Host,
		mode:             opts.Mode,
		breakerStateFn:   opts.BreakerState,
		lastSuccessAgeFn: opts.LastSuccessAge,
		loginStateFn:     opts.LoginState,
	}
	m.lastBreakerState.Store(breakerStateUnknown)

	h := opts.Host
	// 让这些指标在第一次采集之前就存在于 /metrics 里。
	m.scrapeDuration.WithLabelValues(h, opts.Mode)
	for _, r := range []string{"success", "partial", "failure"} {
		m.scrapeTotal.WithLabelValues(h, opts.Mode, r)
	}
	for _, name := range profile.AllEndpoints {
		m.endpointUp.WithLabelValues(h, name).Set(0)
		m.endpointStale.WithLabelValues(h, name).Set(0)
		m.endpointErrors.WithLabelValues(h, name)
		m.endpointDur.WithLabelValues(h, name)
		m.endpointSupported.WithLabelValues(h, name).Set(1)
		m.endpointDisabled.WithLabelValues(h, name, "").Set(0)
	}
	if opts.Prof != nil {
		for name, reason := range opts.Prof.DisabledReasons() {
			m.endpointDisabled.WithLabelValues(h, name, reason).Set(1)
		}
	}
	m.snapshotAge.WithLabelValues(h).Set(0)
	m.routerUp.WithLabelValues(h).Set(0)
	m.breakerState.WithLabelValues(h).Set(float64(breakerClosed))
	m.scrapeShared.WithLabelValues(h, opts.Mode)
	m.lastSuccessAge.WithLabelValues(h).Set(0)
	for _, name := range profile.AllEndpoints {
		m.endpointStaleAge.WithLabelValues(h, name).Set(0)
	}

	return m
}

// Collect 供 prometheus.Collector 接口使用。
// MarkUnreachable 把该路由器标成「采集异常中止」。
//
// 与「采到了但全是 0」区分开：后者会被误读成「各项指标真的都是 0」。
func (m *selfMetrics) MarkUnreachable() {
	m.routerUp.WithLabelValues(m.host).Set(0)
	m.scrapeTotal.WithLabelValues(m.host, m.mode, "failure").Inc()
}

// MarkNotReady 把该路由器标成「还没采到」。
//
// 与 MarkUnreachable 的区别：那个是「采了但异常中止」——真失败，
// 要计入 scrape_total{result="failure"}；这个是 poll 模式首轮后台采集
// 还没跑完，**压根没采过**，什么都不知道。
//
// 把后者记成 failure 会让 MiwifiCollectRepeatedFailure 在**每次 exporter
// 重启**的启动窗口里误报——那台路由器可能完全健康，只是后台采集还没跑完。
//
// 只动 router_up：「没采到数据」这件事由它表达，而「还没准备好」由
// /readyz 表达（503）。
func (m *selfMetrics) MarkNotReady() {
	m.routerUp.WithLabelValues(m.host).Set(0)
}

func (m *selfMetrics) Describe(ch chan<- *prometheus.Desc) {
	m.scrapeDuration.Describe(ch)
	m.scrapeTotal.Describe(ch)
	m.endpointUp.Describe(ch)
	m.endpointStale.Describe(ch)
	m.endpointErrors.Describe(ch)
	m.endpointDur.Describe(ch)
	m.endpointSupported.Describe(ch)
	m.endpointDisabled.Describe(ch)
	m.snapshotAge.Describe(ch)
	m.routerUp.Describe(ch)
	m.breakerState.Describe(ch)
	m.breakerTransitions.Describe(ch)
	m.scrapeShared.Describe(ch)
	m.endpointStaleAge.Describe(ch)
	m.lastSuccessAge.Describe(ch)
	m.loginOK.Describe(ch)
	m.loginDuration.Describe(ch)
	m.loginFailures.Describe(ch)
}

// Collect 供 prometheus.Collector 接口使用。
func (m *selfMetrics) Collect(ch chan<- prometheus.Metric) {
	// 熔断状态在这里现读现算：它与其它 gauge 同属一次 Gather，
	// 不会出现「这个指标是上一轮的、那个指标是这一轮的」的错位。
	m.observeBreaker()
	m.observeLastSuccessAge()
	// 登录状态同样来自 client 而不是快照，所以也在这里现读现算——
	// 放在 Observe（另一个 collector）里会受收集顺序影响：
	// 若 selfMetrics 先于 Collector 被收集，写出去的是上一轮的值。
	m.observeLogin()

	// 在自己的 Collect 里刷新，保证本次抓取看到的就是当前 profile 状态。
	// 先整体重置：reason 是标签值，停采原因变了之后旧标签组合必须消失，
	// 否则同一个端点会同时挂着两个 reason=1 的序列。
	m.endpointDisabled.Reset()
	if m.prof != nil {
		disabledReasons := m.prof.DisabledReasons()
		for _, name := range profile.AllEndpoints {
			supported := 1.0
			if !m.prof.Enabled(name) {
				supported = 0
			}
			m.endpointSupported.WithLabelValues(m.host, name).Set(supported)
			// endpoint_disabled 把「已经停采」单独标出来。
			//
			// 为什么需要它：endpoint_supported=0 只说明「没在采」，
			// 而「没在采」有两种完全不同的原因——
			//
			//   - profile 压根不支持（这台的固件就没有这个接口，正常）
			//   - 跑着跑着被停掉了（404 判定 / 连续失败 / 配置排除）
			//
			// 第二种是**运行时状态**：它会变（固件升级、配置调整），
			// 而 endpoint_errors_total 对已停采的端点永远是 0
			//（端点不在采集轮次里，失败计数根本没机会递增）。
			// 于是「某个端点已经坏了」这件事在 Prometheus 里无迹可寻。
			// 有了 endpoint_disabled，三种状态就能分开看：
			//
			//   supported=1                    → 正常在采
			//   supported=0 disabled=0         → profile 不支持（固件没有，正常）
			//   supported=0 disabled=1         → 曾支持但已停采（需要关注）
			reason := disabledReasons[name]
			d := 0.0
			if reason != "" {
				d = 1
			}
			m.endpointDisabled.WithLabelValues(m.host, name, reason).Set(d)
		}
	}

	m.scrapeDuration.Collect(ch)
	m.scrapeTotal.Collect(ch)
	m.endpointUp.Collect(ch)
	m.endpointStale.Collect(ch)
	m.endpointErrors.Collect(ch)
	m.endpointDur.Collect(ch)
	m.endpointSupported.Collect(ch)
	m.endpointDisabled.Collect(ch)
	m.snapshotAge.Collect(ch)
	m.routerUp.Collect(ch)
	m.breakerState.Collect(ch)
	m.breakerTransitions.Collect(ch)
	m.scrapeShared.Collect(ch)
	m.endpointStaleAge.Collect(ch)
	m.lastSuccessAge.Collect(ch)
	m.loginOK.Collect(ch)
	m.loginDuration.Collect(ch)
	m.loginFailures.Collect(ch)
}

// observeLastSuccessAge 写「这台路由器最后一次成功采集距今多久」。
//
// 这是告警里最该有的一句话：「它最后一次正常是什么时候」。
// 之前只有 snapshot_age_seconds，而它量的是快照对象的年龄——
// poll 模式下每轮都新建快照，它永远很小，看不出数据已经陈旧多久。
func (m *selfMetrics) observeLastSuccessAge() {
	if m.lastSuccessAgeFn == nil {
		return
	}
	m.lastSuccessAge.WithLabelValues(m.host).Set(m.lastSuccessAgeFn().Seconds())
}

// observeBreaker 把熔断器当前状态写进指标，并识别状态迁移。
//
// 迁移的识别是「上一轮观察到的状态」与「这一轮」的比较：状态变了就记一次
// from→to。这是轮询式判定，会漏掉一个采集周期内完成的 open→half-open→closed
// 快速往返——但那种情况本来就是「熔断没真正生效」，漏记反而更接近真相。
// 精确到时刻的迁移时刻由 router 层的熔断事件回调打进日志，两处互补。
func (m *selfMetrics) observeBreaker() {
	if m.breakerStateFn == nil {
		return
	}
	state := m.breakerStateFn()
	code := breakerStateCode(state)
	if code == breakerStateUnknown {
		return
	}
	prev := int(m.lastBreakerState.Swap(int32(code)))
	m.breakerState.WithLabelValues(m.host).Set(float64(code))
	if prev != breakerStateUnknown && prev != code {
		m.breakerTransitions.WithLabelValues(m.host, breakerStateName(prev), state).Inc()
	}
}

// ObserveScrapeShared 记一次「复用了并发中的采集结果」。
func (m *selfMetrics) ObserveScrapeShared(host, mode string) {
	m.scrapeShared.WithLabelValues(host, mode).Inc()
}

// observeLogin 把登录状态写进自监控指标。
//
// 「采不到数据」的排查第一步就是分清：卡在登录，还是登录过了但端点坏了。
// 这条指标把这个判断从「翻容器日志 + 手工 curl」变成「看一眼图」。
func (m *selfMetrics) observeLogin() {
	if m.loginStateFn == nil {
		return
	}
	st := m.loginStateFn()
	if !st.Attempted {
		// 还没登录过：不产出指标。把「还没试」说成「试了并失败」，
		// 会凭空造出一个假的故障。
		return
	}
	ok := 0.0
	if st.OK {
		ok = 1
	}
	m.loginOK.WithLabelValues(m.host).Set(ok)
	m.loginDuration.WithLabelValues(m.host).Set(st.Duration.Seconds())
	if delta := st.Failures - m.lastLoginFailures; delta > 0 {
		m.loginFailures.WithLabelValues(m.host).Add(float64(delta))
		m.lastLoginFailures = st.Failures
	}
}

// Observe 把一轮采集的结果写进自监控指标。
func (m *selfMetrics) Observe(mode string, elapsed time.Duration, snap *router.Snapshot) {
	h := m.host
	m.scrapeDuration.WithLabelValues(h, mode).Set(elapsed.Seconds())

	// snap == nil 是 poll 模式首轮还没采完：「还没采到」，不是「采集失败」。
	//
	// 两者必须分开：把「还没采到」记成 failure，会让
	// MiwifiCollectRepeatedFailure（整轮采集失败）在**每次 exporter 重启**的
	// 启动窗口里误报——那台路由器可能完全健康，只是后台采集还没跑完。
	//
	// 「还没采到」由两件事表达：/readyz 返 503（K8s 不会把流量给它），
	// 以及 router_up=0（没采到数据）。都不需要靠 scrape 路径去够网络。
	if snap == nil {
		m.routerUp.WithLabelValues(h).Set(0)
		return
	}
	if len(snap.Endpoint) == 0 {
		m.scrapeTotal.WithLabelValues(h, mode, "failure").Inc()
		m.routerUp.WithLabelValues(h).Set(0)
		return
	}

	// router_up 的语义是「这台路由器我们采到数据了吗」，而不是
	// 「每一个端点都成功了吗」。
	//
	// 最初写成后者，真机上立刻暴露问题：一台 R3P 老机器不支持
	// pppoe_status，于是 7 个端点里 1 个失败就把整台判成不可达，
	// router_up 恒为 0、告警一直误报——而这台其实数据正常。
	// 端点级健康本来就有 endpoint_up{endpoint} 表达，不必再叠一层。
	anyOK := false
	for name, st := range snap.Endpoint {
		up, stale := 0.0, 0.0
		if st.OK {
			up = 1
			anyOK = true
		} else {
			m.endpointErrors.WithLabelValues(h, name).Inc()
		}
		if st.Stale {
			stale = 1
		}
		m.endpointUp.WithLabelValues(h, name).Set(up)
		m.endpointStale.WithLabelValues(h, name).Set(stale)
		m.endpointDur.WithLabelValues(h, name).Set(st.Elapsed.Seconds())
		// 「当前导出的值有多旧」：刚采到是 0，沿用陈旧值时是上次成功的距今时长。
		//
		// 这一条与 endpoint_stale 互补：stale 回答「是不是旧值」，
		// 这里回答「旧了多久」。只有前者的话，陈旧 5 秒和陈旧 12 小时
		// 长得一模一样。
		m.endpointStaleAge.WithLabelValues(h, name).Set(st.StaleAge.Seconds())
	}

	// scrape_total 的 success/partial 仍按「是否所有端点都成功」分档——
	// 它是给排障看的细节粒度，不用于告警，因此保留严格语义。
	result := "success"
	if len(snap.Endpoint) > 0 {
		allOK := true
		for _, st := range snap.Endpoint {
			if !st.OK {
				allOK = false
				break
			}
		}
		if !allOK {
			result = "partial"
		}
	}
	m.scrapeTotal.WithLabelValues(h, mode, result).Inc()

	// 告警口径：采到任意端点即视为可达。
	m.routerUp.WithLabelValues(h).Set(boolToFloat(anyOK))

	if !snap.CollectedAt.IsZero() {
		m.snapshotAge.WithLabelValues(h).Set(time.Since(snap.CollectedAt).Seconds())
	}
}
