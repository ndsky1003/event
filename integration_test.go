package event

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ndsky1003/event/v2/coder"
	"github.com/ndsky1003/event/v2/errcode"
	"github.com/ndsky1003/event/v2/eventname"
	"github.com/ndsky1003/event/v2/msg"
	"github.com/ndsky1003/event/v2/msgtype"
	"github.com/ndsky1003/event/v2/source"
	"github.com/ndsky1003/event/v2/topic"
)

// 端到端集成测试：走真实的 TCP + 新帧格式 + coder（默认 msgpack）。
// 注意包里的 TestMain 会先占 127.0.0.1:8080，这里一律用随机端口。

func startServer(t *testing.T, opts ...*ServerOption) (string, *server) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(opts...)
	go srv.Listen(addr)
	// 每个用例都把自己的服务端关掉：否则 accept 循环、timer.Run
	// 和一堆还在重连的客户端会一路攒到整个测试包结束
	t.Cleanup(func() {
		if err := srv.Shutdown(); err != nil {
			t.Logf("Shutdown: %v", err)
		}
	})
	return addr, srv
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待超时(%v): %s", timeout, what)
}

func serviceCount(srv *server) int {
	srv.l.Lock()
	defer srv.l.Unlock()
	return len(srv.services)
}

// isConnected 测试辅助：客户端当前是否有已握手成功、正在服务的连接。
func isConnected(c *Client) bool {
	return c.session.Load() != nil
}

func waitForRegistration(t *testing.T, c *Client) {
	t.Helper()
	waitFor(t, 5*time.Second, "服务端确认订阅", func() bool {
		c.rwl.RLock()
		defer c.rwl.RUnlock()
		s := c.session.Load()
		if s == nil {
			return false
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, entry := range c.topics {
			if _, ok := s.registered[entry.tp.GetEventName()]; !ok {
				return false
			}
		}
		return true
	})
}

// listenerCount 必须持锁读：server.on() 在锁内写 exact / regs
func listenerCount(srv *server) int {
	srv.l.Lock()
	defer srv.l.Unlock()
	n := 0
	for _, ts := range srv.exact {
		n += len(ts.sids)
	}
	for _, ts := range srv.regs {
		n += len(ts.sids)
	}
	return n
}

func TestDisconnectRemovesEmptyTopics(t *testing.T) {
	addr, srv := startServer(t)
	const exactName = "itest.topic-cleanup"
	const regexName = `/^itest\.topic-cleanup$/`
	var subscribers []*Client
	for range 2 {
		c := Dial(addr)
		t.Cleanup(func() { _ = c.Close() })
		if err := c.On(exactName, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		if err := c.On(regexName, func([]string) error { return nil }); err != nil {
			t.Fatal(err)
		}
		waitForRegistration(t, c)
		subscribers = append(subscribers, c)
	}

	_ = subscribers[0].Close()
	waitFor(t, 5*time.Second, "第一个订阅者断开", func() bool { return serviceCount(srv) == 1 })
	srv.l.Lock()
	exact, regex := srv.exact[exactName], srv.regs[regexName]
	exactSurvived := exact != nil && len(exact.sids) == 1
	regexSurvived := regex != nil && len(regex.sids) == 1
	srv.l.Unlock()
	if !exactSurvived || !regexSurvived {
		t.Fatalf("仍有订阅者的 topic 应保留，普通=%t，正则=%t", exactSurvived, regexSurvived)
	}

	_ = subscribers[1].Close()
	waitFor(t, 5*time.Second, "最后一个订阅者断开", func() bool { return serviceCount(srv) == 0 })
	srv.l.Lock()
	_, hasExact := srv.exact[exactName]
	_, hasRegex := srv.regs[regexName]
	srv.l.Unlock()
	if hasExact || hasRegex {
		t.Fatalf("空 topic 应移除，普通仍存在=%t，正则仍存在=%t", hasExact, hasRegex)
	}
}

func TestEmitOnRoundTrip(t *testing.T) {
	addr, _ := startServer(t, ServerOptions().SetHeartInterval(time.Second))
	c := Dial(addr, ClientOptions().
		SetName("roundtrip").
		SetHeartInterval(time.Second).
		SetCheckInterval(200*time.Millisecond))
	defer c.Close()

	got := make(chan string, 8)
	c.On("itest.echo", func(name string) error {
		got <- name
		return nil
	})

	// topic 注册是异步的，前几次 Emit 可能还没有监听者，重试直到真的送达
	var lastErr error
	for i := 0; i < 40; i++ {
		lastErr = c.Emit("itest.echo", "hello")
		select {
		case v := <-got:
			if v != "hello" {
				t.Fatalf("收到意外内容: %q", v)
			}
			t.Logf("第 %d 次 Emit 成功送达", i+1)
			return
		default:
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("Emit 始终没有送达，lastErr=%v", lastErr)
}

func TestHandlerErrorPropagatesToEmitter(t *testing.T) {
	addr, _ := startServer(t, ServerOptions().SetHeartInterval(time.Second))
	c := Dial(addr, ClientOptions().
		SetName("errcase").
		SetHeartInterval(time.Second).
		SetCheckInterval(200*time.Millisecond))
	defer c.Close()

	c.On("itest.fail", func(s string) error {
		return errors.New("handler boom")
	})

	var lastErr error
	for i := 0; i < 40; i++ {
		lastErr = c.Emit("itest.fail", "x")
		if lastErr != nil && strings.Contains(lastErr.Error(), "handler boom") {
			t.Logf("错误已回传: %v", lastErr)
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("handler 的错误没有回传，lastErr=%v", lastErr)
}

func TestRegexTopic(t *testing.T) {
	addr, _ := startServer(t, ServerOptions().SetHeartInterval(time.Second))
	c := Dial(addr, ClientOptions().
		SetName("regex").
		SetHeartInterval(time.Second).
		SetCheckInterval(200*time.Millisecond))
	defer c.Close()

	type hit struct {
		sub []string
		n   int
	}
	got := make(chan hit, 8)
	c.On("/itest_reg_[a-z]+/", func(sub []string, n int) error {
		got <- hit{sub: sub, n: n}
		return nil
	})

	var lastErr error
	for i := 0; i < 40; i++ {
		lastErr = c.Emit("itest_reg_abc", 42)
		select {
		case h := <-got:
			if h.n != 42 {
				t.Fatalf("参数解错: %+v", h)
			}
			if len(h.sub) == 0 || h.sub[0] != "itest_reg_abc" {
				t.Fatalf("正则 submatch 不对: %+v", h.sub)
			}
			return
		default:
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("正则 topic 没有命中，lastErr=%v", lastErr)
}

func TestOnRejectsSingleSlashTopic(t *testing.T) {
	var c Client
	if err := c.On("/", func([]string) error { return nil }); err == nil {
		t.Fatal("单个斜杠应返回正则 topic 格式错误")
	}
	if len(c.topics) != 0 {
		t.Fatal("无效 topic 不应加入本地订阅")
	}
}

// 空闲连接必须靠传输层心跳活下来，不能被判死
func TestIdleConnSurvivesHeartbeat(t *testing.T) {
	addr, _ := startServer(t,
		ServerOptions().SetHeartInterval(300*time.Millisecond))
	c := Dial(addr, ClientOptions().
		SetName("idle").
		SetHeartInterval(300*time.Millisecond).
		SetCheckInterval(200*time.Millisecond))
	defer c.Close()

	got := make(chan struct{}, 8)
	c.On("itest.idle", func(s string) error { got <- struct{}{}; return nil })
	waitFor(t, 3*time.Second, "topic 注册完成", func() bool {
		if err := c.Emit("itest.idle", "warmup"); err != nil {
			return false
		}
		select {
		case <-got:
			return true
		default:
			return false
		}
	})

	// 静默 3 秒 = 10 个心跳周期，连接不该断
	time.Sleep(3 * time.Second)
	if !isConnected(c) {
		t.Fatal("空闲期间连接断了")
	}
	if err := c.Emit("itest.idle", "after-idle"); err != nil {
		t.Fatalf("静默后 Emit 失败: %v", err)
	}
	select {
	case <-got:
	case <-time.After(3 * time.Second):
		t.Fatal("静默后事件没有送达")
	}
}

// 服务端踢掉连接后，客户端要重连并重新注册 topic
func TestReconnectAndReregister(t *testing.T) {
	addr, srv := startServer(t,
		ServerOptions().SetHeartInterval(time.Second))
	c := Dial(addr, ClientOptions().
		SetName("reconn").
		SetHeartInterval(time.Second).
		SetCheckInterval(100*time.Millisecond))
	defer c.Close()

	got := make(chan string, 16)
	c.On("itest.reconn", func(s string) error { got <- s; return nil })

	waitFor(t, 3*time.Second, "首条连接建立", func() bool { return serviceCount(srv) == 1 })
	waitForRegistration(t, c)
	if err := c.Emit("itest.reconn", "before"); err != nil {
		t.Fatal(err)
	}
	// 消费断线前那条 "before"，避免残留被误判成重连后的送达
	select {
	case v := <-got:
		if v != "before" {
			t.Fatalf("期望首条是 before，实际 %q", v)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("首条事件没有送达")
	}

	// 服务端主动掐掉这条连接
	srv.l.Lock()
	var sid uint32
	for id := range srv.services {
		sid = id
	}
	srv.l.Unlock()
	if err := srv.Close(sid, true); err != nil {
		t.Fatalf("服务端关闭连接失败: %v", err)
	}

	// 重连后反复 Emit，直到回调真的被触发（收到 after），证明 topic 已重新注册
	waitFor(t, 5*time.Second, "重连后 topic 重新注册并送达", func() bool {
		if serviceCount(srv) != 1 || !isConnected(c) {
			return false
		}
		if err := c.Emit("itest.reconn", "after"); err != nil {
			return false
		}
		select {
		case v := <-got:
			return v == "after"
		default:
			return false
		}
	})
}

func TestUnixSocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "event.sock")
	addr := "unix://" + sock
	srv := NewServer(ServerOptions().SetHeartInterval(time.Second))
	go srv.Listen(addr)
	t.Cleanup(func() {
		if err := srv.Shutdown(); err != nil {
			t.Logf("Shutdown: %v", err)
		}
	})

	c := Dial(addr, ClientOptions().SetHeartInterval(time.Second).SetCheckInterval(100*time.Millisecond))
	defer c.Close()

	got := make(chan string, 4)
	if err := c.On("uds.test", func(s string) error { got <- s; return nil }); err != nil {
		t.Fatal(err)
	}

	waitFor(t, 5*time.Second, "UDS 事件送达", func() bool {
		if err := c.Emit("uds.test", "hello"); err != nil {
			return false
		}
		select {
		case v := <-got:
			return v == "hello"
		default:
			return false
		}
	})

	// 关闭后 socket 文件应被自动 unlink
	if err := srv.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Fatalf("Shutdown 后 socket 文件应被删除，stat err=%v", err)
	}
}

func TestUnixSocketReconnectAfterServerRestart(t *testing.T) {
	// Unix socket 路径有长度上限，测试名太长会让 t.TempDir() 的路径超限，这里用 /tmp 短路径
	sock := fmt.Sprintf("/tmp/event-uds-%d.sock", time.Now().UnixNano())
	t.Cleanup(func() { os.Remove(sock) })
	addr := "unix://" + sock

	srv := NewServer(ServerOptions().SetHeartInterval(time.Second))
	go srv.Listen(addr)

	c := Dial(addr, ClientOptions().SetHeartInterval(time.Second).SetCheckInterval(100*time.Millisecond))
	defer c.Close()

	got := make(chan string, 16)
	if err := c.On("uds.reconn", func(s string) error { got <- s; return nil }); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, "首轮连接 + 注册", func() bool {
		if err := c.Emit("uds.reconn", "before"); err != nil {
			return false
		}
		select {
		case v := <-got:
			return v == "before"
		default:
			return false
		}
	})

	// 关掉服务端：socket 文件被 unlink，客户端连接断开
	if err := srv.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Fatalf("Shutdown 后 socket 文件应被删除")
	}

	// 重启服务端（同一路径）
	srv2 := NewServer(ServerOptions().SetHeartInterval(time.Second))
	go srv2.Listen(addr)
	t.Cleanup(func() {
		if err := srv2.Shutdown(); err != nil {
			t.Logf("Shutdown: %v", err)
		}
	})

	// 客户端应自动重连 + 重新注册，事件恢复送达
	waitFor(t, 10*time.Second, "重启后重连并重新注册", func() bool {
		if err := c.Emit("uds.reconn", "after"); err != nil {
			return false
		}
		select {
		case v := <-got:
			return v == "after"
		default:
			return false
		}
	})
}

func TestUnixSocketClientBeforeServer(t *testing.T) {
	sock := fmt.Sprintf("/tmp/event-uds-%d.sock", time.Now().UnixNano())
	t.Cleanup(func() { os.Remove(sock) })
	addr := "unix://" + sock

	// socket 文件尚不存在，On 应在服务端启动前返回。
	c := Dial(addr, ClientOptions().SetHeartInterval(time.Second).SetCheckInterval(100*time.Millisecond))
	defer c.Close()

	onDone := make(chan error, 1)
	got := make(chan string, 4)
	go func() {
		onDone <- c.On("uds.cbs", func(s string) error { got <- s; return nil })
	}()

	select {
	case err := <-onDone:
		if err != nil {
			t.Fatalf("On 失败: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("离线时 On 阻塞")
	}

	// 服务端后启动
	srv := NewServer(ServerOptions().SetHeartInterval(time.Second))
	go srv.Listen(addr)
	t.Cleanup(func() {
		if err := srv.Shutdown(); err != nil {
			t.Logf("Shutdown: %v", err)
		}
	})

	// 事件应该送达
	waitFor(t, 5*time.Second, "事件送达", func() bool {
		if err := c.Emit("uds.cbs", "hello"); err != nil {
			return false
		}
		select {
		case v := <-got:
			return v == "hello"
		default:
			return false
		}
	})
}

// measureEmitRoundTrip 测「客户端同时是发布者和监听者」场景下单次 Emit 的
// 平均往返耗时（4 跳：进 → 散 → 回 → 聚合回）。
func measureEmitRoundTrip(t *testing.T, addr string) time.Duration {
	t.Helper()
	c := Dial(addr, ClientOptions().SetHeartInterval(time.Second).SetCheckInterval(100*time.Millisecond))
	defer c.Close()

	if err := c.On("bench.topic", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	waitForRegistration(t, c)
	// 预热：让连接稳定、缓冲热起来
	for i := 0; i < 200; i++ {
		if err := c.Emit("bench.topic"); err != nil {
			t.Fatal(err)
		}
	}
	const n = 5000
	start := time.Now()
	for i := 0; i < n; i++ {
		if err := c.Emit("bench.topic"); err != nil {
			t.Fatal(err)
		}
	}
	return time.Since(start) / n
}

func TestCompareTCPvsUDS(t *testing.T) {
	tcpAddr, _ := startServer(t, ServerOptions().SetHeartInterval(time.Second))

	udsAddr := "unix://" + filepath.Join(t.TempDir(), "event.sock")
	udsSrv := NewServer(ServerOptions().SetHeartInterval(time.Second))
	go udsSrv.Listen(udsAddr)
	t.Cleanup(func() {
		if err := udsSrv.Shutdown(); err != nil {
			t.Logf("Shutdown: %v", err)
		}
	})

	tcpLatency := measureEmitRoundTrip(t, tcpAddr)
	udsLatency := measureEmitRoundTrip(t, udsAddr)

	t.Logf("TCP 单次 Emit 往返: %v", tcpLatency)
	t.Logf("UDS 单次 Emit 往返: %v", udsLatency)
	if tcpLatency > 0 && udsLatency > 0 {
		t.Logf("UDS 比 TCP 快 %.2fx（延迟降 %.0f%%）",
			float64(tcpLatency)/float64(udsLatency),
			(1-float64(udsLatency)/float64(tcpLatency))*100)
	}
}

func TestEmitBatch(t *testing.T) {
	addr, _ := startServer(t, ServerOptions().SetHeartInterval(time.Second))
	c := Dial(addr, ClientOptions().SetHeartInterval(time.Second).SetCheckInterval(100*time.Millisecond))
	defer c.Close()

	got := make(chan string, 256)
	if err := c.On("batch.test", func(s string) error { got <- s; return nil }); err != nil {
		t.Fatal(err)
	}
	waitForRegistration(t, c)

	const n = 100
	argsList := make([][]any, n)
	for i := range argsList {
		argsList[i] = []any{fmt.Sprintf("msg-%d", i)}
	}
	errs := c.EmitBatch("batch.test", argsList...)
	for i, err := range errs {
		if err != nil {
			t.Fatalf("第 %d 条 Emit 失败: %v", i, err)
		}
	}
	for i := 0; i < n; i++ {
		select {
		case <-got:
		case <-time.After(5 * time.Second):
			t.Fatalf("只收到 %d 个回调，期望 %d", i, n)
		}
	}
}

func TestEmitBatchFaster(t *testing.T) {
	addr, _ := startServer(t, ServerOptions().SetHeartInterval(time.Second))
	c := Dial(addr, ClientOptions().SetHeartInterval(time.Second).SetCheckInterval(100*time.Millisecond))
	defer c.Close()

	if err := c.On("batch.faster", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	waitForRegistration(t, c)
	// 预热
	for i := 0; i < 100; i++ {
		if err := c.Emit("batch.faster"); err != nil {
			t.Fatal(err)
		}
	}

	// batch 上限受 msgChan 容量（512）约束，太大触发背压（msgChan is full）会断连
	const n = 200
	start := time.Now()
	for i := 0; i < n; i++ {
		if err := c.Emit("batch.faster"); err != nil {
			t.Fatal(err)
		}
	}
	seqLatency := time.Since(start) / n

	argsList := make([][]any, n)
	start = time.Now()
	if errs := c.EmitBatch("batch.faster", argsList...); len(errs) > 0 {
		for _, err := range errs {
			if err != nil {
				t.Fatalf("EmitBatch 失败: %v", err)
			}
		}
	}
	batchLatency := time.Since(start) / n

	t.Logf("逐个同步 Emit: %v/条", seqLatency)
	t.Logf("EmitBatch: %v/条", batchLatency)
	t.Logf("批量提速 %.2fx", float64(seqLatency)/float64(batchLatency))
}

func TestWrongSecretRejected(t *testing.T) {
	addr, srv := startServer(t,
		ServerOptions().SetSecret("right").SetHeartInterval(time.Second))
	c := Dial(addr, ClientOptions().
		SetName("bad").SetSecret("wrong").
		SetHeartInterval(time.Second).
		SetCheckInterval(100*time.Millisecond))
	defer c.Close()

	time.Sleep(600 * time.Millisecond)
	if n := serviceCount(srv); n != 0 {
		t.Fatalf("错误 secret 的连接不该注册成功，当前 services=%d", n)
	}
	err := c.Emit("itest.any", "x")
	if err == nil {
		t.Fatal("错误 secret 下 Emit 不该成功")
	}
	t.Logf("错误 secret 被拒: %v", err)
}

// 多个监听者的错误要聚合回发布者
func TestMultipleListenersErrorsAggregated(t *testing.T) {
	addr, _ := startServer(t, ServerOptions().SetHeartInterval(time.Second))
	const n = 3
	c1 := Dial(addr, ClientOptions().SetName("pub").
		SetHeartInterval(time.Second).SetCheckInterval(200*time.Millisecond))
	defer c1.Close()

	for i := 0; i < n; i++ {
		// go.mod 是 go 1.20，循环变量是共享的，必须自己捕获
		idx := i
		c := Dial(addr, ClientOptions().SetName(fmt.Sprintf("sub%d", idx)).
			SetHeartInterval(time.Second).SetCheckInterval(200*time.Millisecond))
		defer c.Close()
		c.On("itest.multi", func(s string) error {
			return fmt.Errorf("boom-%d", idx)
		})
	}

	var lastErr error
	for i := 0; i < 60; i++ {
		lastErr = c1.Emit("itest.multi", "x")
		if lastErr != nil {
			all := true
			for j := 0; j < n; j++ {
				if !strings.Contains(lastErr.Error(), fmt.Sprintf("boom-%d", j)) {
					all = false
					break
				}
			}
			if all {
				t.Logf("聚合到全部 %d 个错误: %v", n, lastErr)
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("没有聚合到全部错误，lastErr=%v", lastErr)
}

// 投递失败必须马上释放 pending，不能让发布者干等 Timeout。
// 直接往 monitor 里塞一个 services 里不存在的 sid，模拟"快照里有、投递必失败"的窗口，
// 这样测试是确定的，不依赖 EOF 与 Emit 谁先到。
func TestDispatchFailureReleasesPending(t *testing.T) {
	const timeout = 5 * time.Second
	addr, srv := startServer(t, ServerOptions().SetTimeout(timeout).SetHeartInterval(time.Second))

	sub := Dial(addr, ClientOptions().SetName("sub").SetHeartInterval(time.Second).SetCheckInterval(200*time.Millisecond))
	defer sub.Close()
	sub.On("itest.dead", func() error { return nil })

	pub := Dial(addr, ClientOptions().SetName("pub").SetCheckInterval(200*time.Millisecond))
	defer pub.Close()

	waitFor(t, 5*time.Second, "监听者注册", func() bool { return listenerCount(srv) > 0 })
	waitFor(t, 5*time.Second, "发布者连接", func() bool { return isConnected(pub) })

	srv.l.Lock()
	var ts *topicSids
	for _, ts = range srv.exact {
		break
	}
	if ts != nil {
		ts.sids[999999] = struct{}{} //幽灵监听者：在索引里，但不在 services 里
	}
	srv.l.Unlock()
	if ts == nil {
		t.Fatal("没找到已注册的 topic 条目")
	}

	start := time.Now()
	err := pub.Emit("itest.dead")
	cost := time.Since(start)

	if cost > timeout/2 {
		t.Fatalf("Emit 耗时 %v，逼近 Timeout(%v)：pending 没被投递失败释放", cost.Round(time.Millisecond), timeout)
	}
	if err == nil {
		t.Fatal("投递失败应该把错误回给发布者，结果 err=nil")
	}
	requireSource(t, err, errcode.ServiceNotFound, source.Server)
	t.Logf("投递失败快速返回：耗时=%v err=%v", cost.Round(time.Millisecond), err)
}

func TestAsyncOnRegistersForAnotherClient(t *testing.T) {
	addr, _ := startServer(t, ServerOptions().SetHeartInterval(time.Second))

	pub := Dial(addr, ClientOptions().SetName("pub-order").SetCheckInterval(200*time.Millisecond))
	defer pub.Close()
	waitFor(t, 5*time.Second, "发布者连接", func() bool { return isConnected(pub) })

	for i := 0; i < 20; i++ {
		en := eventname.T(fmt.Sprintf("itest.order-%d", i))
		got := make(chan string, 4)
		sub := Dial(addr, ClientOptions().
			SetName(fmt.Sprintf("sub-order-%d", i)).
			SetHeartInterval(time.Second).
			SetCheckInterval(10*time.Second))
		t.Cleanup(func() { sub.Close() })
		waitFor(t, 5*time.Second, "监听者连接", func() bool { return isConnected(sub) })
		if err := sub.On(en, func(s string) error {
			got <- s
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		waitForRegistration(t, sub)
		if err := pub.Emit(en, "x"); err != nil {
			t.Fatalf("第 %d 轮 Emit 报错: %v", i+1, err)
		}
		select {
		case v := <-got:
			if v != "x" {
				t.Fatalf("第 %d 轮参数不对: %q", i+1, v)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("第 %d 轮事件丢失：注册确认后 Emit 没有送达", i+1)
		}
		sub.Close()
	}
}

// 监听者已经收下请求、还没回包就断线：服务端必须立刻结算，
// 不能让发布者干等 Timeout（默认 10s）。
func TestListenerDeathReleasesPending(t *testing.T) {
	// Timeout 取默认量级，收尾窗口取它的 40%：
	// 有修复时是毫秒级，没修复时要等满 Timeout，两者差一个数量级，不会误判。
	const timeout = 10 * time.Second
	addr, srv := startServer(t, ServerOptions().SetTimeout(timeout).SetHeartInterval(time.Second))

	started := make(chan struct{})
	sub := Dial(addr, ClientOptions().
		SetName("slow-sub").
		SetHeartInterval(time.Second).
		SetCheckInterval(100*time.Millisecond))
	defer sub.Close()
	sub.On("itest.slow", func() error {
		close(started)
		time.Sleep(30 * time.Second) // 永远不回包
		return nil
	})

	pub := Dial(addr, ClientOptions().SetName("pub").SetCheckInterval(200*time.Millisecond))
	defer pub.Close()

	waitFor(t, 5*time.Second, "发布者连接", func() bool { return isConnected(pub) })
	waitFor(t, 10*time.Second, "监听者注册", func() bool { return listenerCount(srv) > 0 })

	call := pub.EmitAsync("itest.slow")
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("监听者没有收到请求")
	}

	// 监听者带着这个未完成的请求断线
	sub.Close()

	select {
	case c := <-call.Done:
		if c.Err == nil {
			t.Fatal("监听者断线后应该回一个错误，结果 err=nil")
		}
		requireSource(t, c.Err, errcode.Disconnected, source.RemoteClient)
		if !strings.Contains(c.Err.Error(), "connection lost") {
			t.Logf("错误内容: %v", c.Err)
		}
		srv.l.Lock()
		pending := len(srv.pending)
		srv.l.Unlock()
		if pending != 0 {
			t.Fatalf("pending 没清干净，还剩 %d 条", pending)
		}
		t.Logf("监听者断线立即结算: %v", c.Err)
	case <-time.After(timeout * 2 / 5):
		t.Fatalf("等了 %v 还没结果：监听者欠的响应没有被断线收尾", timeout*2/5)
	}
}

func TestCallbackTypedNil(t *testing.T) {
	addr, _ := startServer(t)
	c := Dial(addr, ClientOptions().SetCheckInterval(20*time.Millisecond))
	defer c.Close()
	const name = "itest.typednil"
	var ranNext atomic.Bool
	if err := c.On(name, func() error {
		var err *msg.Error
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.On(name, func() error {
		ranNext.Store(true)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitForRegistration(t, c)
	select {
	case call := <-c.EmitAsync(name).Done:
		requireSource(t, call.Err, errcode.InternalError, source.RemoteClient)
		if !ranNext.Load() {
			t.Fatal("类型化 nil 中断了后续回调")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("类型化 nil 未收到响应")
	}
}

func TestCallbackGoexit(t *testing.T) {
	addr, _ := startServer(t)
	c := Dial(addr, ClientOptions().SetCheckInterval(20*time.Millisecond))
	defer c.Close()
	const name = "itest.goexit"
	var ranNext atomic.Bool
	if err := c.On(name, func() error {
		runtime.Goexit()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.On(name, func() error {
		ranNext.Store(true)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitForRegistration(t, c)
	select {
	case call := <-c.EmitAsync(name).Done:
		var detail *msg.Error
		if !errors.As(call.Err, &detail) || detail.Code != errcode.InternalError {
			t.Fatalf("期望 errcode.InternalError，实际为 %v", call.Err)
		}
		if call.Res == nil || call.Res.BodyCount != 1 {
			t.Fatalf("期望收到错误响应，实际为 %+v", call.Res)
		}
		if ranNext.Load() {
			t.Fatal("Goexit 后仍执行了后续回调")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Goexit 后未收到响应")
	}
}

func TestBuilderRequestModes(t *testing.T) {
	addr, _ := startServer(t)
	c := Dial(addr, ClientOptions().SetCheckInterval(20*time.Millisecond))
	defer c.Close()
	const name = "itest.builder"
	if err := c.On(name, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	waitForRegistration(t, c)
	b := c.Builder().BuildEventName(name)
	check := func(b *builder, want msgtype.T) {
		t.Helper()
		select {
		case call := <-b.EmitAsync().Done:
			if call.Err != nil || call.Req.T != want || call.Res == nil {
				t.Fatalf("期望 %v，收到 %v，响应 %v，错误 %v", want, call.Req.T, call.Res, call.Err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%v 未收到响应", want)
		}
	}
	check(b, msgtype.Req)
	check(b.BuildReqRandOne(), msgtype.ReqRandOne)
	check(b.BuildReqFastest(), msgtype.ReqFastest)
	check(b.BuildReq(), msgtype.Req)
}

func TestRequestTimeoutOverride(t *testing.T) {
	addr, _ := startServer(t, ServerOptions().SetTimeout(60*time.Millisecond))
	c := Dial(addr, ClientOptions().SetCheckInterval(20*time.Millisecond).SetTimeout(30*time.Millisecond))
	defer c.Close()
	if err := c.On("timeout.override", func() error {
		time.Sleep(180 * time.Millisecond)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitForRegistration(t, c)
	send := func(ttl time.Duration) *Call {
		t.Helper()
		call := c.Builder().BuildEventName("timeout.override").
			BuildSendOption(SendOptions().SetTimeout(ttl)).EmitAsync()
		select {
		case <-call.Done:
			return call
		case <-time.After(2 * time.Second):
			t.Fatal("请求未结算")
			return nil
		}
	}
	if call := send(time.Second); call.Err != nil || call.Req.TimeOut != int64(time.Second) {
		t.Fatalf("单次超时未覆盖两端默认值: %v", call.Err)
	}
	for _, ttl := range []time.Duration{0, -1} {
		call := send(ttl)
		requireSource(t, call.Err, errcode.DeadlineExceeded, source.Server)
		if call.Req.TimeOut != 0 || call.Res == nil {
			t.Fatal("禁用客户端计时后应使用服务端默认超时")
		}
	}
}

func TestClientTimeoutWithoutResponse(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := &Client{ctx: ctx, cancel: cancel, opt: ClientOptions().SetCoderType(coder.Msgp).SetTimeout(30 * time.Millisecond)}
	defer c.Close()
	socket, peer := net.Pipe()
	defer peer.Close()
	c.SetConn(New(ctx, socket, c))
	select {
	case call := <-c.EmitAsync("no.response").Done:
		requireSource(t, call.Err, errcode.DeadlineExceeded, source.Client)
		if call.Res != nil || !errors.Is(call.Err, context.DeadlineExceeded) {
			t.Fatalf("本地超时结算异常: %v", call.Err)
		}
	case <-time.After(time.Second):
		t.Fatal("未收到响应时客户端没有超时")
	}
}

func TestClientCallTimeout(t *testing.T) {
	addr, srv := startServer(t)
	sub := Dial(addr, ClientOptions().SetCheckInterval(100*time.Millisecond))
	defer sub.Close()

	started := make(chan struct{}, 2)
	release := make(chan struct{})
	defer func() {
		if release != nil {
			close(release)
		}
	}()
	blocked := release
	if err := sub.On("itest.client-timeout", func() error {
		started <- struct{}{}
		<-blocked
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "监听者注册", func() bool { return listenerCount(srv) == 1 })

	const ttl = 60 * time.Millisecond
	pub := Dial(addr, ClientOptions().SetCheckInterval(100*time.Millisecond).SetTimeout(ttl))
	defer pub.Close()
	waitFor(t, 5*time.Second, "发布者连接", func() bool { return isConnected(pub) })

	timed := pub.EmitAsync("itest.client-timeout")
	select {
	case <-timed.Done:
		// 发布端、服务端和监听端独立计时，任一方的超时都可能先结算。
		if timed.Res == nil {
			requireSource(t, timed.Err, errcode.DeadlineExceeded, source.Client)
			if !errors.Is(timed.Err, context.DeadlineExceeded) {
				t.Fatalf("客户端超时未保留原始错误: %v", timed.Err)
			}
		} else {
			var detail *msg.Error
			if !errors.As(timed.Err, &detail) || detail.Code != errcode.DeadlineExceeded || (detail.Source != source.Server && detail.Source != source.RemoteClient) {
				t.Fatalf("期望服务端或监听端超时，得到 %v", timed.Err)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("超时没有结算 Call")
	}

	waitFor(t, time.Second, "服务端按请求超时清理 pending", func() bool {
		srv.l.Lock()
		defer srv.l.Unlock()
		return len(srv.pending) == 0
	})

	unlimited := pub.Builder().
		BuildEventName("itest.client-timeout").
		BuildSendOption(SendOptions().SetTimeout(0)).
		EmitAsync()
	for range 2 {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("监听者未收到请求")
		}
	}
	select {
	case <-unlimited.Done:
		t.Fatalf("本次发送已禁用客户端超时，却提前返回 %v", unlimited.Err)
	case <-time.After(2 * ttl):
	}
	close(release)
	release = nil
	select {
	case <-unlimited.Done:
		if unlimited.Err != nil {
			t.Fatal(unlimited.Err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("未收到回包")
	}
	waitFor(t, time.Second, "服务端结算两次请求", func() bool {
		srv.l.Lock()
		defer srv.l.Unlock()
		return len(srv.pending) == 0
	})
	select {
	case <-timed.Done:
		t.Fatal("迟到的回包重复结算了超时请求")
	default:
	}
}

// Close 之后不能偷偷重连。
// Dial 出来的 keepAlive goroutine 原本永远退不掉，Client 用完只能泄漏。
func TestClientCloseStopsReconnect(t *testing.T) {
	addr, srv := startServer(t, ServerOptions().SetHeartInterval(time.Second))
	c := Dial(addr, ClientOptions().
		SetName("closer").
		SetHeartInterval(time.Second).
		SetCheckInterval(200*time.Millisecond))

	waitFor(t, 10*time.Second, "连接建立", func() bool { return serviceCount(srv) == 1 })

	if err := c.Close(); err != nil {
		t.Logf("Close 返回: %v", err)
	}
	waitFor(t, 10*time.Second, "服务端连接清零", func() bool { return serviceCount(srv) == 0 })

	// 再跨几个重连周期，确认不会偷偷回来
	time.Sleep(time.Second)
	if n := serviceCount(srv); n != 0 {
		t.Fatalf("Close 之后又重连了，服务端连接数=%d", n)
	}
	if isConnected(c) {
		t.Fatal("Close 之后 isConnected 仍为 true")
	}
	// 幂等
	if err := c.Close(); err != nil {
		t.Fatalf("第二次 Close 应返回 nil，实际 %v", err)
	}
	// Close 之后 Emit 必须明确报错，而不是静默成功
	if err := c.Emit("itest.after-close"); err == nil {
		t.Fatal("Close 之后 Emit 应该报错")
	}
}

func TestClientCloseInterruptsHandshake(t *testing.T) {
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := listener.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	client := Dial(listener.Addr().String())
	defer client.Close()
	raw, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	peer := New(context.Background(), raw, nil)
	defer peer.Close()
	if _, err := peer.Read(time.Second); err != nil {
		t.Fatalf("读取客户端鉴权请求失败: %v", err)
	}

	// 保持对端连接打开且不回复鉴权，直到客户端主动关闭 socket。
	client.Close()
	if _, err := peer.Read(time.Second); !errors.Is(err, io.EOF) {
		t.Fatalf("客户端应在握手超时前关闭 socket，实际读错误: %v", err)
	}
}

// 直接检查发送队列，避免服务端按连接去重掩盖重复注册。
func TestConcurrentOnAndSetConn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := &Client{ctx: ctx, cancel: cancel, opt: ClientOptions().SetCoderType(coder.Msgp)}
	defer c.Close()
	socket, peer := net.Pipe()
	defer peer.Close()
	conn := New(ctx, socket, c)
	const count = 128
	start := make(chan struct{})
	results := make(chan error, count*2)
	for i := range count * 2 {
		go func() {
			<-start
			name := eventname.T(fmt.Sprintf("session.%d", i%count))
			results <- c.On(name, func() error { return nil })
		}()
	}
	close(start)
	c.SetConn(conn)
	for range count * 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	seen := make(map[eventname.T]bool)
	deadline := time.After(time.Second)
	for range count {
		select {
		case f := <-conn.sendChan:
			var req msg.Msg
			_, err := coder.Decode(coder.Msgp, f.body, &req)
			f.Release()
			if err != nil || req.T != msgtype.On || seen[req.EventName] {
				t.Fatalf("无效或重复注册: %+v, err=%v", req, err)
			}
			seen[req.EventName] = true
			c.session.Load().resolve(&msg.Msg{T: msgtype.Res, Seq: req.Seq})
		case <-deadline:
			t.Fatalf("仅收到 %d/%d 个注册请求", len(seen), count)
		}
	}
	waitForRegistration(t, c)
	if n := c.seq.Load(); n != count {
		t.Fatalf("期望 %d 个注册请求，收到 %d 个", count, n)
	}
}

type switchDuringEncode func()

func (switchConn switchDuringEncode) MarshalMsg(b []byte) ([]byte, error) {
	switchConn()
	return append(b, 1), nil // MessagePack 正整数 1
}

func TestEmitSelectsSessionAfterEncoding(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := &Client{ctx: ctx, cancel: cancel, opt: ClientOptions().SetCoderType(coder.Msgp)}
	defer c.Close()
	connect := func() {
		socket, peer := net.Pipe()
		t.Cleanup(func() { peer.Close() })
		if !c.SetConn(New(ctx, socket, c)) {
			t.Fatal("安装连接失败")
		}
	}
	connect()
	old := c.session.Load()
	call := c.EmitAsync("itest.encode", switchDuringEncode(connect))
	current := c.session.Load()
	if current == old {
		t.Fatal("参数编码期间未切换会话")
	}
	select {
	case result := <-call.Done:
		t.Fatalf("新连接收到请求前已结算: %v", result.Err)
	case f := <-current.conn.sendChan:
		defer f.Release()
		var req msg.Msg
		if _, err := coder.Decode(coder.Msgp, f.body, &req); err != nil {
			t.Fatal(err)
		}
		if req.T != msgtype.Req || req.Seq != call.Req.Seq || req.BodyCount != 1 || len(req.Data) != 1 || req.Data[0] != 1 {
			t.Fatalf("新连接收到意外请求: %+v", req)
		}
		current.resolve(&msg.Msg{T: msgtype.Res, Seq: req.Seq})
	case <-time.After(time.Second):
		t.Fatal("新连接未收到请求")
	}
	select {
	case result := <-call.Done:
		if result.Err != nil || c.seq.Load() != 1 || len(current.conn.sendChan) != 0 {
			t.Fatalf("请求应只发送一次并成功结算: seq=%d err=%v", c.seq.Load(), result.Err)
		}
	case <-time.After(time.Second):
		t.Fatal("新会话未结算请求")
	}
}

func TestRegistrationRetryUsesFreshCall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := &Client{ctx: ctx, cancel: cancel, opt: ClientOptions().SetCoderType(coder.Msgp)}
	defer c.Close()
	socket, peer := net.Pipe()
	defer peer.Close()
	conn := New(ctx, socket, c)
	c.SetConn(conn)
	s := c.session.Load()
	const name = "itest.retry"
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.on(s, name)
	}()
	next := func() *Call {
		t.Helper()
		select {
		case f := <-conn.sendChan:
			defer f.Release()
			var req msg.Msg
			if _, err := coder.Decode(coder.Msgp, f.body, &req); err != nil {
				t.Fatal(err)
			}
			s.mu.Lock()
			call := s.pending[req.Seq].call
			s.mu.Unlock()
			if call == nil || req.T != msgtype.On || req.EventName != name {
				t.Fatalf("注册请求异常: %+v", req)
			}
			return call
		case <-time.After(2 * time.Second):
			t.Fatal("未收到注册请求")
			return nil
		}
	}
	first := next()
	seq := first.Req.Seq
	retry := &msg.Msg{T: msgtype.Res, Seq: seq}
	setResponseError(retry, Err(errcode.InternalError, "retry"), source.Server)
	s.resolve(retry)
	second := next()
	if first == second || first.Done == second.Done || first.Req.Seq != seq || second.Req.Seq <= seq || second.Err != nil {
		t.Fatal("重试复用了上次注册的请求或结算状态")
	}
	s.resolve(&msg.Msg{T: msgtype.Res, Seq: second.Req.Seq})
	select {
	case <-done:
		s.mu.Lock()
		defer s.mu.Unlock()
		if _, ok := s.registered[name]; !ok || len(s.pending) != 0 {
			t.Fatal("重试成功后注册状态或待结算请求异常")
		}
	case <-time.After(time.Second):
		t.Fatal("收到成功 ACK 后注册任务未退出")
	}
}

func TestClientConnectionErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := &Client{ctx: ctx, cancel: cancel, opt: ClientOptions().SetCoderType(coder.Msgp)}
	defer c.Close()
	check := func(call *Call, want *msg.Error) {
		t.Helper()
		select {
		case result := <-call.Done:
			var detail *msg.Error
			if !errors.As(result.Err, &detail) || detail.Code != want.Code {
				t.Fatalf("期望错误码 %d，实际为 %v", want.Code, result.Err)
			}
			if !errors.Is(result.Err, ErrClient) || !errors.Is(result.Err, want) {
				t.Fatalf("期望 ErrClient 和 %v，实际为 %v", want, result.Err)
			}
		case <-time.After(time.Second):
			t.Fatal("请求未结算")
		}
	}
	check(c.EmitAsync("offline"), ErrClientNoConnect)
	socket, peer := net.Pipe()
	defer peer.Close()
	c.SetConn(New(ctx, socket, c))
	old := c.session.Load()
	c.SetConn(nil)
	stale := NewCall(&msg.Msg{T: msgtype.Req})
	old.sendCall(stale)
	check(stale, ErrClientConnReset)
	check(c.EmitAsync("offline"), ErrClientNoConnect)

	socket, peer = net.Pipe()
	defer peer.Close()
	c.SetConn(New(ctx, socket, c))
	pending := c.EmitAsync("pending")
	cause := errors.New("shutdown for test")
	c.CloseWithErr(cause)
	check(pending, ErrConnClosed)
	if !errors.Is(pending.Err, cause) {
		t.Fatalf("关闭原因丢失: %v", pending.Err)
	}
	check(c.EmitAsync("closed"), ErrConnClosed)
}

func TestRegistrationAckBeforeDisconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := &Client{ctx: ctx, cancel: cancel, opt: ClientOptions().SetCoderType(coder.Msgp).SetTimeout(time.Second)}
	defer c.Close()
	connect := func() *Conn {
		socket, peer := net.Pipe()
		t.Cleanup(func() { peer.Close() })
		conn := New(ctx, socket, c)
		if !c.SetConn(conn) {
			t.Fatal("安装连接失败")
		}
		return conn
	}
	readRequest := func(conn *Conn) msg.Msg {
		t.Helper()
		select {
		case f := <-conn.sendChan:
			defer f.Release()
			var req msg.Msg
			if _, err := coder.Decode(coder.Msgp, f.body, &req); err != nil {
				t.Fatal(err)
			}
			return req
		case <-time.After(time.Second):
			t.Fatal("未收到请求")
			return msg.Msg{}
		}
	}
	reply := func(conn *Conn, req msg.Msg) {
		t.Helper()
		body, err := coder.Encode(coder.Msgp, nil, &msg.Msg{T: msgtype.Res, Seq: req.Seq})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.HandleMsg(conn, body); err != nil {
			t.Fatal(err)
		}
	}

	const name = "itest.registration-ack"
	if err := c.On(name, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	original := connect()
	first := readRequest(original)
	reply(original, first)
	waitForRegistration(t, c)
	oldCall := c.EmitAsync(name)
	readRequest(original)

	replacement := connect()
	select {
	case result := <-oldCall.Done:
		if !errors.Is(result.Err, ErrClient) || !errors.Is(result.Err, ErrClientConnReset) {
			t.Fatalf("旧请求应收到连接切换错误，实际为 %v", result.Err)
		}
	case <-time.After(time.Second):
		t.Fatal("旧会话未结算请求")
	}
	second := readRequest(replacement)
	if second.T != msgtype.On || second.EventName != name || second.Seq <= oldCall.Req.Seq {
		t.Fatalf("新连接未沿用递增序号重新注册: %+v", second)
	}
	// 即使旧连接发来了与新请求同序号的 ACK，也不能确认新会话的订阅。
	reply(original, first)
	reply(original, second)
	c.disconnect(original)
	s := c.session.Load()
	if s == nil || s.conn != replacement {
		t.Fatal("迟到的断线通知清除了新会话")
	}
	s.mu.Lock()
	_, registered := s.registered[name]
	_, pending := s.pending[second.Seq]
	s.mu.Unlock()
	if registered || !pending {
		t.Fatal("旧连接的 ACK 影响了新会话")
	}
	reply(replacement, second)
	waitForRegistration(t, c)
}

func TestCallbackRepliesOnReceivingConnection(t *testing.T) {
	for _, name := range []string{"return", "panic"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c := &Client{}

			socket, peer := net.Pipe()
			defer peer.Close()
			original := New(ctx, socket, c)
			defer original.Close()
			c.session.Store(newSession(c, original))

			started, release := make(chan struct{}), make(chan struct{})
			tp, err := topic.New("itest.callback-reply")
			if err != nil {
				t.Fatal(err)
			}
			callback := func() error {
				close(started)
				<-release
				if name == "panic" {
					panic("callback failed")
				}
				return nil
			}
			c.topics = []*topicEntry{{tp: tp, methods: []*method{{function: reflect.ValueOf(callback)}}}}
			body, err := coder.Encode(coder.Msgp, nil, &msg.Msg{
				T: msgtype.Req, Seq: 42, EventName: tp.GetEventName(),
			})
			if err != nil {
				t.Fatal(err)
			}
			original.dispatchMsg(body)
			select {
			case <-started:
			case <-time.After(time.Second):
				close(release)
				t.Fatal("回调没有开始")
			}

			newSocket, newPeer := net.Pipe()
			defer newPeer.Close()
			replacement := New(ctx, newSocket, nil)
			defer replacement.Close()
			// 保留旧连接，直接观察响应进了哪条连接的发送队列。
			c.session.Store(newSession(c, replacement))
			close(release)

			select {
			case f := <-original.sendChan:
				defer f.Release()
				var reply msg.Msg
				if _, err := coder.Decode(coder.Msgp, f.body, &reply); err != nil {
					t.Fatal(err)
				}
				if reply.Seq != 42 || reply.T != msgtype.Res || (responseError(&reply, source.Client) != nil) != (name == "panic") {
					t.Fatalf("收到意外响应: %+v", reply)
				}
			case f := <-replacement.sendChan:
				f.Release()
				t.Fatal("旧回调响应进入了新连接的发送队列")
			case <-time.After(time.Second):
				t.Fatal("没有收到回调响应")
			}
		})
	}
}

// 同一个监听者被结算两次（比如先收到 Res，之后连接又断了触发断线收尾），
// 计数不能被减两次：uint64 下溢成天文数字后，pending 再也等不到 0，
// 只能靠 Timeout 收尾，发布者白等。
func TestSettleIsIdempotent(t *testing.T) {
	addr, srv := startServer(t, ServerOptions().SetTimeout(2*time.Second).SetHeartInterval(time.Second))
	sub := Dial(addr, ClientOptions().SetName("dup-sub").SetHeartInterval(time.Second))
	defer sub.Close()
	sub.On("itest.dup", func() error { return nil })
	waitFor(t, 10*time.Second, "监听者注册", func() bool { return listenerCount(srv) > 0 })

	srv.l.Lock()
	var subSID uint32
	for sid, s := range srv.services {
		if s.name == "dup-sub" {
			subSID = sid
		}
	}
	sc := &server_call{
		origin_sid:     subSID,
		origin_seq:     77,
		serverReqCount: 2, // 两个监听者：dup-sub 和一个幽灵
		settled:        map[uint32]struct{}{},
		targets:        []uint32{subSID, 999998},
	}
	srv.pending[999] = sc
	srv.l.Unlock()

	// 同一个 sid 结算三次：真实场景是"先收到它的 Res，之后它连接断了又触发断线收尾"
	for i := 0; i < 3; i++ {
		srv.settle(subSID, "dup-sub", &msg.Msg{T: msgtype.Res, Seq: 999})
	}
	// 重连后的 sid 不属于该请求的投递目标，不能占用剩余监听者的响应名额。
	srv.settle(999997, "reconnected-sub", &msg.Msg{T: msgtype.Res, Seq: 999})

	srv.l.Lock()
	left := sc.serverReqCount
	_, stillPending := srv.pending[999]
	srv.l.Unlock()

	// 只有一个监听者真正结算了，计数必须还剩 1，pending 必须还在
	if left != 1 {
		t.Fatalf("计数被多减了：期望剩 1，实际剩 %d（下溢会是个巨大的数）", left)
	}
	if !stillPending {
		t.Fatal("还有一个监听者没结算，pending 不该被提前删掉")
	}
}

// 大量在途请求 + 监听者断线：断线是罕见路径，收尾时扫全部 pending。
// 这个测试保证它不会退化成 quadratic，也不会让发布者等满 Timeout。
func TestListenerDeathReleasesManyPending(t *testing.T) {
	const n = 500
	const timeout = 10 * time.Second
	addr, srv := startServer(t, ServerOptions().SetTimeout(timeout).SetHeartInterval(time.Second))

	blocked := make(chan struct{}, n)
	sub := Dial(addr, ClientOptions().
		SetName("slow-many").
		SetHeartInterval(time.Second).
		SetCheckInterval(100*time.Millisecond))
	defer sub.Close()
	sub.On("itest.manyslow", func(i int) error {
		blocked <- struct{}{}
		time.Sleep(30 * time.Second)
		return nil
	})

	pub := Dial(addr, ClientOptions().SetName("pub-many").SetCheckInterval(200*time.Millisecond))
	defer pub.Close()
	waitFor(t, 10*time.Second, "发布者连接", func() bool { return isConnected(pub) })
	waitFor(t, 10*time.Second, "监听者注册", func() bool { return listenerCount(srv) > 0 })

	calls := make([]*Call, 0, n)
	for i := 0; i < n; i++ {
		calls = append(calls, pub.EmitAsync("itest.manyslow", i))
	}
	// 确认请求确实都到了监听者手里（服务端也已经全部登记进 pending）
	for i := 0; i < n; i++ {
		select {
		case <-blocked:
		case <-time.After(10 * time.Second):
			t.Fatalf("只有 %d/%d 条请求到达监听者", i, n)
		}
	}
	waitFor(t, 10*time.Second, "pending 全部登记", func() bool {
		srv.l.Lock()
		defer srv.l.Unlock()
		return len(srv.pending) >= n
	})

	start := time.Now()
	sub.Close() // 带着 n 条未完成的请求断线

	var done, failed int
	for _, c := range calls {
		select {
		case cc := <-c.Done:
			done++
			if cc.Err != nil {
				failed++
			}
		case <-time.After(timeout * 2 / 5):
			t.Fatalf("只结算了 %d/%d 条，耗时 %v", done, n, time.Since(start).Round(time.Millisecond))
		}
	}
	cost := time.Since(start)
	if failed != n {
		t.Fatalf("期望 %d 条全部报错，实际失败 %d 条", n, failed)
	}
	srv.l.Lock()
	left := len(srv.pending)
	srv.l.Unlock()
	if left != 0 {
		t.Fatalf("pending 没清干净，还剩 %d 条", left)
	}
	t.Logf("%d 条在途请求随监听者断线全部结算，耗时 %v", n, cost.Round(time.Millisecond))
}

func TestServerShutdownInterruptsHandshake(t *testing.T) {
	addr, srv := startServer(t)
	var peer net.Conn
	waitFor(t, time.Second, "TCP 连接建立", func() bool {
		var err error
		peer, err = net.DialTimeout("tcp", addr, 100*time.Millisecond)
		return err == nil
	})
	defer peer.Close()
	waitFor(t, time.Second, "服务端开始处理连接", func() bool {
		return srv.sid.Load() > 0
	})

	// 保持连接打开且不发鉴权请求，验证服务端主动关闭。
	done := make(chan error, 1)
	go func() { done <- srv.Shutdown() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Shutdown 返回错误: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Shutdown 仍在等待未完成的握手")
	}

	if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var buf [1]byte
	if _, err := peer.Read(buf[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("服务端应关闭握手 socket，实际读错误: %v", err)
	}
}

// Shutdown 必须把服务端彻底收干净：accept 循环退出、连接断开、pending 清零、
// 端口释放、幂等。原来 listen() 里 Accept 出错是裸 continue，
// 没有关 listener 的地方，所以那个循环永远退不出去。
func TestServerShutdown(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(ServerOptions().SetHeartInterval(time.Second))
	listenDone := make(chan struct{})
	go func() {
		srv.Listen(addr)
		close(listenDone)
	}()

	waitFor(t, 10*time.Second, "端口可用", func() bool {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			return false
		}
		c.Close()
		return true
	})

	sub := Dial(addr, ClientOptions().
		SetName("sub-shutdown").
		SetHeartInterval(time.Second).
		SetCheckInterval(10*time.Second))
	defer sub.Close()
	sub.On("itest.shutdown", func() error { return nil })

	pub := Dial(addr, ClientOptions().
		SetName("pub-shutdown").
		SetCheckInterval(10*time.Second))
	defer pub.Close()

	waitFor(t, 10*time.Second, "两条连接就绪", func() bool { return serviceCount(srv) == 2 })
	waitFor(t, 5*time.Second, "发布者连接", func() bool { return isConnected(pub) })
	waitForRegistration(t, sub)
	if err := pub.Emit("itest.shutdown"); err != nil {
		t.Fatalf("Shutdown 前链路不通: %v", err)
	}

	start := time.Now()
	if err := srv.Shutdown(); err != nil {
		t.Fatalf("Shutdown 返回错误: %v", err)
	}
	t.Logf("Shutdown 耗时 %v", time.Since(start).Round(time.Millisecond))

	// 阻塞在 Listen 里的调用必须返回
	select {
	case <-listenDone:
	case <-time.After(10 * time.Second):
		t.Fatal("Shutdown 之后 Listen 没有返回")
	}

	srv.l.Lock()
	conns := len(srv.services)
	pending := len(srv.pending)
	listeners := len(srv.listeners)
	srv.l.Unlock()
	if conns != 0 || pending != 0 || listeners != 0 {
		t.Fatalf("没收干净：services=%d pending=%d listeners=%d", conns, pending, listeners)
	}
	if !srv.IsShutdown() {
		t.Fatal("IsShutdown 应为 true")
	}

	// 客户端必须感知到断连，本地挂着的 Call 也会被结算
	waitFor(t, 10*time.Second, "客户端检测到断连",
		func() bool { return !isConnected(pub) && !isConnected(sub) })

	// 端口必须能重新绑定，证明 listener 真的关了
	l2, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("端口没释放: %v", err)
	}
	if err = l2.Close(); err != nil {
		t.Fatal(err)
	}

	// 幂等
	if err = srv.Shutdown(); err != nil {
		t.Fatalf("第二次 Shutdown 应返回 nil，实际 %v", err)
	}

	// 已关闭的服务端：Emit 必须报错，不能静默成功
	if err = pub.Emit("itest.shutdown"); err == nil {
		t.Fatal("服务端已关闭，Emit 应该报错")
	} else {
		t.Logf("关闭后 Emit: %v", err)
	}

	// 已关闭的服务端：Listen 不再 panic，记日志后直接返回
	second := make(chan struct{})
	go func() {
		srv.Listen(addr)
		close(second)
	}()
	select {
	case <-second:
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown 之后 Listen 应当立即返回")
	}
}

// EmitSomeOne（ReqRandOne）必须随机选一个监听者，只投递给它：
// 每次恰好一个回调执行，其余监听者不执行。
func TestEmitSomeOneOnlyOneListener(t *testing.T) {
	addr, srv := startServer(t, ServerOptions().SetHeartInterval(time.Second))

	const subCount = 4
	var counts [subCount]atomic.Int32

	for i := 0; i < subCount; i++ {
		idx := i
		sub := Dial(addr, ClientOptions().
			SetName(fmt.Sprintf("sub%d", idx)).
			SetHeartInterval(time.Second).
			SetCheckInterval(200*time.Millisecond))
		defer sub.Close()
		sub.On("itest.randone", func() error {
			counts[idx].Add(1)
			return nil
		})
	}

	waitFor(t, 5*time.Second, "所有订阅者注册完成", func() bool {
		return listenerCount(srv) == subCount
	})

	pub := Dial(addr, ClientOptions().
		SetName("pub-randone").
		SetHeartInterval(time.Second).
		SetCheckInterval(200*time.Millisecond))
	defer pub.Close()
	waitFor(t, 5*time.Second, "发布者连接建立", func() bool { return isConnected(pub) })

	const n = 200
	for i := 0; i < n; i++ {
		if err := pub.EmitSomeOne("itest.randone"); err != nil {
			t.Fatalf("第 %d 次 EmitSomeOne 失败: %v", i, err)
		}
	}

	var total int32
	executed := 0
	loaded := make([]int32, subCount)
	for i := 0; i < subCount; i++ {
		c := counts[i].Load()
		total += c
		loaded[i] = c
		if c > 0 {
			executed++
		}
	}
	if total != n {
		t.Fatalf("回调总执行次数 %d != %d，说明不是每次恰好一个监听者执行", total, n)
	}
	// 随机性：200 次随机选 4 个，几乎不可能只有一个订阅者被执行过。
	if executed < 2 {
		t.Fatalf("随机性可疑：%d 次里只有 %d 个订阅者被执行过", n, executed)
	}
	t.Logf("总执行 %d 次，分布: %v", total, loaded)
}

// EmitFastest（ReqFastest）必须广播给所有监听者、但只采用最快那个的响应：
// 快的先回，发布者拿到快的错误；慢的虽然也执行了回调，但其结果被丢弃。
func TestEmitFastestUsesFastest(t *testing.T) {
	addr, srv := startServer(t, ServerOptions().SetHeartInterval(time.Second))

	names := []string{"fast", "mid", "slow"}
	delays := []time.Duration{50 * time.Millisecond, 300 * time.Millisecond, 600 * time.Millisecond}
	var executed [3]atomic.Int32

	for i := 0; i < 3; i++ {
		idx := i
		sub := Dial(addr, ClientOptions().
			SetName(names[idx]).
			SetHeartInterval(time.Second).
			SetCheckInterval(200*time.Millisecond))
		defer sub.Close()
		sub.On("itest.fastest", func() error {
			executed[idx].Add(1)
			time.Sleep(delays[idx])
			return fmt.Errorf("from-%s", names[idx])
		})
	}

	waitFor(t, 5*time.Second, "所有订阅者注册完成", func() bool {
		return listenerCount(srv) == 3
	})

	pub := Dial(addr, ClientOptions().
		SetName("pub-fastest").
		SetHeartInterval(time.Second).
		SetCheckInterval(200*time.Millisecond))
	defer pub.Close()
	waitFor(t, 5*time.Second, "发布者连接建立", func() bool { return isConnected(pub) })

	err := pub.EmitFastest("itest.fastest")
	if err == nil {
		t.Fatal("期望返回错误，实际 nil")
	}
	if !strings.Contains(err.Error(), "from-fast") {
		t.Fatalf("期望采用最快监听器(fast)的结果，实际: %v", err)
	}
	if strings.Contains(err.Error(), "from-mid") || strings.Contains(err.Error(), "from-slow") {
		t.Fatalf("不该包含慢监听器的结果（谁先返回用谁），实际: %v", err)
	}

	// 所有监听器都执行了回调（广播），等最慢的也跑完
	waitFor(t, 2*time.Second, "所有监听器都执行", func() bool {
		return executed[0].Load() > 0 && executed[1].Load() > 0 && executed[2].Load() > 0
	})
}

func TestClientHandshakeFailureBackoff(t *testing.T) {
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := listener.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	rejection, err := coder.Encode(coder.Msgp, nil, &msg.MsgVerifyRes{Err: "invalid secret"})
	if err != nil {
		t.Fatal(err)
	}

	const interval = 40 * time.Millisecond
	client := Dial(listener.Addr().String(), ClientOptions().SetCheckInterval(interval))
	defer client.Close()

	var rejectedAt time.Time
	for attempt := range 3 {
		raw, err := listener.Accept()
		if err != nil {
			t.Fatalf("等待第 %d 次拨号: %v", attempt+1, err)
		}
		acceptedAt := time.Now()
		peer := New(context.Background(), raw, nil)
		defer peer.Close()

		if attempt > 0 {
			want := interval << attempt
			if delay := acceptedAt.Sub(rejectedAt); delay < want {
				t.Fatalf("第 %d 次拨号前只等了 %v，期望至少 %v", attempt+1, delay, want)
			}
		}
		if _, err := peer.Read(time.Second); err != nil {
			t.Fatalf("读取鉴权请求: %v", err)
		}
		rejectedAt = time.Now()
		if err := peer.WriteToConn(time.Second, rejection); err != nil {
			t.Fatalf("发送鉴权拒绝响应: %v", err)
		}
	}
}
