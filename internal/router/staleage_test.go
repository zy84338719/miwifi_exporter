package router_test

import (
	"context"
	"testing"
	"time"

	"github.com/helloworlde/miwifi-exporter/internal/testutil"
)

// TestStaleAgeTracksValueAge 验证「导出的值有多旧」这个语义。
//
// 这是本次演进的核心：poll 模式下每轮都新建快照，snapshot_age_seconds
// 一直显示「几秒前更新」，而真实数据可能已经陈旧十几个小时
// （真机案例：路由器 httpd 卡死 12 小时）。只有把值本身的年龄暴露出来，
// 「数据很旧」这件事才看得见。
//
// 三个断言点：
//  1. 第一次失败（还没有留档）→ 不是陈旧值，Stale=false、无年龄；
//  2. 成功过一次之后再失败 → 是陈旧值，年龄 > 0 且随时间增长；
//  3. 恢复成功后 → 又变回新鲜（年龄归零）。
func TestStaleAgeTracksValueAge(t *testing.T) {
	fake := testutil.NewFakeRouter(t)
	c := newClient(t, fake)

	// 第一轮：让 lan_info 失败。此时还没有任何留档。
	fake.SetFail("api/xqnetwork/lan_info", true)
	snap := c.FetchAll(context.Background())
	st := snap.Endpoint["lan_info"]
	if st.Stale {
		t.Error("首次失败时没有留档可用，不应标记为陈旧值")
	}
	if st.StaleAge != 0 {
		t.Errorf("首次失败时 StaleAge = %v，期望 0", st.StaleAge)
	}

	// 第二轮：让 lan_info 恢复成功 → 产生留档。
	fake.SetFail("api/xqnetwork/lan_info", false)
	snap = c.FetchAll(context.Background())
	if !snap.Endpoint["lan_info"].OK {
		t.Fatal("lan_info 应当恢复成功")
	}
	if snap.Endpoint["lan_info"].StaleAge != 0 {
		t.Errorf("刚采到的值 StaleAge = %v，期望 0", snap.Endpoint["lan_info"].StaleAge)
	}

	// 第三轮：再次失败 → 应当沿用留档，并带上「值有多旧」。
	fake.SetFail("api/xqnetwork/lan_info", true)
	time.Sleep(1100 * time.Millisecond) // 让年龄可观测（>1s）
	snap = c.FetchAll(context.Background())
	st = snap.Endpoint["lan_info"]
	if !st.Stale {
		t.Fatal("有留档可用时应当沿用陈旧值")
	}
	if st.StaleAge < time.Second {
		t.Errorf("陈旧时长 = %v，期望 ≥1s（值确实是 1 秒前取到的）", st.StaleAge)
	}
	if st.StaleAge > 30*time.Second {
		t.Errorf("陈旧时长 = %v，明显不合理（应当就是上次成功到现在）", st.StaleAge)
	}

	// 其它端点不受影响：它们本轮成功，年龄为 0。
	if got := snap.Endpoint["status"].StaleAge; got != 0 {
		t.Errorf("成功端点的 StaleAge = %v，期望 0", got)
	}
}

// TestLastSuccessAge 验证「最后一次成功采集距今多久」。
//
// 语义边界：从未成功过返回 0——那台路由器还没被采到过任何东西，
// 「有多旧」这个问题此时没有意义（没有旧数据）。
func TestLastSuccessAge(t *testing.T) {
	fake := testutil.NewFakeRouter(t)
	c := newClient(t, fake)

	if got := c.LastSuccessAge(); got != 0 {
		t.Errorf("从未成功采集过时 LastSuccessAge = %v，期望 0", got)
	}

	snap := c.FetchAll(context.Background())
	if !snap.Healthy() {
		t.Fatal("第一轮应当全部成功")
	}
	if got := c.LastSuccessAge(); got > time.Second {
		t.Errorf("刚成功采集后 LastSuccessAge = %v，期望接近 0", got)
	}

	// 全部端点失败 → 最后成功时间不再更新，年龄开始增长。
	//
	// 必须**全部**失败：只要还有一个端点成功，「这台路由器还活着」就成立，
	// 最后成功时间理应继续刷新——这正是 router_up 的口径
	//（采到任意端点即视为可达）。
	for _, p := range []string{
		"api/misystem/status",
		"api/misystem/devicelist",
		"api/misystem/newstatus",
		"api/misystem/device_list",
		"api/xqnetwork/wan_info",
		"api/xqnetwork/wifi_detail_all",
		"api/xqnetwork/pppoe_status",
		"api/xqnetwork/lan_info",
		"api/xqnetwork/wifi_connect_devices",
		"api/xqnetwork/wifi_list",
	} {
		fake.SetFail(p, true)
	}
	time.Sleep(1100 * time.Millisecond)
	snap = c.FetchAll(context.Background())
	if snap.Healthy() {
		t.Fatal("全部端点都失败时，这一轮不应是 healthy")
	}

	got := c.LastSuccessAge()
	if got < time.Second {
		t.Errorf("最后一次成功已过去 %v，期望 ≥1s", got)
	}
}

// TestConcurrentFetchAllNoRace 并发采集下不留竞态。
//
// FetchAll 会并发跑十个端点，每个都可能写 profile 的运行期状态
// （RecordResult / RecordSuccess / DisableWithReason）与留档表。
// 这些共享状态必须自己加锁——这个测试是那道锁的守门人。
//
// 配 -race 跑才有意义；CI 里 test job 就是带 -race 的。
func TestConcurrentFetchAllNoRace(t *testing.T) {
	fake := testutil.NewFakeRouter(t)
	c := newClient(t, fake)

	const workers = 8
	done := make(chan struct{}, workers)
	for i := 0; i < workers; i++ {
		go func(i int) {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 5; j++ {
				// 轮换失败/成功，制造 profile 状态变更与留档写读
				if (i+j)%2 == 0 {
					fake.SetFail("api/xqnetwork/lan_info", true)
				} else {
					fake.SetFail("api/xqnetwork/lan_info", false)
				}
				_ = c.FetchAll(context.Background())
			}
		}(i)
	}
	for i := 0; i < workers; i++ {
		<-done
	}

	// 顺带确认客户端仍可用（留档表没被写坏）。
	if c.BreakerState() == "" {
		t.Error("并发采集后 BreakerState 不应为空")
	}
}
