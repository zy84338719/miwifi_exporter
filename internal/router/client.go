package router

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oekit/concurrency/breaker"
	"github.com/oekit/concurrency/retry"
	"github.com/oekit/logx"
	oerr "github.com/oekit/pkg/errors"

	"github.com/helloworlde/miwifi-exporter/internal/profile"
)

// Options 是构造 Client 所需的参数。
type Options struct {
	// BaseURL 是路由器根地址，形如 http://192.168.31.1。
	BaseURL string
	// Password 是路由器后台密码。
	Password string
	// Timeout 是单次 HTTP 请求的超时。
	Timeout time.Duration
	// StokTTL 是 stok 的最长使用时长；超过即主动重新登录。
	//
	// 主动过期是刻意的：MiWiFi 的 stok 由路由器自行作废，客户端无法精确知道
	// 剩余寿命。与其等到某次 scrape 撞上 403 才被动重登，不如在 TTL 边界
	// 提前换掉——反正登录只要两个 RTT。
	StokTTL time.Duration
	// Retry 覆盖默认的重试参数，零值时用 DefaultRetry。
	Retry retry.Config
	// ProfileName 指定固件 profile；空或 "auto" 表示交给自适应探测。
	// 具体差异见 internal/profile 包。
	ProfileName string
	// EndpointTimeoutThreshold 是「连续超时多少次后停问该端点」，
	// <=0 时用 profile.DefaultTimeoutThreshold。
	EndpointTimeoutThreshold int
	// ExcludeEndpoints 是要无条件跳过的端点名，给用户一个
	// 不必等自适应收敛的逃生口。
	ExcludeEndpoints []string
	// EndpointTimeouts 是「端点名 → 专用超时」的覆盖表，优先于 profile 的
	// 内置建议（env 读作 "wifi_list=20s,lan_info=8s"）。
	EndpointTimeouts map[string]time.Duration
	// Host 是这台路由器的业务标识（host 标签取值），用于熔断器的维度标签。
	//
	// 熔断器本身是「每台路由器一个」，但它的名字在多机场景下都一样
	//（都叫 miwifi-router）。挂上 host 维度后，熔断事件与状态指标才能
	// 分清是哪一台——否则两台路由器同时熔断时，指标无法归因。
	Host string
	// OnBreakerStateChange 是熔断状态迁移的回调（可选）。
	//
	// 上游 concurrency v0.38.0 起提供 WithBreakerStateChangeHandler，
	// v0.40.0 补了带结构化 Name/Labels 的 WithBreakerStateChangeEvent。
	// 迁移事件只在「真的迁移」时触发一次（from == to 不触发），
	// 因此它是「熔断什么时候跳的」这一事实的准确来源——
	// 靠轮询 State() 反推会漏掉 half-open 这种中间态。
	OnBreakerStateChange func(from, to string)
	// Logger 覆盖默认 logger。
	Logger logx.Logger
}

const (
	defaultTimeout = 5 * time.Second
	defaultStokTTL = 30 * time.Minute
)

// DefaultRetry 是内建重试参数：3 次尝试、指数退避 + 抖动。
//
// 抖动是必须的——十个端点并发失败时，没有抖动的固定退避会让它们在同一毫秒
// 一起重试，对已经过载的路由器无异于雪上加霜。
func DefaultRetry() retry.Config {
	return retry.Config{
		Attempts:    3,
		Delay:       200 * time.Millisecond,
		MaxDelay:    2 * time.Second,
		Exponential: true,
		Jitter:      150 * time.Millisecond,
		Retryable:   IsRetryable,
	}
}

// Client 是并发安全的路由器 API 客户端。
//
// 它自身持有 stok 与「每个端点最后一次成功结果」，因此上层即使在路由器
// 局部故障时也能拿到一份可用快照，而不是一串空洞。
type Client struct {
	baseURL  string
	password string
	logger   logx.Logger
	// profile 决定「这台机器上哪些接口存在、登录页怎么解析」。
	profile *profile.Instance

	http    *http.Client
	retry   retry.Config
	breaker breaker.Breaker

	// baseTimeout 是全局单请求超时预算。登录这类没有端点级预算的请求用它。
	//
	// 它与 http.Client.Timeout 的区别：后者是客户端级兜底，会把按端点分配的
	// 预算（profile 内置的 wifi_list=20s、用户覆盖的 lan_info=8s）统统压回
	// 同一个值——于是「按端点给不同超时」这件事在实现上是失效的。
	// 每条请求的 deadline 都由 request() 里的 ctx 提供，不需要客户端兜底。
	baseTimeout time.Duration
	// endpoints 是端点表，只在构造期建一次。
	//
	// 过去每轮采集都重建一遍：10 个结构体 + 30 个闭包，全是每轮一次的垃圾。
	// 端点表与 Client 一一对应、此后不再变化，建一次即可。
	endpoints []endpoint

	// stokTTLValue 由 Options 归一化而来，构造后不再变化。
	stokTTLValue time.Duration

	// 失败日志聚合状态。
	//
	// 一台路由器长时间不可达时，每一轮都会产生一条内容完全相同的
	// 「采集部分失败」WARN（实测 .71 上 1 小时 132 行，且每行都把
	// 七个端点名重复一遍）。真出现这种故障时人只需要知道「它还坏着、
	// 已经坏了多久」，不需要每 30 秒被同一句话刷一次。
	//
	// 这里记住上一轮的失败指纹：
	//   - 指纹变了 → 失败形态变了，是新信息，必须立刻打出来
	//   - 指纹没变 → 同一件事，按 failureLogInterval 聚合成一条
	failLogMu     sync.Mutex
	lastFailSig   string
	lastFailSince time.Time
	lastFailLogAt time.Time
	// timeoutOverrides 是用户为个别端点指定的超时预算。
	timeoutOverrides map[string]time.Duration

	// stokMu 只保护 stok 与 loginAt 这两个字段。
	stokMu  sync.RWMutex
	stok    string
	loginAt time.Time

	// loginMu 串行化登录。必须互斥而不是靠 singleflight：
	// MiWiFi 在新登录成功后会作废此前的会话，��后登录会把前一个 stok 打成
	// 失效——并发下两个 goroutine 同时登录，结果是先拿到 stok 的那个必然失败。
	// 登录本身只有两个 RTT，串行化的代价可以忽略。
	loginMu sync.Mutex

	// loginState 记录最近一次登录尝试的结果。
	//
	// 单独一把锁：它跟 stokMu 保护的不是一回事（stokMu 保护 stok 本身），
	// 而且它要在登录路径上被高频写。
	loginStateMu sync.RWMutex
	loginState   LoginState

	// goodMu 保护 lastGood 与 lastGoodAt；lastGood 的 value 是 *T（指向快照里的字段）。
	//
	// lastGoodAt 记的是「这个值是哪一刻取到的」——没有它就答不出
	// 「当前导出的数据有多旧」。
	goodMu     sync.Mutex
	lastGood   map[string]any
	lastGoodAt map[string]time.Time
	// lastSuccessAt 是本机最近一次**有端点成功**的时刻（纳秒）。
	//
	// 用 atomic 而不是 goodMu 保护：它被 LastSuccessAge 高频读取，
	// 且与采集写路径无关，独立存更省锁。
	lastSuccessAt atomic.Int64

	// errMu 保护 lastErrors：最近一轮采集里各失败端点的错误文本，
	// 供 /routers 展示。指标只能说「哪个端点挂了」，原因只有这里有。
	errMu      sync.RWMutex
	lastErrors map[string]string

	closeOnce sync.Once
}

// New 构造 Client。BaseURL 与 Password 必填。
func New(opts Options) (*Client, error) {
	if opts.BaseURL == "" {
		return nil, oerr.NewBadRequestError("BaseURL 不能为空")
	}
	if opts.Password == "" {
		return nil, oerr.NewBadRequestError("路由器密码不能为空")
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	ttl := opts.StokTTL
	if ttl <= 0 {
		ttl = defaultStokTTL
	}
	rcfg := opts.Retry
	if rcfg.Attempts <= 0 {
		rcfg = DefaultRetry()
	}
	if rcfg.Retryable == nil {
		rcfg.Retryable = IsRetryable
	}
	logger := opts.Logger
	if logger == nil {
		logger = logx.Delegating("router")
	}

	prof, err := profile.SelectWith(opts.ProfileName, opts.EndpointTimeoutThreshold)
	if err != nil {
		return nil, oerr.Wrap(err, "选择固件 profile 失败")
	}
	for _, ep := range opts.ExcludeEndpoints {
		ep = strings.TrimSpace(ep)
		if ep == "" {
			continue
		}
		if !prof.Profile.Supports(ep) {
			return nil, oerr.NewBadRequestError("要排除的端点不在任何 profile 的支持范围内: " + ep)
		}
		// 用 Pin 而不是 Disable：配置排除必须永久生效，不参与周期性复探。
		// 两者混用会让「按配置排除端点」在启动 30 分钟后被静默撤销——
		// 真机上就这么翻过车，配置里那行字看着一直生效，端点却已被放回
		// 探测名单并开始每轮报错。
		prof.Pin(ep)
	}
	if len(opts.ExcludeEndpoints) > 0 {
		logger.Info("按配置排除端点", "endpoints", opts.ExcludeEndpoints)
	}

	// 用 cookiejar 而不是手写 Cookie 头：登录后路由器会下发会话 cookie，
	// 后续 API 调用带上它才不会被判定为未登录。旧实现往 map 里塞了一个
	// 名为 "Cookies" 的自定义头——那不是合法的 HTTP 头，等于没发。
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, oerr.Wrap(err, "创建 cookie jar 失败")
	}

	c := &Client{
		baseURL:  strings.TrimSuffix(opts.BaseURL, "/"),
		password: opts.Password,
		logger:   logger,
		profile:  prof,
		http: &http.Client{
			// 不设客户端级 Timeout：它是全局兜底，会把按端点分配的预算统统压回
			// 同一个值——「按端点给不同超时」在实现上等于没做。每条请求的
			// deadline 由 request() 里的 ctx 提供，够用。
			Jar: jar,
			Transport: &http.Transport{
				DialContext:           (&net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}).DialContext,
				MaxIdleConnsPerHost:   16,
				IdleConnTimeout:       90 * time.Second,
				TLSHandshakeTimeout:   timeout,
				ExpectContinueTimeout: time.Second,
			},
		},
		retry:            rcfg,
		breaker:          newBreaker(opts.Host, opts.OnBreakerStateChange),
		baseTimeout:      timeout,
		stokTTLValue:     ttl,
		timeoutOverrides: opts.EndpointTimeouts,
		lastGood:         make(map[string]any),
		lastGoodAt:       make(map[string]time.Time),
	}
	c.endpoints = c.buildEndpoints()
	return c, nil
}

// IsRetryable 判断错误是否值得重试。
//
// 判定原则：网络层与「可能自愈」的失败重试，「逻辑上必然失败」的立即返回。
// ctx 取消/超时不重试——重试一个已经没人等的请求只是浪费。
func IsRetryable(err error) bool {
	if err == nil {
		return false
	}
	if oerr.Is(err, context.Canceled) || oerr.Is(err, context.DeadlineExceeded) {
		return false
	}
	// 熔断打开时更不该重试：每次尝试都会立刻拿到 ErrCircuitOpen，
	// 走完整个退避序列也等不到路由器恢复——纯浪费一次采集的预算。
	//
	// 上游 concurrency#377 把这条收进了默认 Classifier（哨兵优先于状态码）。
	// 但本项目用的是自定义 IsRetryable，默认 Classifier 的修正不会自动
	// 覆盖到这里——所以必须自己写上，否则升级了也享受不到。
	if oerr.Is(err, breaker.ErrCircuitOpen) {
		return false
	}

	// 这三类重试只会重复同一个必然失败的动作：
	//
	//   - 端点不存在（404/501）：固件压根没这个接口，问一万次也是 404。
	//     过去它会走满 3 次尝试 + 200/400ms 退避，白白多打两次请求、
	//     多等 0.6s，而且与「404 一次就确定」的处置相矛盾。
	//   - stok 失效：call() 有专门的「换新 stok 再试一次」自愈路径，
	//     在这里再重试 3 次等于拿同一个已失效的 stok 撞 3 次墙。
	//   - 错误信封：路由器明说 code != 0，重试同样的请求没有意义。
	if oerr.Is(err, ErrEndpointMissing) ||
		oerr.Is(err, ErrStokInvalid) ||
		oerr.Is(err, ErrAPIError) {
		return false
	}
	return true
}

// stokFor 返回一个当前可用的 stok，必要时重新登录。
func (c *Client) stokFor(ctx context.Context) (string, error) {
	if stok := c.peekStok(); stok != "" {
		return stok, nil
	}
	return c.refreshStok(ctx)
}

// peekStok 返回未过期且非空的 stok，否则返回空串。
func (c *Client) peekStok() string {
	c.stokMu.RLock()
	defer c.stokMu.RUnlock()
	if c.stok != "" && time.Since(c.loginAt) < c.stokTTLValue {
		return c.stok
	}
	return ""
}

// invalidate 声明某个 stok 已失效。
func (c *Client) invalidate(stok string) {
	c.stokMu.Lock()
	defer c.stokMu.Unlock()
	// 只作废调用方看到的那一个，避免把别的 goroutine 刚换上的新 stok 又清掉。
	if c.stok == stok {
		c.stok = ""
		c.loginAt = time.Time{}
	}
}

// refreshStok 串行化地重新登录。
func (c *Client) refreshStok(ctx context.Context) (string, error) {
	c.loginMu.Lock()
	defer c.loginMu.Unlock()

	// 拿到锁后再确认一次：等锁期间可能已经有别的 goroutine 换好了 stok。
	if stok := c.peekStok(); stok != "" {
		return stok, nil
	}

	sess, err := c.doLogin(ctx)
	if err != nil {
		return "", err
	}

	c.stokMu.Lock()
	c.stok, c.loginAt = sess.stok, sess.loginAt
	stok := c.stok
	c.stokMu.Unlock()
	return stok, nil
}

// endpointTimeout 返回该 API 的专用超时预算。
//
// 取「全局值与专用值中更宽的一个」而不是「专用值优先」：这样用户把
// ROUTER_TIMEOUT 调到 30s 时不会被某个端点的窄预算悄悄压回去——
// 调大全局超时本意就是「我愿意等更久」。
func (c *Client) endpointTimeout(apiPath string) time.Duration {
	base := c.baseTimeout
	if base <= 0 {
		base = defaultTimeout
	}
	name, ok := apiPathToEndpoint[apiPath]
	if !ok {
		return base
	}
	if d, ok := c.timeoutOverrides[name]; ok && d > base {
		return d
	}
	if d, ok := c.profile.Profile.TimeoutFor(name); ok && d > base {
		return d
	}
	return base
}

// EndpointTimeoutOf 暴露某个 API 路径实际会用的超时预算，供测试与排障使用。
func (c *Client) EndpointTimeoutOf(apiPath string) time.Duration { return c.endpointTimeout(apiPath) }

// request 执行一次真实的 HTTP 请求并返回响应体。
//
// timeout 单独传而不是只依赖 http.Client.Timeout：后者是全局的，
// 而不同端点的耗时差了两个数量级（0.2s vs 13s），共用一个值必然
// 要么太慢要么太短。客户端级 Timeout 仍保留为兜底上限。
func (c *Client) request(ctx context.Context, method, path string, body io.Reader, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var respBody []byte

	// 熔断器挂在「路由器整体」这一层：路由器宕机时连续失败会打开熔断，
	// 之后的调用立即返回 ErrCircuitOpen，而不必让十个端点各等一个超时。
	// 非传输层错误（4xx、解析失败）算「可接受」，不计入失败样本——
	// 否则一个返回 404 的端点就能把整个路由器熔断掉。
	err := c.breaker.DoWithAcceptable(ctx, func() error {
		req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
		if err != nil {
			return oerr.Wrap(redactStok(err), "构造请求失败")
		}
		req.Header.Set("User-Agent", userAgent)
		req.Header.Set("Accept", "application/json, text/plain, */*")
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}

		resp, err := c.http.Do(req)
		if err != nil {
			return oerr.Wrap(redactStok(err), "请求路由器失败")
		}
		defer resp.Body.Close()

		data, err := io.ReadAll(resp.Body)
		if err != nil {
			return oerr.Wrap(err, "读取响应失败")
		}

		// stok 失效时路由器回 403（部分固件回 401 并重定向到登录页）。
		// 单独识别出来，才能让重试循环在下一次尝试里换上新 stok——
		// 否则会拿着一个必然失败的 stok 白白重试完整个退避序列。
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return oerr.Wrap(ErrStokInvalid, "stok 已失效", "status", resp.StatusCode)
		}
		// 404 / 501 是「这台机器上没有这个接口」的明确信号，
		// 与 5xx（临时故障）性质完全不同：前者重试一万次也没用。
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusNotImplemented {
			return oerr.Wrap(ErrEndpointMissing, "该固件不提供此接口", "status", resp.StatusCode)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return oerr.Wrap(ErrHTTPStatus, "路由器返回非 2xx", "status", resp.StatusCode, "body", truncateBody(data))
		}

		respBody = data
		return nil
	}, func(err error) bool {
		return !isTransportError(err)
	})
	if err != nil {
		return nil, err
	}
	return respBody, nil
}

var (
	// ErrHTTPStatus 表示路由器返回了非 2xx 且不是鉴权失败的状态码。
	ErrHTTPStatus = oerr.New("miwifi: 路由器返回非 2xx")
	// ErrEndpointMissing 表示该固件压根没有这个接口（HTTP 404/501）。
	// 与 ErrHTTPStatus 分开，是因为它的正确处置是「别再问了」而不是「重试」。
	ErrEndpointMissing = oerr.New("miwifi: 该固件不提供此接口")
)

// newBreaker 构造熔断器，挂上 host 维度标签与状态迁移回调。
func newBreaker(host string, onChange func(from, to string)) breaker.Breaker {
	opts := []breaker.BreakerOption{}
	if host != "" {
		opts = append(opts, breaker.WithBreakerLabels(map[string]string{"host": host}))
	}
	if onChange != nil {
		opts = append(opts, breaker.WithBreakerStateChangeEvent(func(ev breaker.StateChangeEvent) {
			onChange(ev.From.String(), ev.To.String())
		}))
	}
	return breaker.NewBreaker("miwifi-router", opts...)
}

// LastSuccessAge 返回本机最近一次「有端点成功取数」距今多久。
//
// 从未成功过返回 0——那台路由器还没被采到过任何东西，
// 「有多旧」这个问题此时没有意义（没有旧数据）。
//
// 为什么需要它：snapshot_age_seconds 量的是「快照对象有多新」，
// poll 模式下每轮都新建快照，它永远很小；而**数据**可能已经陈旧十几个小时。
// 这个指标量的才是「数据有多旧」。
func (c *Client) LastSuccessAge() time.Duration {
	ns := c.lastSuccessAt.Load()
	if ns == 0 {
		return 0
	}
	age := time.Since(time.Unix(0, ns))
	if age < 0 {
		return 0
	}
	return age
}

// BreakerState 返回熔断器当前状态（"closed" / "open" / "half-open"）。
//
// 「路由器采不到数据」有两种完全不同的形态，运维处置方式也不同：
//
//   - closed：请求真的发出去了但失败了 → 网络或路由器本身的问题
//   - open：本地直接拒绝，压根没发请求 → 已经熔断，重试没有意义
//
// 把它暴露出来，指标与 /routers 就能区分这两种形态，而不是只看到一句
// "circuit breaker is open"。
func (c *Client) BreakerState() string { return c.breaker.State().String() }

// LoginState 是「最近一次登录尝试」的一帧状态。
//
// 为什么需要它：采集失败时，指标上原本只能看到「端点全失败」和「熔断打开」，
// 但真正的原因——**登录阶段就挂了**还是**登录成功、只是端点坏了**——在指标里
// 分不出来。2026-12-06 排查影棚 RP04 就吃过这个亏：指标只有 router_up=0 与
// breaker=open，真因（设备的 CGI 挂了，登录页一个字节都不回）只能翻容器日志
// 再手工 curl 才定位到，前后半小时。
//
// 现在三种形态在指标上直接可分：
//
//	login_ok=1  breaker=open   ⇒ 登录没问题，熔断是端点连着失败触发的
//	login_ok=0                   ⇒ 卡在登录阶段（登录页取不到 / 口令被拒）
//	login_ok=1  breaker=closed  ⇒ 一切正常
type LoginState struct {
	// Attempted 表示至少尝试过一次登录。
	//
	// 没试过时其它字段都没有意义，此时**不产出指标**——
	// 把「还没试」说成「试了并失败」会造出一个假的故障。
	Attempted bool
	// OK 表示最近一次登录尝试是否成功。
	OK bool
	// Duration 是最近一次登录尝试的耗时。
	//
	// 它能提前发现「慢」：登录还没到超时、但已经比平时慢一个数量级时，
	// 往往就是设备 CGI 开始卡住的早期信号。
	Duration time.Duration
	// Failures 是进程内累计的登录失败次数。
	Failures int64
}

// LoginState 返回最近一次登录尝试的结果。
func (c *Client) LoginState() LoginState {
	c.loginStateMu.RLock()
	defer c.loginStateMu.RUnlock()
	return c.loginState
}

// recordLogin 记录一次登录尝试的结果。
func (c *Client) recordLogin(ok bool, d time.Duration) {
	c.loginStateMu.Lock()
	defer c.loginStateMu.Unlock()
	c.loginState.Attempted = true
	c.loginState.OK = ok
	c.loginState.Duration = d
	if !ok {
		c.loginState.Failures++
	}
}

// isTransportError 判断错误是否属于「路由器可能暂时不可用」这一类。
//
// 只有传输层错误计入熔断失败样本：4xx、解析失败这类「逻辑上必然失败」
// 的错误如果也计入，一个返回 404 的端点就能把整台路由器熔断掉。
func isTransportError(err error) bool {
	if err == nil {
		return false
	}
	if oerr.Is(err, ErrHTTPStatus) ||
		oerr.Is(err, ErrStokInvalid) ||
		oerr.Is(err, ErrEndpointMissing) {
		return false
	}
	// *url.Error 实现了 net.Error（Timeout/Temporary），这一条已经覆盖
	// http.Client.Do 返回的全部传输层错误，无需再单独 As *url.Error。
	var netErr net.Error
	return oerr.As(err, &netErr)
}

// call 调用一个带 stok 的 API 并把结果解码到 out。
//
// stok 失效单独走一条与重试策略无关的自愈路径：拿到新 stok 再试一次。
// Retry.Attempts 表达的是「网络抖动要不要重试」，把它套在「token 过期」
// 上是搞错了语义——用户把 Attempts 调成 1 不代表希望 token 过期后
// 整轮采集全废。
func (c *Client) call(ctx context.Context, path string, out any) error {
	err := c.callWithRetry(ctx, path, out)
	if !oerr.Is(err, ErrStokInvalid) {
		return err
	}
	return c.callWithRetry(ctx, path, out)
}

// callWithRetry 执行一次「带重试策略」的调用。
func (c *Client) callWithRetry(ctx context.Context, path string, out any) error {
	return retry.Do(ctx, c.retry, func(attempt int) error {
		stok, err := c.stokFor(ctx)
		if err != nil {
			return err
		}

		// 每次尝试前清空目标：json.Unmarshal 是「合并」语义而非「替换」，
		// 上一轮响应里有、本轮没有的字段会残留在结构体里，把两次采集的数据
		// 混成一份既不属于上一轮也不属于这一轮的东西。
		resetTarget(out)

		err = c.getJSON(ctx, fmt.Sprintf("/cgi-bin/luci/;stok=%s/%s", stok, path), out, c.endpointTimeout(path))
		if oerr.Is(err, ErrStokInvalid) {
			c.invalidate(stok)
		}
		return err
	})
}

// resetTarget 把指针指向的值清零，使随后的解码从零值开始。
func resetTarget(out any) {
	v := reflect.ValueOf(out)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return
	}
	elem := v.Elem()
	switch elem.Kind() {
	case reflect.Struct, reflect.Map, reflect.Slice, reflect.Array, reflect.Interface:
		if elem.CanSet() {
			elem.Set(reflect.Zero(elem.Type()))
		}
	}
}

// isEmptyTarget 判断目标结构体是否还是零值。
//
// 用途只有一个：识别「拿到的其实是错误信封而不是数据」。载荷是空的、
// 而信封里 code != 0 ⇒ 这轮取数失败，而不是「路由器真的什么都没有」。
func isEmptyTarget(out any) bool {
	v := reflect.ValueOf(out)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return false
	}
	elem := v.Elem()
	switch elem.Kind() {
	case reflect.Struct, reflect.Map, reflect.Slice, reflect.Array, reflect.Interface:
		return elem.IsZero()
	}
	return false
}

// apiPath 是不带 stok 前缀的 API 路径。
//
// 名字部分复用 profile 包的端点常量，避免「profile 里叫 status、
// client 里叫 pathStatus」这种改名时对不上的漂移。
// apiPathToEndpoint 是「API 路径 → 端点名」的反查表，用于按端点定位超时预算。
//
// 过去每次算超时预算都要遍历整张「端点名 → API 路径」表（10 项）才能定位端点名，
// 而这条路径在每个端点的每次尝试里都会走一遍。
var apiPathToEndpoint = map[string]string{
	pathStatus:         profile.EPStatus,
	pathDeviceList:     profile.EPDeviceList,
	pathNewStatus:      profile.EPNewStatus,
	pathDeviceListV2:   profile.EPDeviceListV2,
	pathWanInfo:        profile.EPWanInfo,
	pathPppoeStatus:    profile.EPPppoeStatus,
	pathLanInfo:        profile.EPLanInfo,
	pathWifiList:       profile.EPWifiList,
	pathWifiDetailAll:  profile.EPWifiDetailAll,
	pathWifiConnDevice: profile.EPWifiConnDevices,
}

var (
	pathStatus       = "api/misystem/" + profile.EPStatus
	pathDeviceList   = "api/misystem/" + profile.EPDeviceList
	pathNewStatus    = "api/misystem/" + profile.EPNewStatus
	pathDeviceListV2 = "api/misystem/" + profile.EPDeviceListV2
	pathWanInfo      = "api/xqnetwork/" + profile.EPWanInfo
	pathPppoeStatus  = "api/xqnetwork/" + profile.EPPppoeStatus
	pathLanInfo      = "api/xqnetwork/" + profile.EPLanInfo
	pathWifiList     = "api/xqnetwork/" + profile.EPWifiList

	pathWifiDetailAll  = "api/xqnetwork/" + profile.EPWifiDetailAll
	pathWifiConnDevice = "api/xqnetwork/" + profile.EPWifiConnDevices
)

const userAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
	"(KHTML, like Gecko) Chrome/90.0.4430.72 Safari/537.36"

// Profile 返回本客户端的固件 profile，供上层暴露给指标与日志。
func (c *Client) Profile() *profile.Instance { return c.profile }

// Close 释放底层连接。幂等。
func (c *Client) Close(context.Context) error {
	c.closeOnce.Do(func() {
		if tr, ok := c.http.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
	})
	return nil
}
