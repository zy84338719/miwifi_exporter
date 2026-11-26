// Package shutdown 提供 exporter 关停序列中的钩子。
//
// 单独成包只有一个原因：healthz 的注册表是包级单例，
// MarkClosed 之后**无法复位**——把它的测试放进独立包（独立测试二进制），
// 才不会让别的测试进程里的探针永久变成不健康。
package shutdown

import (
	"context"

	"github.com/oekit/bootstrap/healthz"
)

// MarkHealthzClosed 把健康探针标记为「已关闭」。
//
// 关停一开始就该让 /healthz 与 /readyz 立刻返回 503：让上游（K8s Service、
// 反向代理、负载均衡）先把这个实例从流量里摘掉，再慢慢收尾——
// 否则会出现「还在接流量但已经在关停」的窗口，
// 被打断的请求会以「连接被重置」的形式暴露给调用方。
//
// 底层是 upstream bootstrap/healthz 的包级注册表（MarkClosed 后不可复位）。
func MarkHealthzClosed(context.Context) error {
	healthz.MarkClosed()
	return nil
}
