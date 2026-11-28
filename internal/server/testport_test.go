package server_test

import (
	"fmt"
	"math/rand"
	"net"
	"sync"
	"testing"
)

// 测试端口统一在这里分配。
//
// 原来的做法是「listen 127.0.0.1:0 → 记下端口 → 立刻 Close」，有两个坑：
//
//  1. Close 到 Hertz 真正 bind 之间存在窗口。内核给**出站 connect()** 分配的
//     本地端口，和 listen(:0) 取的是同一个临时端口区间，所以刚释放的端口
//     极易被本进程自己的出站连接占掉 → Hertz bind 时 panic：
//     create netpoll listener fail: listen tcp :39749: bind: address already in use
//  2. 同包里的多个 helper（freePort / freePorts）各自独立分配，没有
//     「同一个端口不重复发放」的约束。
//
// CI 上偶发（2026-11-28 的 1.21.7 main 就是这么红的一次）。
//
// 现在的三条约束：
//  ① 从**非临时端口区间**挑（避开内核 32768+ 的临时区间，也避开 k8s 的
//     NodePort 区间 30000-32767），内核不会把这些端口自动分给出站连接;
//  ② 整个测试二进制内不重复发放（usedPort）;
//  ③ 发放前用**和 Hertz 相同的方式**（`:port`，全网卡）实绑一次验活 ——
//     Hertz 绑的正是 `:%d`，验活必须同址：绑 127.0.0.1 验不出冲突。
const (
	testPortLow  = 20000
	testPortHigh = 29099
)

var (
	portMu   sync.Mutex
	usedPort = make(map[int]bool)
)

// allocPort 分配一个当前可用的测试端口。
func allocPort(t *testing.T) int {
	t.Helper()
	portMu.Lock()
	defer portMu.Unlock()
	for i := 0; i < 500; i++ {
		port := testPortLow + rand.Intn(testPortHigh-testPortLow)
		if usedPort[port] {
			continue
		}
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
		if err != nil {
			continue // 被别的进程占了，换一个
		}
		_ = ln.Close()
		usedPort[port] = true
		return port
	}
	t.Fatalf("分配不出可用端口（试了 500 次，区间 %d~%d）", testPortLow, testPortHigh)
	return 0
}

// allocPorts 分配 n 个互不相同的端口。
func allocPorts(t *testing.T, n int) []int {
	t.Helper()
	ports := make([]int, 0, n)
	for i := 0; i < n; i++ {
		ports = append(ports, allocPort(t))
	}
	return ports
}

// TestAllocPortContract 锁住分配器的约定：
//   - 端口互不相同（整个测试二进制内不重复发放）;
//   - 端口落在预留区间内，不与内核的临时端口区间重叠;
//   - 拿到就能绑（验活用的是和 Hertz 一样的 `:port`）。
func TestAllocPortContract(t *testing.T) {
	const n = 200
	ports := allocPorts(t, n)
	seen := make(map[int]bool, n)
	for _, p := range ports {
		if p < testPortLow || p > testPortHigh {
			t.Fatalf("端口 %d 落在预留区间 %d~%d 之外", p, testPortLow, testPortHigh)
		}
		if seen[p] {
			t.Fatalf("端口 %d 重复发放", p)
		}
		seen[p] = true
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", p))
		if err != nil {
			t.Fatalf("拿到的端口 %d 绑不上: %v", p, err)
		}
		_ = ln.Close()
	}
}
