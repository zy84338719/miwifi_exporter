package server

import (
	"context"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/oekit/tracing/traceid"
)

// TraceIDHeader 是 trace_id 的请求/响应头名称。
//
// 取自 oekit/tracing/traceid 的 HeaderKey（"X-Trace-Id"）——
// 上游是单一真相源，这里直接引用它的常量，不另抄一份字面量。
const TraceIDHeader = traceid.HeaderKey

// traceIDMiddleware 生成/透传 trace_id，并注入 Hertz RequestContext 与标准 context。
//
// ## 为什么不用 oekit/middleware/hmw
//
// hmw 内部用 hertz-contrib/requestid 承载请求头透传，而那个包（v1.1.0，已是最新、
// 且无修复版）在**每个请求**里写一个**包级变量**：
//
//	headerXRequestID = string(cfg.headerKey)   // ← 每个请求都写
//	c.Header(headerXRequestID, rid)            // ← 同一 goroutine 内读
//
// 并发请求之间因此构成数据竞争。CI 的 `-race` 在 2026-11-28（v1.21.4）报了出来：
// "WARNING: DATA RACE ... requestid.New.func2 ... requestid.go:54"。
//
// 这个竞争**时序依赖**：串行请求复现不了（本地 -count=5 跑不出来），
// 只有 CI 的负载下才偶发——所以它会**随机地**把 CI 弄红，
// 而且「重跑一次就绿了」会被误当成偶发问题。
//
// ## 这里的行为与 hmw 等价
//
//   - 读客户端传入的 trace_id 头；缺失或不合规则生成新的；
//   - 写入响应头（客户端可据此关联访问日志）；
//   - 注入 Hertz RequestContext（c.Set）与标准 context（traceid.ContextWith）；
//   - **不碰任何包级变量** ⇒ 没有竞争。
//
// ID 生成走 traceid.NewID（上游单一真相源，12 位纯十六进制）。
func traceIDMiddleware() app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		rid := c.Request.Header.Get(traceid.HeaderKey)
		if !validTraceID(rid) {
			rid = traceid.NewID()
		}
		c.Header(traceid.HeaderKey, rid)
		c.Set(traceid.Key, rid)
		ctx = traceid.ContextWith(ctx, rid)
		c.Next(ctx)
	}
}

// validTraceID 校验客户端传入的 trace_id。
//
// 白名单：非空、长度 ≤ 64、字符集仅 [0-9a-zA-Z-]。
//
// 越界值被**静默丢弃并重新生成**：
//
//   - 日志注入（换行、控制字符进访问日志）；
//   - ID 伪造关联（客户端拿别人的 trace_id 把自己的请求挂到别人的链路上）。
//
// 口径与 oekit/middleware/hmw 的 validTraceID 一致（那里是未导出函数）。
func validTraceID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '-':
		default:
			return false
		}
	}
	return true
}
