package shutdown_test

import (
	"context"
	"strings"
	"testing"

	"github.com/oekit/bootstrap/healthz"

	"github.com/helloworlde/miwifi-exporter/internal/shutdown"
)

// TestMarkHealthzClosedMakesProbeFail 验证关停钩子确实让探针立刻失败。
//
// 这个测试放在独立包里：healthz.MarkClosed 作用于包级单例且不可复位，
// 若与其它包的测试同处一个进程，会把它们的探针永久打成不健康。
func TestMarkHealthzClosedMakesProbeFail(t *testing.T) {
	if err := shutdown.MarkHealthzClosed(context.Background()); err != nil {
		t.Fatalf("MarkHealthzClosed 返回错误: %v", err)
	}

	status, body := healthz.Handle(context.Background())
	if status != 503 {
		t.Fatalf("标记关闭后探针状态码 = %d，期望 503，body=%s", status, body)
	}
	if !strings.Contains(body, `"closed":true`) {
		t.Fatalf("响应体应标明 closed=true，实际: %s", body)
	}
	if !strings.Contains(body, `"status":"unhealthy"`) {
		t.Fatalf("响应体应标明 status=unhealthy，实际: %s", body)
	}
}
