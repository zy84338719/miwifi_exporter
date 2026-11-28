package router

import (
	"errors"
	"net/url"
	"regexp"
)

// stokPattern 匹配 MiWiFi URL 里的 stok 前缀: /cgi-bin/luci/;stok=<token>/...
var stokPattern = regexp.MustCompile(`;stok=[^/]*`)

// redactStok 把错误里带的会话凭据抹掉。
//
// 为什么必须抹: stok 是路由器的会话凭据, 拿到它就能直接调路由器 API。
// 而 Go 的 http.Client 失败时返回的是 *url.Error, 它的文本里带**完整 URL** ——
// URL 里就有 stok (callWithRetry 拼的是 /cgi-bin/luci/;stok=%s/%s)。
// 于是错误文本会一路流到:
//
//   - collector 的 EndpointErrors → /routers (**无认证**的 HTTP 接口);
//   - 容器日志。
//
// 真机上实测到过这条路径: Home-RA70 的 status 端点超时, /routers 的响应里
// 就明明白白写着 ;stok=.../api/misystem/status。
//
// 只抹 stok, 不动其它内容: 排障时要看得懂「哪个端点、什么错」,
// 而 stok 对排障毫无价值。
func redactStok(err error) error {
	if err == nil {
		return nil
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		cp := *ue
		cp.URL = stokPattern.ReplaceAllString(ue.URL, ";stok=***")
		return &cp
	}
	return err
}
