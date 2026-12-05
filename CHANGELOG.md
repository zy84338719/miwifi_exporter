# Changelog

## Unreleased

### 新增：登录状态与 NAS 存活进 Grafana 面板

新指标不能只躺在 Prometheus 里 —— 得能在图上看。

`miwifi-dashboard.json`（+2 面板）：

- **路由器登录状态**（stat，逐台 1/0）—— 一眼看出是「登录坏了」还是「端点坏了」;
- **登录耗时**（timeseries）—— 设备的 httpd/CGI 开始卡住时，这里会先一步抬头。

`home-network-dashboard.json`（+3 面板）：

- **NAS 可达（主地址 .253）** / **NAS 可达（第二块网卡 .252）** —— 区分「整机挂了」
  与「只有主地址不答 ARP」;
- **NAS 探针新鲜度** —— 探针自己停了的话，上面两个面板都不可信，「看不见」不等于「正常」。
  它的阈值方向与 0/1 类指标相反：**越大越坏**，>600 秒变红。

（纯部署改动，不影响二进制，不需要重新发镜像；dashboard 由 infra 仓的
ConfigMap 下发，`observability/monitoring/gen-dashboard-configmap.py` 重新生成即可。）

## 1.21.11

### 新增：登录状态指标 —— 让「为什么采不到数据」一眼可见

| 指标 | 含义 |
|------|------|
| `miwifi_exporter_login_ok{host}` | 最近一次登录尝试是否成功（1/0） |
| `miwifi_exporter_login_duration_seconds{host}` | 最近一次登录尝试的耗时（秒） |
| `miwifi_exporter_login_failures_total{host}` | 登录失败累计次数 |

为什么要有它：2026-12-06 排查影棚 RP04 时，指标上只有 `router_up=0` 与
`breaker=open`，**看不出根因在登录阶段还是端点阶段**。真因是设备的 CGI 挂了
（登录页一个字节都不回），只能翻容器日志再手工 curl 逐个路径试，前后半小时。

现在三种形态直接可分：

- `login_ok=1` + `breaker=open` ⇒ 登录没问题，熔断是端点连着失败触发的
- `login_ok=0` ⇒ 卡在登录阶段（登录页取不到 / 口令被拒）
- `login_ok=1` + `breaker=closed` ⇒ 一切正常

`/routers` 也多了 `loginAttempted` / `loginOk` / `loginFailures` 三个字段。
新增告警 `MiwifiLoginFailed`（持续 10 分钟登录失败）。

### 修复：家庭总览两个面板的 PromQL 语法错误

`min(ikuai_collect_success){site=~"$site"}` —— 标签选择器写在了聚合函数**外面**。
PromQL 要求选择器在括号内，Prometheus 直接拒绝：

```
parse error: unexpected "{"
```

Grafana 里这两个面板（采集路健康 / WAN数据新鲜度）一直是坏的。
已改成 `min(ikuai_collect_success{site=~"$site"})` 与
`max(ikuai_wan_sample_age_seconds{site=~"$site"})`。

### 修复：PromQL 黄金文件漏了两个 ikuai 新指标

`ikuai_collect_success` 与 `ikuai_wan_sample_age_seconds` 是 ikuai exporter 1.5.0
才有的指标，而黄金文件停留在 1.3.1 时代 —— 于是 `validate-promql.py --schema`
在本地是红的（CI 一直跑在旧 tag 上，所以没暴露）。已补进黄金文件。

### Changed

- **总览看板补 4 个面板**（24 → 28）：采集路健康、WAN 数据新鲜度、
  采集路状态明细、WAN 数据新鲜度趋势。数据源是 ikuai_exporter v1.4.0/v1.5.0
  新增的 `ikuai_collect_success`（采集路自监控）与
  `ikuai_wan_sample_age_seconds`（WAN 质量数据新鲜度）。
  ⇒ 有了它们，「面板空了」能立刻区分是**数据本身异常**还是**那条采集路挂了**——
  采集路失败时它负责的指标会整体消失，而这在旧看板里与「设备真的没数据」
  长得一模一样。全部表达式对着两台采集机的真实 `/metrics` 校验可求值。


## 1.21.10

### 修复：路由器会话凭据 stok 随错误消息泄露到 /routers

stok 是小米路由器的会话凭据，拿到它就能直接调路由器 API。

而 Go 的 `http.Client` 失败时返回的是 `*url.Error`，它的文本里带**完整 URL** ——
URL 里就有 stok（请求路径是 `/cgi-bin/luci/;stok=%s/%s`）。于是错误文本一路流到:

- collector 的 `EndpointErrors` → `/routers`（**无认证**的 HTTP 接口）;
- 容器日志。

真机上实测到过这条路径（2026-11-28，Home-RA70 的 `status` 端点超时），`/routers`
的响应里明明白白写着:

```
请求路由器失败: Get "http://192.168.31.1/cgi-bin/luci/;stok=d4bf7f88.../api/misystem/status": context deadline exceeded
```

修法: 在错误源头把 `;stok=<token>` 换成 `;stok=***`。只抹凭据，不动诊断信息 ——
端点名、错误原因（超时/连接拒绝/404）全都保留，排障价值不受影响。

新增 `TestStokNotLeakedInEndpointErrors`：让假路由器的延迟大于客户端超时，
逼出传输层错误（`*url.Error`），断言 `LastErrors()` 里不含 stok、且仍含抹过的
`stok=***` 标记。反向验证过 —— 把 `redactStok` 改成空操作后测试立刻变红，
并精确指出泄露的端点。

## 1.21.9

### 修复：测试端口分配没有唯一性保证，CI 偶发红

CI 在 2026-11-28 的 1.21.7 main 上红过一次（tag 上是绿的，同一份代码），
失败信息:

```
panic: create netpoll listener fail: listen tcp :39749: bind: address already in use
FAIL  github.com/helloworlde/miwifi-exporter/internal/server
```

根因: 测试的端口分配器是「listen 127.0.0.1:0 → 记下端口 → 立刻 Close」，
**没有任何唯一性保证**。端口还给内核之后，下一次分配完全可能拿到同一个号，
于是两个 Hertz server 抢同一个端口，第二个 bind 直接 panic。Hertz 绑的是
`:%d`（全网卡），所以只要有人的 listener 还占着那个号就会炸。

顺带发现另外两个隐患:

- 分配的端口落在内核的**临时端口区间**（Linux 32768+），而出站 connect() 的本地
  端口也从同一个区间取 —— 刚释放的端口很容易被本进程自己的出站连接占掉;
- 验活时绑的是 `127.0.0.1`，而 Hertz 绑的是 `:port`（全网卡），两者冲突语义
  不同，验活根本验不出 Hertz 真正会遇到的冲突。

修法（`internal/server/testport_test.go`）:

1. 从**非临时端口区间** 20000~29099 挑（避开内核 32768+ 临时区间，也避开 k8s
   的 NodePort 区间 30000-32767），内核不会把这些端口自动分给出站连接;
2. 整个测试二进制内**不重复发放**（`usedPort`）—— 唯一性从「靠内核运气」变成
   结构保证;
3. 发放前用**和 Hertz 完全相同的方式**（`:port`，全网卡）实绑一次验活。

新增 `TestAllocPortContract` 锁住这三条约定: 200 个端口互不相同、全部落在
预留区间内、拿到就能绑。

说明: macOS 上没能确定性复现这个 CI 偶发（BSD 的 SO_REUSEADDR 语义更宽松，
同一个端口能绑两次）。所以修的是**结构性成因**（没有唯一性保证），而不是
某个具体的触发时序。

## 1.21.8

### 修复：PromQL 校验脚本在 macOS 上被系统代理劫持，报 404

`deploy/validate-promql.py` 用 `urllib.request` 拉 `/metrics`。macOS 上
`urllib` 会读**系统代理设置**（`getproxies_macosx_sysconf`），而 curl 不会。
开着 Clash/Surge 之类的代理时，urllib 会被代理劫走，访问本机 port-forward
直接返回 **404** —— 跟 Prometheus 一点关系没有，但报错看着像 Prometheus 挂了，
极易误判成「集群出问题了」。

修法：显式用空 `ProxyHandler` 绕开代理。

实测（studio-prod，修复前 → 修复后）:

- 修复前: `--fetch 127.0.0.1:9090` 直接抛 `HTTPError 404`;
- 修复后: 四个端点全拉
  （`10.10.10.31:9001`、`10.10.30.71:9001`、`10.10.10.31:9101`、`10.10.30.71:9101`）
  → 68 处指标/label 引用**全部命中**，exit 0。

CI 跑的是 `--schema`（离线读仓库里的黄金文件，不走网络），所以之前一直没暴露。
`deploy/validate-dashboards.py` 用的是 `subprocess` 调 curl，不受影响。

## 1.21.7

### 修复：三个面板在「当前为 0」时显示 No data 而不是 0

新加的两个面板（熔断相关的）默认状态下是**空**的：

- `count(miwifi_exporter_breaker_state > 0)`——没有熔断时 count 返回**空集**而不是 0；
- `increase(miwifi_exporter_breaker_transitions_total[15m])`——计数器在第一次迁移前
  没有序列，increase 返回空集；
- `miwifi_exporter_endpoint_stale_age_seconds > 0`——当前没有陈旧端点时返回空集。

Grafana 拿到空集会显示 **No data**，而这几个面板想表达的是「**0**」。
修法是 PromQL 末尾补 `or vector(0)`（把空集补成单值 0）。

### 新增：dashboard 面板「出数」校验脚本

`deploy/validate-dashboards.py` 把每条面板 PromQL 在**真实 Prometheus** 上跑一遍，
区分三类问题：

- **ERROR**：查询本身报错（语法/类型）；
- **MISSING**：引用的指标压根不存在（真 bug）；
- **EMPTY**：指标在但当前无数据——若是「当前为 0」的面板，就是缺 `or vector(0)`。

与离线版的分工：`deploy/validate-promql.py` 校验指标名/label 名**拼对没有**（CI 用，
没有 Prometheus 也能跑）；本脚本校验查询**跑得通且出数**。

用法：

```bash
python3 deploy/validate-dashboards.py --prom http://127.0.0.1:9090
```

实测（studio-prod 集群）：两个 dashboard 共 **90 条查询全部有数据**
（home-network 的 32 条在 site=home 与 site=studio 下分别验过）。

## 1.21.6

### 修复：数据竞争二——构造函数改全局 logger（hlog.SetLogger）

1.21.5 修掉了 requestid 的竞争，CI 却又报出第二处：

```
Write at 0x... by goroutine 250:
  github.com/cloudwego/hertz/pkg/common/hlog.SetSystemLogger()
  github.com/helloworlde/miwifi-exporter/internal/server.New()
Previous read at 0x... by goroutine 234:
  github.com/cloudwego/hertz/pkg/app/server.(*Hertz).Spin()
```

这一处是**我们自己的代码**：`server.New()` 每次都调 `hlog.SetLogger(...)`，
而它写的是**进程级全局**。于是「A server 正在 Spin（读那个全局 logger）」
与「B server.New 把它改掉」构成竞争。

生产环境只有一个 server 所以看不出来；测试里每个用例都建一个就炸——
而且是**时序依赖** ⇒ 偶发 ⇒ 极易被当成偶发问题放过。

改法：**全局变更属于进程启动，不属于构造函数**。
`hlog.SetLogger` 移到 `main.go` 的 `run()` 里（进程内只做一次），
`server.New` 不再碰它。日志桥接的行为完全不变。

测试：新增 `TestServerCreationDoesNotMutateGlobalLogger`——
并发建 8 个 server（各自 New + Spin），旧实现下**确定性**报出 DATA RACE，
修复后通过。端口分配用「先全部占住再一起释放」，避免并发用例变成
端口冲突的假失败。

## 1.21.5

### 修复：数据竞争（hertz-contrib/requestid 的包级变量）

CI 的 `test (race)` 步骤在 1.21.4 报出 DATA RACE：

```
WARNING: DATA RACE
Write at 0x... by goroutine 35:
  github.com/hertz-contrib/requestid.New.func2()
      requestid@v1.1.0/requestid.go:54
```

那个包在**每个请求**里写一个**包级变量** `headerXRequestID`：

```go
headerXRequestID = string(cfg.headerKey)   // ← 每个请求都写
c.Header(headerXRequestID, rid)            // ← 同一 goroutine 内读
```

并发请求之间因此构成数据竞争。它由 `oekit/middleware/hmw` 引入，
而 `mw.DefaultMiddleware` 与 `mw.MinimalMiddleware` 都含 hmw ⇒ **绕不开**。
上游 v1.1.0 已是最新且无修复版。

这个竞争**时序依赖**：串行请求复现不了（本地 -count=5 跑不出来），
只有 CI 的负载下才偶发 ⇒ 它会**随机地**把 CI 弄红，
而「重跑一次就绿了」很容易被误当成偶发问题。

改法：自己实现 trace_id 中间件（`internal/server/traceid.go`），
中间件栈不再用 `mw.DefaultMiddleware`，改为显式组合：

```go
stack := []app.HandlerFunc{
	traceIDMiddleware(),                                  // 自己实现
	mw.RecoveryMiddleware(),                              // 上游
	mw.ResponseMiddleware(mw.WithSkipPaths(skipPaths...)), // 上游
	mw.AccessLogMiddleware(mw.WithAccessLogSkipPaths(skipPaths...)), // 上游
}
```

行为与 hmw 等价（读客户端 trace_id 头 → 白名单校验 → 生成/透传 →
写响应头 → 注入 Hertz RequestContext 与标准 context），但不碰任何包级变量。
ID 生成仍走 `traceid.NewID`（上游单一真相源）。

⚠ 栈里**必须保留 Recovery**：Hertz 引擎级 recover 仅在 PanicHandler 非 nil 时
挂 defer（`server.New` 不设默认值），netpoll 连接层同样不 recover——
没有 Recovery 的 handler panic 会直接断连甚至带崩进程。

测试：新增 `TestConcurrentRequestsAreRaceFree`（16 个并发请求）——
旧栈下**确定性**报出 DATA RACE，修复后通过；
另加 `TestTraceIDHeaderIsPresent` 兜底「换实现后 trace_id 不能悄悄消失」。

## 1.21.4

### 修复：SCRAPE_TIMEOUT 解析了却从未使用（pull 模式的采集预算）

`SCRAPE_TIMEOUT`（默认 15s）一直被 README 写着「pull 模式单次采集上限」，
排障表里还写着「Prometheus 抓取超时 → 调大 `SCRAPE_TIMEOUT`」——
**而代码从来没读过它**。用户照着调大它，一点用都没有。

实际发生的事：pull 模式整轮采集的 ctx 用的是 `ROUTER_TIMEOUT`（默认 5s）。
于是：

- **整轮采集被 5s 砍断**，比设计意图紧得多；
- **`ENDPOINT_TIMEOUTS=wifi_list=20s` 这类显式放宽在 pull 模式下永远无效**——
  整轮的 ctx 只有 5s，端点再宽也超不出去；
- Prometheus 侧若把 `scrape_timeout` 设成 10s（比 exporter 的预算还短），
  pull 模式必然超时 ⇒ target 判 down ⇒ **MiwifiExporterDown 误报**。

改法：pull 模式的整轮预算改用 `SCRAPE_TIMEOUT`（`ROUTER_TIMEOUT` 仍是
单请求超时，语义不变）。`RouterSpec` 增加 `ScrapeTimeout` 字段承载它。

配套：studio-prod 的 ScrapeConfig 把 `scrape_timeout` 从 10s 提到 25s
（> exporter 的 15s 默认预算，留 10s 余量；仍小于 `scrape_interval` 30s）。
poll 模式不受影响（scrape 只读缓存，毫秒级返回）。

### 告警降噪：端点级告警只在整机还活着时才有意义

实测（2026-11-28 影棚 RP04 的 httpd 卡死）：一台死掉的路由器同时触发
**1 条 `MiwifiRouterUnreachable` + 9 条 `MiwifiEndpointFailing`**，
共 10 条告警说同一件事——真正要处理的那条被淹没了。

三条逐端点的告警（`MiwifiEndpointFailing` / `MiwifiEndpointServingStaleValue` /
`MiwifiEndpointDataStale`）都加上 `and on(host) (miwifi_exporter_router_up == 1)`：

- 整机 dead ⇒ 只剩 `MiwifiRouterUnreachable`（critical）；
- 某个端点坏但整机还活着 ⇒ 端点级告警照常触发（那才是它的价值）。

测试：假路由器延迟 3s，断言整轮预算取 `SCRAPE_TIMEOUT`（15s 时采得到数据）
而不是 `ROUTER_TIMEOUT`（5s 时被砍断）。

## 1.21.3

### 修复：「还没采到」被算成「整轮采集失败」（补 1.21.2）

1.21.2 把 poll 模式首轮兜底采集去掉了，scrape 不再超时；
但真机复测发现 `scrape_total{result="failure"}` 仍在涨——
于是**每次 exporter 重启的启动窗口**都会让
`MiwifiCollectRepeatedFailure`（整轮采集失败）误报一次。

根因是**改错了地方**：

- `Set.Collect`（多路由器场景真正走的路径）**不走** `Collector.Collect`——
  它自己起 goroutine 采集、逐台 `Emit`，自监控指标最后统一 Collect；
- 所以「snap == nil 不计 failure」只改在 `Observe` 里是不够的：
  Set 这条路径上 `snaps[i] == nil` 会走 `MarkUnreachable()`，
  而它**正是**会 `scrape_total{result="failure"}.Inc()` 的那个方法；
- `Observe` 改对了，但被 `MarkUnreachable` 绕过去了。

改法：`Set.Collect` 按「采集 goroutine 有没有跑完」区分两种 nil：

- `done[i] == false`（goroutine 没跑到 defer ⇒ panic 发生在更外层）⇒ **真失败**，
  记 failure（行为不变）；
- `done[i] == true`（Source 返回 nil ⇒ poll 首轮还没采完）⇒ **还没采到**，
  只动 `router_up=0`，不计 failure。新增 `MarkNotReady` 承载这个语义。

「还没采到」的正确表达方式是 `/readyz` 返 503（K8s 不会把流量给它）
与 `router_up=0`（没采到数据），都不需要靠 scrape 路径去够网络。

测试：Set 层面断言首轮未完成时 `scrape_total{result="failure"}` 为 0、
`router_up` 为 0；反向验证（换回 `MarkUnreachable`）该测试确实会红。

## 1.21.2

### 修复（补 1.21.1）：poll 模式首轮兜底采集不该碰网络

1.21.1 给兜底采集加了 3s 预算，**但那个修复不完整**——
真机复测（影棚那台 RP04 的 httpd 仍然卡死）显示 `/metrics` 依然挂满 30s。

根因不在 HTTP 请求，而在**登录锁的排队**：

- 兜底采集要拿 `loginMu` 才能发请求，而 `loginMu` 是普通 `sync.Mutex`，
  **不可被 ctx 取消**；
- 后台轮询正占着这把锁，它要把九个端点的登录尝试**串行**做完
  （实测 45s+）；
- 于是兜底采集在锁上排队——ctx 的 deadline 与预算对它**完全无效**。

于是改回**模式契约本身**：poll 模式的 scrape 路径**完全不发网络请求**。
`PollSource.Collect` 在没有缓存快照时直接返回 nil。

取舍要说清楚：兜底采集解决的是「面板空着」，代价却是「scrape 超时」——
而超时在 Prometheus 那边等于 **target down**，`MiwifiExporterDown`
（「采集机挂了」）会误报。**空着只是少几个点，超时是告警。**

「还没采到」这个状态改由两件事表达，都不需要 scrape 路径去够网络：

- `/readyz` 返 503（K8s 不会把流量给它）；
- `miwifi_exporter_router_up{host}` = 0（没采到数据）。

另修一处语义：`scrape_total{result="failure"}` 过去把「还没采到」也算成
「整轮采集失败」⇒ **每次 exporter 重启的启动窗口都会误报**
`MiwifiCollectRepeatedFailure`。现在「还没采到」（快照为 nil）不计入失败，
只有「采了但一个端点都没成功」才算 failure。

实测（同一台卡死的 RP04）：`/metrics` 从 **30s 超时** 变成 **1.7ms**，
且 `scrape_total{result="failure"}` 保持 0。

测试：假路由器每响应延迟 30s（模拟 httpd 卡死），断言 Collect **不发网络请求**
（耗时 < 1s、返回 nil）；反向验证（改回同步采集）该测试会红。

## 1.21.1

### 修复：poll 模式的首轮兜底采集无视超时，会拖垮 scrape

poll 模式下 `/metrics` 只读内存快照；但**首轮后台采集还没跑完**时，
代码会同步采一次，免得启动窗口里 `/metrics` 空着。

那次同步采集用的是 `context.Background()`——**完全不受任何 deadline 约束**。
真机实测（影棚那台 RP04 的 httpd 卡死）：

- `/metrics` 一直挂到采集自己放弃（45s+）；
- 而 Prometheus 的 `scrape_timeout` 只有 10s；
- 超时即判定 target down ⇒ `up{job="miwifi-exporter"}` 变 0 ⇒
  **MiwifiExporterDown 这条「采集机挂了」的告警误报**；
- 而且每来一次 scrape 就多挂一个 goroutine 与一份连接。

改法：兜底采集**带 3s 预算**，且把传入的 ctx 传下去
（ctx 带着客户端断开信号，预算取「自身预算」与「ctx deadline」中更小的）。
真到采集不完时返回的是**部分快照**，照样比空着强。

3s 的取法：够一台健康路由器在局域网内完成登录 + 几个端点；
又远小于 scrape_timeout（默认 10s），留足余量。

测试：假路由器每响应延迟 30s（模拟 httpd 卡死），断言兜底采集在
预算内返回；反向验证（把预算放大到 60s）该测试确实会红。

## 1.21.0

### 新增：数据新鲜度可观测——「值有多旧」与「最后一次成功采集」

以前「这台路由器的数据陈旧了」只能靠推断：

- `miwifi_exporter_endpoint_stale{endpoint}` 只说「这个值是旧的」；
- `miwifi_exporter_snapshot_age_seconds` 量的是**快照对象**的年龄——
  poll 模式下每轮都新建快照，它永远显示「几秒前更新」。

真机实测（2026-11-27）：影棚的路由器 httpd 卡死**12 小时**，
而 `snapshot_age_seconds` 始终 < 30s——图上看过去数据新鲜得很，
实际上 12 小时没更新过。这就是「看起来新鲜、实际陈旧」的典型误读。

新增两条指标：

| 指标 | 用途 |
|---|---|
| `miwifi_exporter_endpoint_stale_age_seconds{host,endpoint}` | 当前导出的该端点的值有多旧（秒）。刚采到为 0，沿用陈旧值时是上次成功取数距今的时间 |
| `miwifi_exporter_last_success_age_seconds{host}` | 该路由器最后一次成功采集距今多久（秒）。0 = 从未成功采集过 |

两者与旧指标互补：`endpoint_stale` 回答「是不是旧值」，
`endpoint_stale_age_seconds` 回答「旧了多久」；
`last_success_age_seconds` 回答「这台路由器最后一次正常是什么时候」。

`/routers` 端点同步补上 `breakerState`、`lastSuccessAgeSeconds`、
`staleEndpoints` 三个字段——排障时一条 curl 就能拿到，
不用 ssh 去翻容器日志。

### 新增：PromQL 静态校验脚本（并接进 CI）

`deploy/validate-promql.py` 把「对着真实 /metrics 逐条比对指标名与 label 名」
固化成可重复执行的一步：

```bash
# 在线校验（需要能直连采集机）
python3 deploy/validate-promql.py --fetch 10.10.30.71:9001 --fetch 10.10.10.31:9101

# 离线校验（CI 用，靠仓库里的黄金文件）
python3 deploy/validate-promql.py --schema
```

黄金文件 `deploy/testdata/metrics-schema.txt` 是实采的指标 schema，
让 CI 在没有采集机的情况下也能拦住这类静默错误。

### 告警规则新增：MiwifiEndpointDataStale

`miwifi_exporter_endpoint_stale_age_seconds > 3600` 持续 5m。

刻意**不用** `last_success_age_seconds` 单独告警：它与 `router_up == 0`
高度重合（整机采不到数据时两者同时成立），会造出重复告警；
逐端点的年龄才是新增信息——它能区分「整机 down」与「单个端点坏了」。

### Changed

- **「出口物理链路健康」面板改用接口级指标**：改为
  `ikuai_interface_link_state{site=~"$site"}`（ikuai_exporter v1.3.1 新增）。
  原先写的是 `max by (router, interface) (ikuai_interface_link_up{...})`——
  语义对，但要求使用者知道「一个逻辑接口可绑多个物理口」这条规则
  （真机 .71 的 lan1 绑 eth0,eth3,eth4，eth0 未插线但 lan1 正常工作）。
  改用 exporter 直接算好的接口级指标后，PromQL 里不再有聚合修饰符，
  也不会因为写错聚合方式而误报。

  > ⚠ **前提：ikuai_exporter 必须升到 v1.3.1+**。该指标是 v1.3.1 才新增的，
  > v1.3.0 上没有——面板会静默空白（没有任何报错）。
  > 2026-11-28 已把 `.31` 与 `.71` 两台的 ikuai_exporter 升到 v1.3.1；
  > `.71` 的 compose 早已写成 1.3.1 但容器一直跑着 1.3.0（配置改了没应用），
  > 这次一并纠正。

### Added

- **「家庭网络总览」看板补出口侧 WAN 质量与物理链路面板**（7 个，17 → 24）：
  一排 stat（出口 WAN 延迟 / 抖动 / 丢包率、物理链路健康、物理链路速率）
  加两条曲线（WAN 质量趋势、物理链路速率明细）。
  数据源是 ikuai_exporter v1.3.0 新增的
  `ikuai_wan_rtt_ms` / `ikuai_wan_jitter_ms` / `ikuai_wan_drop_rate` 与
  `ikuai_interface_link_up` / `ikuai_interface_speed_mbps`。
  跨设备总览按仓库分工放在本仓，ikuai_exporter 仓只放告警规则。
  看板 24 个面板 32 条 PromQL 全部对着两台采集机的真实 `/metrics`
  （ikuai 9101 + miwifi 9001）校验过可求值，聚合取值也实算核对过。

## 1.20.0

### 升级：oekit 全模块升到最新，并吃到上游改进

| 模块 | 升级前 | 升级后 |
|---|---|---|
| bootstrap | v0.7.0 | **v0.7.15** |
| concurrency | v0.31.0 | **v0.40.0** |
| core | v0.13.5 | **v0.18.0** |
| hertz | v0.11.0 | **v0.14.2** |
| logx | v0.8.12 | **v0.12.1** |
| middleware | v0.14.1 | **v0.23.1** |
| pkg | v0.41.0 | **v0.61.5** |

主代码**零改动**编译通过（唯一的编译期破坏是测试里用到的
`healthz.ResetForTest` 被上游收进包内，改用 `healthz.DeregisterCheck`）。
但升级不是目的——下面每一条都是**因为升级才能做**的事。

#### 熔断状态第一次可观测（concurrency v0.38.0 / v0.40.0）

以前「路由器采不到数据」只有一种表现：一句 `circuit breaker is open` 躺在
错误文本里。它和「路由器回了 404」「stok 失效」在指标上长得一模一样。

上游给熔断器补了结构化钩子（`WithBreakerStateChangeEvent`、
`WithBreakerLabels`）与 `State()` 读取口，于是新增三条指标：

| 指标 | 用途 |
|---|---|
| `miwifi_exporter_breaker_state{host}` | 当前状态：0=closed / 1=open / 2=half-open |
| `miwifi_exporter_breaker_transitions_total{host,from,to}` | 状态迁移累计次数 |
| `miwifi_exporter_scrape_shared_total{host,mode}` | 复用并发中采集结果的 scrape 次数 |

熔断器还挂上了 `host` 维度标签——此前所有路由器的熔断器都叫同一个名字
`miwifi-router`，两台同时熔断时指标无法归因。

「这次 scrape 复用了并发中的那一轮」此前只能靠耗时猜：
上游 concurrency#18 补的 `DoShared` 把它变成了一个可以计数的确定事实。

#### 熔断打开时不再空烧重试（concurrency v0.40.0）

上游把「开闸错误默认不可重试」收进了**默认** Classifier
（`Classifier` 哨兵优先于状态码）。而本项目用的是**自定义**
`IsRetryable`——上游的修正不会自动覆盖到我们身上，所以自己补上了：

熔断打开后每次尝试都立刻拿到 `ErrCircuitOpen`，走完整个退避序列也等不到
路由器恢复。改前一轮采集要白等 0.6s 退避，改后立刻返回。

#### 关停期探针立刻失败（bootstrap v0.7.x）

新增 `internal/shutdown` 包，关停序列一开始就把探针标记为已关闭：
`/healthz` 与 `/readyz` 立刻返 503，让上游（K8s Service / 反向代理）
先把这个实例从流量里摘掉，再慢慢收尾——不再有「还在接流量但已经在关停」的窗口。

资源**注册顺序**是关键：lifecycle 的 closer 按注册顺序关闭，
这个钩子必须排在 HTTP server 之前。

#### 探活路径走上游单源（middleware v0.18+）

豁免路径不再自己抄一份，改用 `mw.InfraPaths()`（上游把可变切片收口成了
返回独立副本的函数）。上游新增标准路径时不必再手工同步。

#### errors 包与日志字段名收口（pkg v0.61.5 / logx）

- `pkg/errors.New` 补齐（正是本项目在 oekit/pkg#8 里提的需求）：
  哨兵错误不必再「标准库 errors + oekit errors」双 import。
- `logx.ErrKey` 收口错误字段名：日志里的 `"err"` 改成常量，
  不再各处各写字符串字面量。

### 新增：家庭网络总览 dashboard

`deploy/grafana/home-network-dashboard.json`（17 个面板）把 **iKuai（出口路由）**
与 **MiWiFi（内网路由）** 两套 exporter 的指标放到同一屏——它们是同一张网的
两个视角，分开看不如一屏。导出侧用 `ikuai_*`，内网侧用 `miwifi_*`，
并把两侧的 CPU/内存、在线设备数、exporter 自身内存放在一起对照。

所有面板引用的指标名与 label 名都对着线上真实 `/metrics` 校验过。

---

> **1.20.0 是当前最新版本**。它把 oekit 全模块升到最新并吃到上游改进
> （熔断状态可观测、并发折叠可计数、关停期探针立刻失败），
> 同时带上一直挂在 Unreleased 的家庭网络总览 dashboard。
> 1.19.5 补的 exporter 运行时指标、1.19.3/1.19.4 补的**可观测性**
> （端点停采状态、故障日志降噪、运行期差异巡检）、1.19.2 修的「静默假零」
> 与 1.19.0 的**破坏性变更**（一批聚合指标改为「有条件导出」）仍然适用。

---

## 1.19.5

### 新增：exporter 自身的运行时指标（3 条）

以前 exporter 自己的内存与 goroutine 状态**完全不可见**——`/metrics` 里一个
`go_*`/`process_*` 序列都没有。于是「内存是不是在涨」「goroutine 是不是
在堆积」只能 ssh 上机器看，而排查采集机的人未必有那台机器的 ssh。

新增三条：

| 指标 | 用途 |
|---|---|
| `miwifi_exporter_goroutines` | goroutine 堆积（poll 模式每轮起十个端点 goroutine） |
| `miwifi_exporter_heap_inuse_bytes` | 堆内占用上涨 = 疑似内存泄漏 |
| `miwifi_exporter_memory_sys_bytes` | 向系统申请的总量 |

**刻意不注册 client_golang 那套完整的 Go collector**：它会带进
`go_*` / `process_*` 几十条与路由器无关的序列，污染小型 Prometheus 的存储
（`main.go` 里本来就记了这个取舍）。这里只留能回答上面两个问题的最小集合。

### dashboard 风格与 ikuai_exporter 对齐

新写的 dashboard 之前是英文标题 + query 变量，与仓库里已有的
`ikuai-dashboard.json`（中文标题 + adhoc `Filters` 变量）不是一套风格，
两套并排看很别扭。现在统一成 ikuai 那套：中文标题、adhoc `Filters`
变量、schemaVersion 38，并补上 exporter 自身的内存面板（17 个面板）。

---

## 1.19.4

### 新增：运行期端点集合差异巡检

1.19.3 把端点集合差异按成因分了级，但只在**启动那一刻**报一次。

问题在于：「固件不提供」「连续失败被停采」这类结论要等第一轮采集后才成立
——启动那一刻 profile 里还没有任何停采记录，于是这两类差异**永远不会被
记录下来**。真机表现：固件差异（Home-GFW 缺 newstatus）在启动日志里
根本看不到，只有配置差异（Home-GFW 排除 pppoe_status）被打了出来。

现在 `Set` 每分钟巡检一次端点集合差异，只在**变化**时记录日志：

- 新的差异出现 → 按成因分级记录（固件能力差异记 INFO，配置/故障差异记 WARN）
- 差异没有变化 → 不记录（差异是稳态，每分钟报一遍同样的内容纯属噪音）
- 差异消失 → 不记录（恢复由各端点自己的「采集已恢复」表达）

差异指纹对顺序不敏感、对**成因**敏感：同样的端点、同样的机器，
只是停采原因从「固件不提供」变成「配置排除」，也会被当成变化报出来。

---

## 1.19.3

一次「线上看不到问题」的巡检驱动的小版本改进。

### 新增：`miwifi_exporter_endpoint_disabled` 指标

**问题**：端点被停采后，`endpoint_errors_total` **永远是 0**——因为端点
已经不在采集轮次里，失败计数根本没机会递增。实测：`.31` 上
`device_list` 每轮都 404，容器跑了 2 小时，`endpoint_errors_total` 仍是 0。

于是「某个端点已经坏了」这件事在 Prometheus 里**无迹可寻**：
`endpoint_up=0` 只说明「没在采」，而「没在采」有两种完全不同的原因：

| supported | disabled | 含义 |
|---|---|---|
| 1 | 0 | 正常在采 |
| 0 | 0 | profile 压根不支持（这台固件就没有，正常） |
| 0 | 1 | **曾支持但已停采（需要关注）** |

新指标带一个 `reason` 标签说明停采原因：
`not_supported`（固件不提供）、`repeated_failure`（连续失败）、
`config`（配置排除）、空（未停采）。这让告警能只对
`repeated_failure` 报警，而不去打扰固件事实和人为配置。

### 故障日志降噪 + 恢复日志

**问题**：一台路由器长期不可达时，每一轮都产生一条内容完全相同的
「采集部分失败」WARN。实测 `.71` 上最近 1 小时 **132 行**日志，
每行还把七个端点名重复一遍；而故障恢复时**一条日志都没有**——
排查的人无法确认链路是否已经恢复。

现在：

- 同质失败按 5 分钟窗口聚合成一条，失败**形态变化**时立刻再打一条
- 恢复时补一条 `采集已恢复`（带持续时长与已停采端点清单）
- WARN 里带上 `持续` 字段，直接看得出「坏了多久」

### 跨台端点集合差异按成因分类

端点集合不一样有三种成因，处置方式完全不同：

| 成因 | 示例 | 该不该告警 |
|---|---|---|
| 配置差异 | 一台用 `no-scan`、一台用 `default` | 该（改配置） |
| 固件差异 | 这台固件不提供 `newstatus` | **不该**（事实） |
| 故障差异 | 端点连续失败被停采 | 该（修机器） |

早先它们混在一起报 WARN，还建议「统一 profile」——而异构机型下
集合完全一致根本做不到（实测 Home-GFW 的 R3P 不提供 `newstatus`/
`pppoe_status`，Home-RA70 的 RA70 两者都有），强行统一的唯一办法
是把真实存在的数据也排掉。现在固件差异降为 INFO，
另两类仍报 WARN。

### `schemaAligned` 语义调整

该字段过去表示「与第一台的端点集合**完全一致**」，在异构机型下恒为
false，于是「两台口径不同」被当成缺陷反复提示，而它其实是事实。

现在它表达的是「**跨台对比时这台会不会少东西**」：只看「少了」，
不看「多了」。多采几个端点是能力差异，不是问题。

同时 `/routers` 新增 `schemaDiff` 字段，列出差异端点**及原因**。

### 新增：`deploy/` 运维资产

| 文件 | 内容 |
|---|---|
| `deploy/prometheus/miwifi-alerts.yaml` | 7 条告警规则，全部基于自监控指标 |
| `deploy/grafana/miwifi-dashboard.json` | 16 个面板的 dashboard（可直接导入） |
| `deploy/README.md` | 怎么用、规则清单、排查入口 |

以前两台采集机是「靠人肉看 `/metrics`」的——仓库里一个告警规则、
一个 dashboard 都没有。现在补上了。

---

## 1.19.2

一次真机事故驱动的小版本修复。起因：2026-11-14 在 `10.10.10.31` 上，
另一个 exporter 实例登录顶掉了路由器的 admin 会话（小米路由器**只允许
一个 admin 会话**），线上实例的 stok 随即失效，于是 **144 条设备级序列
静默消失**——`/metrics` 仍然 200，指标变少，没有任何报错。

### 修复：HTTP 200 + code:401 被当成成功采集（P0）

小米路由器 stok 失效时**不**回 401/403，而是回 **HTTP 200 +
`{"code":401,"msg":"Invalid token"}`**（RA70 固件 1.0.140、R3P 固件
2.16.29 实测一致）。过去 `request()` 只看 HTTP 状态码，这个响应被当成
一次成功采集：

| 现象 | 原因 |
|---|---|
| `mac` / `sn` / `platform` / `version` 变空串 | 载荷解成全零结构 |
| `uptime` 变 0 | 同上 |
| 设备级序列整片消失 | 同上 |
| 端点被记成「成功」 | 状态码是 200 |
| **永远不重新登录** | 自愈只认 401/403 |

现在响应体里的 `code` 会被识别：401/403 归一成 `ErrStokInvalid`，正好
落进 `call()` 已有的「换新 stok 再试一次」自愈路径——那条路径本来就该
接住这种情况，只是过去永远等不到触发条件。其余非 0 code 归一成
`ErrAPIError`。

**副作用**：stok 失效后指标会**短暂断档**，而不是继续导出一批假 0。
这是有意的——假 0 比断档危险。

### 修复：不再对必然失败的请求重试（P0）

`ErrEndpointMissing`（404/501）、`ErrStokInvalid`、`ErrAPIError`
不再走通用重试。过去 404 会走满 3 次尝试 + 200/400ms 退避，白白多打
两次请求、多等 0.6s，而且与「404 一次就确定」的处置相矛盾；stok 失效
则是拿同一个已失效的 stok 撞 3 次墙。

### 修复：按端点分配的超时预算真正生效（P0）

`http.Client.Timeout`（`ROUTER_TIMEOUT`，默认 5s）是客户端级兜底，会把
按端点分配的预算（profile 内置的 `wifi_list=20s`、用户覆盖的
`lan_info=8s`）统统压回同一个值——「按端点给不同超时」在实现上等于
没做。现在去掉客户端级 Timeout，每条请求的 deadline 由 `request()` 里的
ctx 提供，端点级预算按预期生效。

### 性能：每轮采集的固定开销下降（P2）

| 项 | 改前 | 改后 |
|---|---|---|
| 端点表 | 每轮重建 10 结构体 + 30 闭包 | 构造期建一次 |
| `lastGood` 存值 | 存指向整份快照的指针 | 存值 |
| `wan_info` 解析 | 反序列化 → 再序列化 → 再反序列化 | `json.RawMessage` 直取 |
| 超时预算定位 | 每次遍历 10 项反查表 | O(1) 映射 |

基准（`BenchmarkFetchAll`，Apple M4，10 端点）：allocs/op 1294 → 1147
（-11.3%），B/op 129678 → 122245（-5.7%），延迟持平（该基准被 20ms 的
模拟端点延迟主导）。真正的收益在失败路径上：404 与 stok 失效每轮少打
2 次请求、少等 0.6s。

### 测试：假路由器对齐真机（P1）

`internal/testutil/fakerouter.go` 过去把 stok 失效建模成 403，于是整个
测试套件**从没跑过真机的真实形态**——这正是上面那个 P0 缺陷能在测试全绿
的情况下溜进线上的原因。现在默认回 200 + `{"code":401}`（真机形态），
`SetStokFailureStatus(403)` 可切回旧形态。

新增测试：`internal/router/apierror_test.go`（信封识别、前缀预判、空载荷
兜底）、`internal/router/resilience_test.go`（200+code:401 自愈且每端点
增量 ≤2 次请求、403 形态仍自愈、404 只请求 1 次、错误信封不算成功、
端点级超时不被客户端级压死）。

---

## 1.19.1

依赖升级：oekit 全模块 `pkg v0.13.0 -> v0.41.0`，无代码改动。

同机并排对比确认**无回归**：`10.10.10.31` 上 1.19.0 与 1.19.1 的
`/metrics` 序列数完全一致（317 vs 317）。

---

## ⚠️ 1.19.0 含破坏性变更

起因是一次真机巡检：对比 `10.10.30.71`（两台）与 `10.10.10.31`（一台）的
`/metrics`，发现后者的 42 个指标族里有 **9 个族一条序列都没有**，
另外几个族被稳定导出成 **0**——而那些 0 与「真的没有」完全无法分辨。

### 假零：端点不可用时不再导出 0

`router.Snapshot.Usable()` 统一了判定：**端点被 profile 跳过、或本轮失败
且没有陈旧值可沿用时，它的下游指标一条都不发**。

真机（10.10.10.31，采 R3P @10.10.10.249）上受影响的：

| 指标 | 来源端点 | 修复前 | 修复后 |
|---|---|---|---|
| `wifi_sta_count`（3 条 band） | `newstatus` | 恒 `0` | 不导出 |
| `mesh_cap_count` / `mesh_re_count` | `newstatus` | 恒 `0` | 不导出 |
| `device_wifi_quality` | `device_list` | 恒 `0` | 不导出 |
| `device_connection_type` / `device_pcontrol` | `device_list` | 恒 `0` | 不导出 |
| `neighbor_wifi_count` | `wifi_list` | 恒 `0` | 不导出 |
| `lan_port_link` / `lan_uptime` | `lan_info` | 恒 `0` | 不导出 |
| `wan_link_status` / `wan_negotiation_speed` / `wan_info` | `pppoe_status` | 恒 `0` / 空 | 不导出 |

**为什么是破坏性的**：跨台对比面板里，`sum(miwifi_wifi_sta_count)` 之类的
聚合查询会突然少掉一台机器的贡献，且不留任何痕迹。

**怎么区分「真的没有」和「没采到」**：用
`miwifi_exporter_endpoint_supported{endpoint="…"}`，值为 0 就是没采到。

**什么没变**：端点失败但有上次成功值时（`endpoint_stale=1`）**仍然导出**，
陈旧值好过让 `rate()` 断档，行为与 1.18.0 一致。

### `count_*_without_mash` 不再谎报 0

`Status.Count` 的两个 `*_without_mash` 字段从 `int` 改成 `*int`。

实测 R3P（固件 2.16.29）的 `/api/misystem/status` **只带 `all` 与 `online`**，
没有这两个字段。写成 `int` 的话 encoding/json 会把它们留成零值并原样导出，
于是同一台机器上同时出现：

```
miwifi_count_all{host="Home-GFW"}              104
miwifi_count_all_without_mash{host="Home-GFW"}  0   ← 固件压根没报这个字段
```

后者会被读成「除 Mesh 外 0 台设备」，与前者直接矛盾，且没有任何办法从指标
本身分辨真假。现在字段缺失就不发序列。

### `wan_info` 推翻 1.18.0 的「刻意不动」

1.18.0 把 `wan_info{wan_ip="",gateway="",dns=""}` 归入「聚合指标恒定存在」
并明确保留，理由是「`wan_link_status` 已完整表达 WAN 通断」。**这个理由
本身站不住**：空地址的 `wan_info` 与同一版本删掉的 `ipv4{ipv4=""}` 是同一类
空占位记录。现在地址/网关/DNS 全空时不再导出。

「WAN 没连」这个事实没有因此丢失——它由 `wan_link_status=0` 表达，
`wan_info` 本就不该承担这个语义。

### 新增：重复失败降级

停问端点的依据从「只有 404/501」扩展到两条：

1. HTTP 404 / 501——一次就确定。
2. **连续 5 轮吐出逐字相同的非超时错误**——`profile.RepeatedFailureThreshold`。

第 2 条来自一次真机排查：`10.10.10.31` 上 `pppoe_status` 反复失败但不是 404，
自适应探测永远不收敛，`scrape_total{result="partial"}` 只增不减（实测 10 次
采集 0 次 success），而 `endpoint_supported` 始终说 1。

**判据是错误文本完全相同，不是失败次数**——这是安全阀。超时与
**熔断打开**都被显式排除：wifi_list 触发 WiFi 扫描会阻塞整机并打开熔断，
随后九个健康端点轮流拿到逐字相同的 `circuit breaker is open`，不排除的话
扫描一次就会把整台路由器的端点全部停问（`RecordResult` 注释里警告的那场事故，
换了个入口重来一遍）。

被停问的端点仍按 30 分钟复探，固件升级后新长出来的接口不会被永久忘掉。

### 新增：`/routers` 暴露 `endpointErrors`

```bash
curl -s http://10.10.10.31:9001/routers | jq '.[] | {host, endpointErrors}'
```

指标能告诉你「哪个端点挂了」，但说不出**为什么挂**——而失败原因此前只出现在
容器日志里，排查的人却未必有那台机器的 ssh。挂到 HTTP 上之后一条 curl 就能拿到。

### 修复：配置里的 `excludeEndpoints` 会在 30 分钟后被静默撤销

这是本次真机部署时才暴露出来的 bug，也是本次排查里**最隐蔽的一个**。

R3P 的 compose 里明明写着：

```json
{"ip":"10.10.10.249","host":"Home-GFW","profile":"no-scan","excludeEndpoints":["pppoe_status"]}
```

启动日志也确实打了「按配置排除端点 endpoints=[pppoe_status]」，
`/routers` 第一次也显示它已被跳过。**一切看上去都对。**

但 4.5 小时后的容器日志里：

```
[INFO] 重新探测此前判定为不存在的端点 endpoints=[device_list newstatus pppoe_status]
[WARN] pppoe_status … status=500 body=Internal Server Error
```

**根因**：`Disable()` 有两种来源，却共用同一份状态——

- 探测判定「这台固件没有这个接口」→ 应该复探（固件升级后接口可能回来）
- 配置显式排除 → **是用户的明确意志，不该被任何自动机制推翻**

`RecheckDue()` 无差别地把两者一起放回探测名单。于是配置排除在 30 分钟后
失效，`pppoe_status` 重新开始每轮报错，`scrape_total{result="partial"}`
只增不减——而配置文件里那行字从头到尾没变过，**配置形同虚设且毫无提示**。

**修复**：新增 `Instance.Pin()`，`RetryDisabled` 跳过被钉死的端点。
配置排除经由 `router.New` 的 `ExcludeEndpoints` 走 `Pin`，永久生效；
探测结论仍走 `Disable`，保留 30 分钟复探。解除钉死只需重启进程。

### 顺带确认：真实错误是 500，不是 404

```
status=500 body=Internal Server Error
```

`pppoe_status` 在这台 R3P 上是 500，而 `device_list` / `newstatus` 才是 404。
上面那条「连续 5 轮相同错误降级」正好命中——错误文本逐字相同
（`路由器返回非 2xx: … status=500 body=Internal Server Error [pppoe_status]`），
第 5 轮自动停问。两条机制叠加，这个端点现在无论如何都收敛了。

---

## ⚠️ 1.18.0 含破坏性变更

**没有实体就没有序列**——这句话此前只写在 README 里，这次真的落到了代码上。

### 哪些序列会消失

真机（10.10.30.71，同时采 `192.168.31.1` 与 `10.10.30.248`）上实测会消失的：

```
miwifi_ipv4{host="…",ipv4=""}                 ← 10.10.30.248 的空占位记录
miwifi_ipv4_mask{host="…",ipv4=""}             ← 同上，且值 0 会被读成 /0
miwifi_device_upload_traffic{mac="",device_name="Others",ip="",is_ap=""}
miwifi_device_download_traffic{mac="",device_name="Others",ip="",is_ap=""}
```

涉及指标：`ipv4`、`ipv4_mask`、`ipv6`、`device_upload_traffic`、
`device_download_traffic`、`device_wifi_quality`、`device_connection_type`、
`device_pcontrol`、`wifi_device_signal`、`neighbor_wifi_rssi`。

### 为什么是破坏性的

上面每一条都是**空标签序列**——所有标签为空，没有任何东西可以用来定位它。
它们不携带信息，却会稳定占住一条时间序列，并且在 `sum by (mac)` / `sum by (ipv4)`
这类查询里混进一个空桶。留着比缺一条更难排查：`count(miwifi_device_upload_traffic)`
会把它们算成「一台设备」。

### 什么没有变

- **指标名、标签集合、取值语义全部没动**，没有任何 PromQL 会因此写错。
- **有身份的设备一条都没少。** MAC 有效但查不到 IP 的终端仍然导出，
  `ip=""` 是在诚实地说「IP 未知」，不是「这台机器不存在」。
- 只影响恰好在查「空标签序列」的查询——这类查询本来就没有意义。

### 排查

升级后若某条查询结果变少，先确认它是不是在数「空 mac / 空 ipv4 的序列」。
要按设备维度查，请用 `mac` 或 `device_name` 匹配，别用 `ipv4 != ""` 这类条件。

### `ipv4_mask` 不再谎报 /0

子网掩码解析不出来时，旧代码只 Warn 然后照样 `emit(0)`。0 会被读成 `/0` 网段——
一个根本不存在的巨大网段。现在该序列直接不发。

`subnetMaskToLen` 本身也修了一处：`net.IPMask.Size()` 对非连续掩码
（如 `255.0.255.0`）返回 `(0, 0)` **且不报错**，旧代码的 `ones, _ :=`
把这类掩码也当成了 0。现在反查 `net.CIDRMask(ones, 32)` 确认是规范化形式。

### `wan_info` 刻意不动

`wan_info{wan_ip="",gateway="",dns=""}` 同样是空标签序列，但**保持原样**：
README 已把它归入「聚合指标恒定存在，取不到也发 0」这一类，且
`wan_link_status{host}`（2 = 已连接）已经完整表达了「WAN 通不通」。
为了少数几台 WAN 异常的机器去掉一条承诺过的序列，不划算。

### 其他

- 修 `make build-all`：`GOARCH=armv7` 不是合法取值，该目标此前必然失败。
  改为 `GOARCH=arm GOARM=7`。
- 新增 `deploy/arm64-local.Dockerfile`：无 Go 环境的 ARM 设备（如树莓派）
  可用它把交叉编译好的二进制打成镜像，不必推 registry。

---

## ⚠️ 1.17.0 含破坏性变更

**升级前请先读完这一节。**

### 全部指标新增 `host` 标签

v1.16.0 只有一半指标带 `host`：

| 已有 `host` | 没有 `host` |
|---|---|
| `cpu_*` `memory_*` `count_*` `uptime` `wan_*` `lan_*` `wifi_sta_count` `mesh_*` | `platform` `version` `sn` `mac` `ipv4*` `ipv6` `device_*` `wifi_detail` `wifi_device_signal` `neighbor_wifi_*` |

**影响哪些查询**

| 查询写法 | 影响 |
|---|---|
| `miwifi_cpu_cores` | 不受影响 |
| `sum(miwifi_device_upload_traffic)` | 不受影响 |
| `miwifi_platform{platform="RB03"}` | 不受影响（没写 host 的匹配器照常匹配） |
| `miwifi_device_upload_traffic{ip="x",mac="y",device_name="z",is_ap="0"}` | **失配**，需补 `host="…"` |
| `sum by (host) (...)` | 新增能力：跨路由器聚合 |

**为什么必须改**：多路由器场景下，没有 `host` 的那半边会与另一台路由器的同名序列
真的撞车，Prometheus 在 Gather 阶段直接报 `duplicate metrics`。不补 `host`，
多路由器功能无法实现——这不是取舍，是前提。

**怎么排查**：升级后若某条查询返回空，先确认它是不是写全了标签集；若是，
补上 `host` 即可。指标名本身一个都没改。

---

## 1.17.1

补丁版本：依赖升级 + 内部优化，**指标集合与取值语义零变化**，升级无需改查询。

### 变更

- **升级 oekit 全家桶**：`concurrency` v0.6→v0.12、`pkg` v0.11→v0.13、
  `hertz` v0.5.10→v0.6.4、`middleware` v0.7→v0.9、`logx` v0.6→v0.7、
  `core` v0.7→v0.8、`bootstrap` v0.6.0→v0.6.2。顺带清掉 Dependabot 报的
  protobuf / x/sys 两个漏洞。
- **修复 `routers[].host` 从未被校验**：`ValidateRouterHost` 只作用于单路由器的
  `ROUTER_HOST`，而多机模式下那个字段根本不用。于是带引号/空格的 host 能一路
  通过校验并进到 Prometheus 标签里。现在逐台校验。
- **日志聚合同一原因去重**：路由器宕机时九个端点的错误文本完全一样，
  拼起来单行 1.4KB、九遍重复同一句话。现在按错误归并（实测降到 493 字节），
  逐端点详情降级到 `LOG_LEVEL=debug`。
- **新增并发压力测试**：stok 持续剧变下的 48 路并发采集、goroutine 泄漏、
  ctx 取消不阻塞三个场景。此前 `-race` 只在正常路径上跑过。

### 指标语义修正：`router_up`

`router_up{host}` 的含义从「所有端点都成功」改为「**这台路由器我们采到数据了吗**」。

真机上踩到的：一台 R3P 老机器不支持 `pppoe_status`，于是 7 个端点里 1 个失败
就把整台判成不可达，`router_up` 恒为 0、告警一直误报——而那台的数据完全正常。

端点级健康本来就有 `endpoint_up{host,endpoint}` 表达，不必再叠一层到整机指标上。

- `router_up == 0` 现在**只**在「一个端点都没采到」时出现
- `scrape_total{result="success"|"partial"}` 仍按严格口径分档，供排障使用

**如果你在 1.17.0/1.17.1 上配过 `router_up == 0` 告警，升级后触发会明显变少**
——那是因为之前在误报。

### 内部简化（无行为变化）

- `middleware` v0.8.0 起 `StackConfig.SkipPaths` 已贯通 Response，
  `server.go` 里手搓的整条中间件栈换回标准一键栈。
- `logx.ParseLogLevel` 改返回 `(Level, error)`，改用 `ParseLogLevelOr`
  并在解析失败时补一条 WARN。
- `concurrency.Flight.DoShared` 用于区分「真采集」与「复用并发结果」。
- `core.ApplyEnvOverlay` 替掉手写的 env 覆盖合并。

### 部署

新增 `docker-compose.multi.yml`：**一个进程采多台**的推荐写法，
省一半内存、日志只有一份、`/routers` 一屏看全。代价是只暴露一个端口，
Prometheus 需合成单个 target，跨路由器聚合改用 `sum by (host)`。

---

## 1.17.0

基于 [oekit](https://oekit.github.io/) 模块矩阵整体重写：日志、配置、并发控制、
HTTP 服务、生命周期全部换成 oekit 组件，并新增多路由器与固件适配能力。
版本号沿用上游 1.x 发布线（上游最后一个是 1.16.0），本 fork 从 1.17.0 继续。

> 关于为什么破坏性变更仍用小版本号：这是 fork 的版本策略选择，
> 上游并不发这个版本，因此不存在与上游发布线的冲突。若你更倾向用大版本
> 表达破坏性变更，可自行改为 `2.0.0`——只需改 `VERSION`、
> `Chart.yaml` 的 `appVersion` 与本文件的标题。

### 破坏性变更

#### 所有指标都增加了 `host` 标签

v1 只有一半指标带 `host`：

| 已有 `host` | 没有 `host` |
|---|---|
| `cpu_*` `memory_*` `count_*` `uptime` `wan_*` `lan_*` `wifi_sta_count` `mesh_*` | `platform` `version` `sn` `mac` `ipv4*` `ipv6` `device_*` `wifi_detail` `wifi_device_signal` `neighbor_wifi_*` |

**为什么必须改**：多路由器场景下，没有 `host` 的那半边会与另一台路由器的同名
序列真的撞车，Prometheus 在 Gather 阶段直接报错：

```
collected metric "miwifi_platform" {…} was collected before with
the same name and label values
```

不补 `host`，多路由器功能无法实现。这不是取舍，是前提。

**影响面**

| 查询写法 | 影响 |
|---|---|
| `miwifi_cpu_cores` | 不受影响 |
| `sum(miwifi_device_upload_traffic)` | 不受影响 |
| `miwifi_platform{platform="RB03"}` | 不受影响（没写 host 的匹配器照常匹配） |
| `miwifi_device_upload_traffic{ip="x",mac="y",device_name="z",is_ap="0"}` | **失配**，需补 `host="…"` |
| `sum by (host) (...)` | 新增能力：跨路由器聚合 |

**迁移**：只需给「写死完整标签集」的查询补上 `host`。绝大多数 PromQL 不受影响。

指标名本身一个都没改。

### 新增

- **多路由器支持**：一个 exporter 采 N 台，各台独立登录 / profile / 熔断 / 超时。
  三种配置写法：`routers` 数组、`ROUTERS` 环境变量（JSON）、旧的单台字段。
- **固件 profile 适配**（`internal/profile`）：把「随型号/固件版本而变」的部分
  （端点可用性、口令散列、登录页解析、频段映射）从采集逻辑里摘出来。
  内置 `auto` / `default` / `minimal` / `no-scan` / `no-xqnetwork`。
- **`no-scan` profile**（推荐）：摘掉会触发 WiFi 扫描的 `wifi_list`。
  真机实测该端点要 13–14s，且扫描期间路由器阻塞其余全部 LuCI 请求，
  导致另外九个端点跟着一起超时。摘掉后 9/9 端点可用、抓取从 5s 降到 1–3s。
- **`/routers` 调试端点** + 首页状态表：逐台查看 profile、启用的端点、
  被跳过的端点、超时次数、schema 是否对齐。
- **`/livez` `/readyz` `/healthz`** 探针（v1 只有 `/`）。
- **exporter 自监控指标族**（`<ns>_exporter_*`）：`router_up{host}`、
  `endpoint_up{host,endpoint}`、`endpoint_stale`、`endpoint_supported`、
  `scrape_duration_seconds`、`snapshot_age_seconds` 等。
- **poll 模式**：后台周期采集，`/metrics` 只读内存快照（微秒级返回）。
- **`ENDPOINT_TIMEOUTS` / `EXCLUDE_ENDPOINTS` / `ROUTER_PROFILE`** 逃生口。
- 配置文件支持时长字符串：`"routerTimeout": "8s"`。
- GitHub Actions：`main`/`v*` 推送时构建 amd64/arm64/arm-v7 镜像并做真实冒烟。

### 修复

| 问题 | v1 行为 |
|---|---|
| **启动日志打印明文密码** | `log.Println("密码: ", …)` —— 日志一外泄等于公开路由器后台 |
| **stok 只在启动时取一次** | 路由器一重启，exporter 永久输出垃圾数据且无人知晓 |
| **token 失效会杀掉进程** | 重登失败走 `log.Fatalf` → `os.Exit(1)` |
| **十次串行请求** | 一次 scrape = 十个 RTT 之和；现并发，约等于最慢那个 |
| **无超时** | `http.Client{}` 零值超时，路由器挂了就永久挂住 |
| **正则结果直接取下标** | 固件改版即 `index out of range` panic |
| **近半数指标 HELP 为空** | `# HELP xxx` 后空白 |
| **无健康检查 / 无优雅关停** | K8s 探针打 `/`；`log.Fatal(ListenAndServe)` |
| **零测试** | 现 12 个测试文件、覆盖率 76.8%，含 `-race` |
| **抓取超时不停止** | Prometheus 断开后仍会把十个接口跑完 |

### 行为变更（非破坏）

- **告警日志聚合为一行**。v1 十个端点各打一条 WARN，路由器宕机时一昼夜两万行；
  现在每轮一行，逐端点错误都在里面（`LOG_LEVEL=debug` 可看明细）。
- **超时不再触发端点停问**。曾实现「连续 3 次超时就停问」，真机验证发现它是错的：
  超时无法区分「这个端点坏了」与「路由器被别的端点堵住了」，
  实测 8 次抓取里误杀了 7 个健康端点。现在只认 404/501。
- **聚合类指标恒定存在**。跨台对比面板默认引用它们，取不到就发 0，
  不再因为某台没数据就整条消失（`wan_negotiation_speed` 是因此修的）。

### 依赖

`github.com/oekit/{logx, pkg, concurrency, core, bootstrap, middleware, hertz}`，
Go ≥ 1.26。
