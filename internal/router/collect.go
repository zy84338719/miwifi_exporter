package router

import (
	"bytes"
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oekit/concurrency/async"
	"github.com/oekit/concurrency/breaker"
	"github.com/oekit/logx"
	oerr "github.com/oekit/pkg/errors"

	"github.com/helloworlde/miwifi-exporter/internal/profile"
)

// EndpointState 描述单个端点在某一轮采集中的结果。
type EndpointState struct {
	// OK 表示本轮取数成功。
	OK bool
	// Stale 表示本轮取数失败，指标里暴露的是上一次成功的值。
	Stale bool
	// StaleAge 是「当前导出的这个值」有多旧——上次成功取数距今多久。
	//
	// 为什么需要它：poll 模式下每轮都会新建一份快照（CollectedAt 是现在），
	// 值却是沿用来的。于是 miwifi_exporter_snapshot_age_seconds 一直显示
	// 「几秒前更新」，**看起来很新鲜**，而真实数据可能已经陈旧了十几个小时
	// （真机实测：路由器 httpd 卡死 12 小时，snapshot_age 始终 < 30s）。
	// 只有把「值本身有多旧」单独暴露出来，「数据很旧」这件事才看得见。
	//
	// 本轮成功时为 0。
	StaleAge time.Duration
	// Elapsed 是本轮该端点的耗时。
	Elapsed time.Duration
	// Err 是本轮的失败原因，成功时为 nil。
	Err error
}

// Snapshot 是某一轮采集的完整结果。
//
// 取值失败但存在历史成功值时，字段里放的是上一次成功的值，并由 Endpoint
// 标记为 Stale。这样做的取舍是明确的：Prometheus 里宁可要一个「旧但连续」
// 的时间序列（rate() 不至于断档），也不要一片空洞；同时陈旧与否由
// miwifi_exporter_endpoint_stale 显式暴露，不靠猜。
type Snapshot struct {
	Status        Status
	DeviceList    DeviceList
	NewStatus     NewStatus
	DeviceListV2  DeviceListV2
	WanInfo       Info
	WifiDetailAll WifiDetailAll
	PppoeStatus   PppoeStatus
	LanInfo       LanInfo
	WifiConnDevs  WifiConnectDevices
	WifiList      WifiList

	// CollectedAt 是本轮采集的开始时间。
	CollectedAt time.Time
	// Endpoint 记录每个端点在本轮的状态。
	Endpoint map[string]EndpointState
}

// Healthy 报告本轮是否所有端点都成功。
func (s *Snapshot) Healthy() bool {
	for _, st := range s.Endpoint {
		if !st.OK {
			return false
		}
	}
	return len(s.Endpoint) > 0
}

// Usable 报告该端点的值本轮是否可信到可以导出。
//
// 「没采到」和「采到了但是零」在监控上完全不是一回事。实测 R3P 不提供
// newstatus 与 device_list，被 profile 跳过后 Snapshot 里对应的结构体是
// 全零值，于是 wifi_sta_count、mesh_cap_count、mesh_re_count、
// device_wifi_quality、device_connection_type、device_pcontrol
// 这六个指标被稳定导出成 0——和「这台路由器真的一个终端都没有、
// 没有 Mesh 节点」在指标上完全无法分辨。拿它做告警必然误报。
//
// 三种情况都不该导出：
//   - 端点被 profile 判定为「本固件没有」而跳过（本轮压根没请求）
//   - 端点本轮失败且没有上一次成功的值可沿用（字段是零值）
//   - 端点本轮失败但沿用了陈旧值：这一种**仍然要导出**，陈旧与否由
//     miwifi_exporter_endpoint_stale 显式表达，总好过 rate() 断档
func (s *Snapshot) Usable(endpoint string) bool {
	st, ok := s.Endpoint[endpoint]
	if !ok {
		return false
	}
	return st.OK || st.Stale
}

// FailedEndpoints 返回本轮失败的端点名（已排序，便于稳定输出与测试断言）。
func (s *Snapshot) FailedEndpoints() []string {
	var names []string
	for name, st := range s.Endpoint {
		if !st.OK {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// endpoint 把一个 API 端点与 Snapshot 中的字段绑定在一起。
type endpoint struct {
	name string
	path string
	// fetch 只写自己的那个字段，因此并发执行天然无竞争。
	fetch func(ctx context.Context, s *Snapshot) error
	// save 返回字段地址，用于留档。
	save func(s *Snapshot) any
	// restore 把留档写回字段。
	restore func(s *Snapshot, v any)
}

// enabledEndpoints 按 profile 过滤出本轮真正要请求的端点。
//
// profile 已经表达了两层信息：静态的「这类固件有什么接口」，
// 以及运行期自适应探测出来的「这台机器上实际有什么」。
// 被过滤掉的端点连一次请求都不会发，自然也不会有 WARN 日志和恒零指标。
func (c *Client) enabledEndpoints() []endpoint {
	out := make([]endpoint, 0, len(c.endpoints))
	for _, ep := range c.endpoints {
		if c.profile.Enabled(ep.name) {
			out = append(out, ep)
		}
	}
	return out
}

// buildEndpoints 构造端点表。端点与 Client 一一对应、此后不再变化，
// 因此只在构造期调用一次（见 New）。
//
// 过去这里每轮采集都重建一遍：10 个结构体 + 30 个闭包，全是每轮一次的垃圾。
func (c *Client) buildEndpoints() []endpoint {
	return []endpoint{
		{
			name: "status", path: pathStatus,
			fetch: func(ctx context.Context, s *Snapshot) error { return c.call(ctx, pathStatus, &s.Status) },
			save:  func(s *Snapshot) any { return s.Status },
			restore: func(s *Snapshot, v any) {
				if p, ok := v.(Status); ok {
					s.Status = p
				}
			},
		},
		{
			name: "devicelist", path: pathDeviceList,
			fetch: func(ctx context.Context, s *Snapshot) error { return c.call(ctx, pathDeviceList, &s.DeviceList) },
			save:  func(s *Snapshot) any { return s.DeviceList },
			restore: func(s *Snapshot, v any) {
				if p, ok := v.(DeviceList); ok {
					s.DeviceList = p
				}
			},
		},
		{
			name: "newstatus", path: pathNewStatus,
			fetch: func(ctx context.Context, s *Snapshot) error { return c.call(ctx, pathNewStatus, &s.NewStatus) },
			save:  func(s *Snapshot) any { return s.NewStatus },
			restore: func(s *Snapshot, v any) {
				if p, ok := v.(NewStatus); ok {
					s.NewStatus = p
				}
			},
		},
		{
			name: "device_list", path: pathDeviceListV2,
			fetch: func(ctx context.Context, s *Snapshot) error { return c.call(ctx, pathDeviceListV2, &s.DeviceListV2) },
			save:  func(s *Snapshot) any { return s.DeviceListV2 },
			restore: func(s *Snapshot, v any) {
				if p, ok := v.(DeviceListV2); ok {
					s.DeviceListV2 = p
				}
			},
		},
		{
			name: "wan_info", path: pathWanInfo,
			fetch: c.fetchWanInfo,
			save:  func(s *Snapshot) any { return s.WanInfo },
			restore: func(s *Snapshot, v any) {
				if p, ok := v.(Info); ok {
					s.WanInfo = p
				}
			},
		},
		{
			name: "wifi_detail_all", path: pathWifiDetailAll,
			fetch: func(ctx context.Context, s *Snapshot) error { return c.call(ctx, pathWifiDetailAll, &s.WifiDetailAll) },
			save:  func(s *Snapshot) any { return s.WifiDetailAll },
			restore: func(s *Snapshot, v any) {
				if p, ok := v.(WifiDetailAll); ok {
					s.WifiDetailAll = p
				}
			},
		},
		{
			name: "pppoe_status", path: pathPppoeStatus,
			fetch: func(ctx context.Context, s *Snapshot) error { return c.call(ctx, pathPppoeStatus, &s.PppoeStatus) },
			save:  func(s *Snapshot) any { return s.PppoeStatus },
			restore: func(s *Snapshot, v any) {
				if p, ok := v.(PppoeStatus); ok {
					s.PppoeStatus = p
				}
			},
		},
		{
			name: "lan_info", path: pathLanInfo,
			fetch: func(ctx context.Context, s *Snapshot) error { return c.call(ctx, pathLanInfo, &s.LanInfo) },
			save:  func(s *Snapshot) any { return s.LanInfo },
			restore: func(s *Snapshot, v any) {
				if p, ok := v.(LanInfo); ok {
					s.LanInfo = p
				}
			},
		},
		{
			name: "wifi_connect_devices", path: pathWifiConnDevice,
			fetch: func(ctx context.Context, s *Snapshot) error { return c.call(ctx, pathWifiConnDevice, &s.WifiConnDevs) },
			save:  func(s *Snapshot) any { return s.WifiConnDevs },
			restore: func(s *Snapshot, v any) {
				if p, ok := v.(WifiConnectDevices); ok {
					s.WifiConnDevs = p
				}
			},
		},
		{
			name: "wifi_list", path: pathWifiList,
			fetch: func(ctx context.Context, s *Snapshot) error { return c.call(ctx, pathWifiList, &s.WifiList) },
			save:  func(s *Snapshot) any { return s.WifiList },
			restore: func(s *Snapshot, v any) {
				if p, ok := v.(WifiList); ok {
					s.WifiList = p
				}
			},
		},
	}
}

// FetchAll 并发采集全部端点并返回快照。
//
// 旧实现是十次串行 client.Get——一次 scrape 的延迟是十个 RTT 之和，
// 路由器忙的时候直接顶穿 Prometheus 的 scrape_timeout。这里并发发起，
// 整体耗时约等于最慢的那一个端点。
//
// 任一端点失败都不影响其它端点，也不影响本次返回：失败端点回退到上一次
// 成功的值并标记 Stale。调用方永远拿到一份非空快照。
func (c *Client) FetchAll(ctx context.Context) *Snapshot {
	begin := time.Now()

	// 定期把之前判定为「不存在」的端点放回探测名单。
	// 少了这一步，自适应降级会退化成自适应遗忘：固件升级后新长出来的接口永远采不到。
	if revived := c.profile.RecheckDue(); len(revived) > 0 {
		c.logger.Info("重新探测此前判定为不存在的端点", "endpoints", revived)
	}

	eps := c.enabledEndpoints()
	results := make([]EndpointState, len(eps))

	snap := &Snapshot{
		CollectedAt: time.Now(),
		Endpoint:    make(map[string]EndpointState, len(eps)),
	}

	var wg sync.WaitGroup
	for i, ep := range eps {
		wg.Add(1)
		// 禁裸 go func：用 async 的 GoSafe 系列，某个端点解析出意外 panic
		// 时不会带走整个 scrape 流程。
		async.GoSafeWithContextLabeled(ctx, "miwifi/"+ep.name, func(gctx context.Context) {
			defer wg.Done()

			start := time.Now()
			err := ep.fetch(gctx, snap)

			st := EndpointState{Elapsed: time.Since(start), Err: err}
			if err != nil {
				// 固件压根没有这个接口：404 一次就确定，停掉别再问。
				if oerr.Is(err, ErrEndpointMissing) {
					c.profile.DisableWithReason(ep.name, profile.ReasonNotSupported)
					c.logger.Info("该固件不提供此端点，已停止采集",
						"endpoint", ep.name, "profile", c.profile.Name())
				} else if c.shouldDegrade(ep.name, err) {
					// 兜底：不是 404，但也已经连着多轮吐出逐字相同的错误。
					// 没有这条路的话，这类端点会永远停不下来，
					// scrape_total{result="partial"} 只增不减。
					c.profile.DisableWithReason(ep.name, profile.ReasonRepeatedFailure)
					c.logger.Info("该端点连续返回相同错误，已停止采集",
						"endpoint", ep.name, "profile", c.profile.Name(),
						"consecutive", profile.RepeatedFailureThreshold,
						logx.ErrKey, errText(err))
				}

				// 超时只计数，不据此停问。
				//
				// 这里原本有个「连续 N 次超时就停问」的启发式，真机实测证明
				// 它是有害的：wifi_list 会触发 WiFi 扫描，扫描期间路由器阻塞
				// 其它所有 LuCI 请求，于是九个本来 0.2s 就返回的端点跟着一起
				// 超时，然后被这条启发式**连带误杀**。实测 8 次抓取里有 7 个
				// 端点被误关（含 status / lan_info / device_list 等确定可用的）。
				//
				// 超时无法区分「这个端点坏了」和「路由器被别的端点堵住了」，
				// 因此只作为观测信号暴露出来，停问只认确定性信号。
				c.profile.RecordResult(ep.name, oerr.Is(err, context.DeadlineExceeded))

				st.Stale, st.StaleAge = c.restoreLastGood(ep.name, snap, ep)
				// 这里刻意不打日志：十个端点各自打一行，路由器一挂就是
				// 每轮 10 行，30s 轮询下一昼夜两万行。失败信息由本函数
				// 结尾统一汇总成一行输出。
			} else {
				st.OK = true
				c.profile.RecordSuccess(ep.name)
				c.saveLastGood(ep.name, snap, ep)
				// 本机至少有一个端点取到了数据——这是「这台路由器还活着」
				// 的最直接证据，记下来供 LastSuccessAge 使用。
				c.lastSuccessAt.Store(time.Now().UnixNano())
			}
			results[i] = st
		})
	}
	wg.Wait()

	for i, ep := range eps {
		snap.Endpoint[ep.name] = results[i]
	}
	c.recordLastErrors(snap, eps)
	c.logSummary(ctx, snap, time.Since(begin))
	return snap
}

// shouldDegrade 判断这次失败是否够格触发「重复失败降级」。
//
// 排除三类错误，它们各有各的处置方式，混进来只会误伤：
//
//   - 超时：分不清「端点坏了」与「路由器被慢端点堵住」，见 RecordResult。
//   - 熔断打开：这是**路由器整体**的信号，不是某个端点的。真机实测
//     wifi_list 触发 WiFi 扫描时会把熔断打开，随后九个本来健康的端点
//     轮流拿到「circuit breaker is open」。这个错误文本每轮都一样，
//     正好满足重复失败降级的判据——不排除的话，扫描一次就会把整台
//     路由器的端点全部停问，正是 RecordResult 注释里警告的那场事故。
//   - stok 失效：带自愈路径，换个 stok 再试一次就好，不该停问端点。
func (c *Client) shouldDegrade(endpoint string, err error) bool {
	if oerr.Is(err, context.DeadlineExceeded) || oerr.Is(err, context.Canceled) {
		return false
	}
	if oerr.Is(err, breaker.ErrCircuitOpen) || oerr.Is(err, ErrStokInvalid) {
		return false
	}
	return c.profile.NoteRepeatedFailure(endpoint, errText(err))
}

// recordLastErrors 把本轮每个端点的失败原因记下来，供 /routers 展示。
//
// 为什么值得单独记：指标只能告诉你「pppoe_status 挂了」，看不出「为什么挂」。
// 而失败原因只出现在容器日志里——而容器日志往往就在你想查的那台机器上。
// 挂到 /routers 上之后，一条 curl 就能拿到，不用 ssh。
func (c *Client) recordLastErrors(snap *Snapshot, eps []endpoint) {
	last := make(map[string]string, len(eps))
	for _, ep := range eps {
		if st := snap.Endpoint[ep.name]; st.Err != nil {
			last[ep.name] = errText(st.Err)
		}
	}

	c.errMu.Lock()
	c.lastErrors = last
	c.errMu.Unlock()
}

// LastErrors 返回最近一轮采集里各失败端点的错误文本（已排序的键由调用方保证）。
func (c *Client) LastErrors() map[string]string {
	c.errMu.RLock()
	defer c.errMu.RUnlock()

	out := make(map[string]string, len(c.lastErrors))
	for k, v := range c.lastErrors {
		out[k] = v
	}
	return out
}

// logSummary 汇总输出本轮采集结果，把十个端点的成败压成一行。
//
// 为什么要有这一层：路由器宕机时十个端点会同时失败，逐个打 WARN 就是
// 每轮十行。在 poll 模式下 30s 一轮，一昼夜两万行——真正需要看的那条
// 「哪些端点挂了」反而被淹没了。
//
// 相同错误还会被去重合并：路由器宕机时九个端点的错误文本**完全一样**，
// 照原样拼起来单行能到 1.4KB，九遍重复同一句话。合并后形如
//
//	endpoints=[lan_info, status, …] reasons=[路由器返回非 2xx: … ×9]
//
// 去重只影响日志可读性，details 的完整逐端点信息用 DEBUG 级保留。
func (c *Client) logSummary(ctx context.Context, snap *Snapshot, elapsed time.Duration) {
	failed := snap.FailedEndpoints()
	if len(failed) == 0 {
		c.logger.CtxDebug(ctx, "采集完成", "elapsed", elapsed, "endpoints", len(snap.Endpoint))
		c.noteRecovered(ctx)
		return
	}

	// 按错误文本归并：同一原因只说一次，并记录波及了几个端点。
	order := make([]string, 0, len(failed))
	byReason := make(map[string][]string, len(failed))
	for _, name := range failed {
		st := snap.Endpoint[name]
		reason := errText(st.Err)
		if st.Stale {
			reason += "（沿用上次成功值）"
		}
		if _, seen := byReason[reason]; !seen {
			order = append(order, reason)
		}
		byReason[reason] = append(byReason[reason], name)
	}

	reasons := make([]string, 0, len(order))
	for _, reason := range order {
		eps := byReason[reason]
		text := reason
		if len(eps) > 1 {
			text += " ×" + strconv.Itoa(len(eps))
		} else {
			text += " [" + eps[0] + "]"
		}
		reasons = append(reasons, text)
	}

	// 同质失败聚合：同一组失败原因反复出现时，按间隔聚合成一条，
	// 而不是每轮都刷一遍一模一样的长行。
	//
	// 首次出现、失败形态变化、或聚合窗口到期时才真正打出来。
	sig := strings.Join(order, "\x00")
	if !c.shouldLogFailure(sig) {
		return
	}

	c.logger.CtxWarn(ctx, "采集部分失败",
		"elapsed", elapsed,
		"failed", len(failed),
		"total", len(snap.Endpoint),
		"endpoints", failed,
		"reasons", reasons,
		"持续", c.failureDuration().Round(time.Second).String())

	// 逐端点全量详情留给 DEBUG：排查时需要，正常运行时纯属噪声。
	for _, name := range failed {
		st := snap.Endpoint[name]
		c.logger.CtxDebug(ctx, "端点采集失败",
			"endpoint", name, logx.ErrKey, errText(st.Err), "using_stale_value", st.Stale)
	}
}

// failureLogInterval 是同质失败的日志聚合窗口。
//
// 取 5 分钟：既能把「一小时 132 行」压成十几行，又不会让一次持续很久的
// 故障在日志里长时间没有任何动静。
const failureLogInterval = 5 * time.Minute

// shouldLogFailure 判断这一轮失败是否值得再打一条日志。
//
// 规则：
//
//   - 失败指纹与上一轮不同 → 打（失败形态变了，是新信息）
//   - 指纹相同且距上次输出不足 failureLogInterval → 不打
//   - 指纹相同但聚合窗口到期 → 打
func (c *Client) shouldLogFailure(sig string) bool {
	c.failLogMu.Lock()
	defer c.failLogMu.Unlock()

	now := time.Now()
	if c.lastFailSig != sig {
		c.lastFailSig = sig
		c.lastFailSince = now
		c.lastFailLogAt = now
		return true
	}
	if now.Sub(c.lastFailLogAt) >= failureLogInterval {
		c.lastFailLogAt = now
		return true
	}
	return false
}

// failureDuration 返回当前这轮故障已经持续多久（尚未发生故障时返回 0）。
func (c *Client) failureDuration() time.Duration {
	c.failLogMu.Lock()
	defer c.failLogMu.Unlock()
	if c.lastFailSince.IsZero() {
		return 0
	}
	return time.Since(c.lastFailSince)
}

// noteRecovered 在采集恢复正常时打一条 INFO。
//
// 没有这条日志的话，一次持续三小时的故障在日志里只有「坏了、坏了、坏了」，
// 没有「好了」——排查的人无法确认链路是否已经恢复。
func (c *Client) noteRecovered(ctx context.Context) {
	c.failLogMu.Lock()
	since := c.lastFailSince
	had := c.lastFailSig != ""
	c.lastFailSig = ""
	c.lastFailSince = time.Time{}
	c.lastFailLogAt = time.Time{}
	c.failLogMu.Unlock()

	if !had {
		return
	}
	args := []any{"持续", time.Since(since).Round(time.Second).String()}
	// 带上已停采的端点：恢复的是「这一轮没失败」，不等于「所有端点都正常」。
	//
	// 典型场景：某个端点 404 一次就被判定停采，下一轮自然不再失败——
	// 这时候打「采集已恢复」而不说明它已被永久停采，会让人以为一切正常。
	if c.profile != nil {
		if disabled := c.profile.DisabledEndpoints(); len(disabled) > 0 {
			args = append(args, "已停采端点", disabled)
		}
	}
	c.logger.CtxInfo(ctx, "采集已恢复", args...)
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// fetchWanInfo 处理 wan_info 的「info 字段类型不稳定」问题。
//
// info 在 WAN 未连接时是 JSON false、连接时是对象，因此先用 WanInfo 接住
// 再二次反序列化。WAN 掉线时必须显式清空，否则会把上一次的地址继续导出，
// 让人以为 WAN 还挂着。
func (c *Client) fetchWanInfo(ctx context.Context, s *Snapshot) error {
	var outer WanInfo
	if err := c.call(ctx, pathWanInfo, &outer); err != nil {
		return err
	}

	// info 要么是对象，要么是 JSON false（WAN 未连接）。
	//
	// 用 json.RawMessage 接住原始字节，比过去「先解成 any、再 Marshal、
	// 再 Unmarshal」少一整轮编解码——那个来回把 wan_info 的响应体解析了两遍。
	raw := bytes.TrimSpace(outer.Info)
	if len(raw) == 0 || string(raw) == "false" || string(raw) == "null" {
		s.WanInfo = Info{}
		return nil
	}
	var info Info
	if err := json.Unmarshal(raw, &info); err != nil {
		return oerr.Wrap(err, "反序列化 WAN 信息失败")
	}
	s.WanInfo = info
	return nil
}

// saveLastGood 留档本轮成功的字段值，并记下取到它的时刻。
func (c *Client) saveLastGood(name string, s *Snapshot, ep endpoint) {
	c.goodMu.Lock()
	defer c.goodMu.Unlock()
	c.lastGood[name] = ep.save(s)
	c.lastGoodAt[name] = time.Now()
}

// restoreLastGood 把留档写回字段，报告是否确有留档可用，以及该值有多旧。
func (c *Client) restoreLastGood(name string, s *Snapshot, ep endpoint) (bool, time.Duration) {
	c.goodMu.Lock()
	defer c.goodMu.Unlock()

	v, ok := c.lastGood[name]
	if !ok {
		return false, 0
	}
	ep.restore(s, v)
	at, ok := c.lastGoodAt[name]
	if !ok {
		return true, 0
	}
	age := time.Since(at)
	if age < 0 {
		age = 0
	}
	return true, age
}

// ResetLastGood 清空留档，仅供测试使用。
func (c *Client) ResetLastGood() {
	c.goodMu.Lock()
	defer c.goodMu.Unlock()
	c.lastGood = make(map[string]any)
	c.lastGoodAt = make(map[string]time.Time)
}
