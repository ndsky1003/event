package event

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/ndsky1003/event/v2/coder"
	"github.com/ndsky1003/event/v2/msgtype"
)

func TestSendBroadcast(t *testing.T) {
	addr, srv := startServer(t)
	connect := func() *Client {
		c := Dial(addr, ClientOptions().SetCheckInterval(20*time.Millisecond))
		t.Cleanup(func() { c.Close() })
		return c
	}
	const name = "notify"
	release := make(chan struct{}, 2)
	defer close(release)
	received := make(chan int, 8)
	for i := range 2 {
		sub := connect()
		if err := sub.On(name, func(value string) error {
			if value == "reload" {
				received <- i
			}
			<-release
			return errors.New("ignored")
		}); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err := sub.On("/^notify$/", func(_ []string, value string) error {
				received <- 2
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		waitForRegistration(t, sub)
	}
	pub := connect()
	waitForRegistration(t, pub)
	done := make(chan error, 1)
	go func() { done <- pub.Send(name, "reload") }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Send 等待了远端回调")
	}
	seen := map[int]bool{}
	for len(seen) < 2 {
		select {
		case i := <-received:
			if seen[i] || i == 2 {
				t.Fatalf("重复投递或回调顺序异常: %d", i)
			}
			seen[i] = true
		case <-time.After(2 * time.Second):
			t.Fatal("未广播给全部监听者")
		}
	}
	srv.l.Lock()
	pending := len(srv.pending)
	srv.l.Unlock()
	if pending != 0 || srv.seq.Load() != 0 {
		t.Fatal("通知不应登记服务端请求或分配序号")
	}
	release <- struct{}{}
	release <- struct{}{}
	select {
	case i := <-received:
		if i != 2 {
			t.Fatal("同一连接收到重复投递")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("首个回调返回错误后未执行正则回调")
	}
}

func TestSendLocalResult(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := &Client{ctx: ctx, cancel: cancel, opt: ClientOptions().SetCoderType(coder.Msgp).SetTimeout(time.Second)}
	defer c.Close()
	requireCode(t, c.Send(""), ClientInvalidArgs)
	requireCode(t, c.Send("event", make([]any, 128)...), ClientInvalidArgs)
	requireCode(t, c.Send("event"), ClientNotConnected)
	socket, peer := net.Pipe()
	defer peer.Close()
	conn := New(ctx, socket, c)
	c.SetConn(conn)
	b := c.Builder().BuildReqRandOne().BuildEventName("event").BuildSendOption(SendOptions().SetCoderType(coder.Raw))
	requireCode(t, b.BuildArgs("wrong").Send(), ClientEncodeError)
	if err := b.BuildArgs(make([]byte, maxFrameSize)).Send(); err == nil {
		t.Fatal("超长通知应返回本地错误")
	}
	if err := b.BuildArgs([]byte("ok")).Send(); err != nil {
		t.Fatal(err)
	}
	s := c.session.Load()
	if c.seq.Load() != 0 || len(s.pending) != 0 || s.callTimer != nil {
		t.Fatal("通知不应分配序号、登记请求或启动定时器")
	}
	select {
	case f := <-conn.sendChan:
		defer f.Release()
		m, err := decodeFrame(f.body)
		if err != nil || m.T != msgtype.Send || m.TimeOut != 0 || m.Seq != 0 || m.Coder != coder.Raw || m.Flag != 0 {
			t.Fatalf("通知帧异常: %v %v", m, err)
		}
		listener := &Client{}
		if err := listener.On("event", func([]byte) error { return errors.New("ignored") }); err != nil {
			t.Fatal(err)
		}
		listener.func_call(conn, m)
		if len(conn.sendChan) != 0 {
			t.Fatal("通知不应产生响应")
		}
	default:
		t.Fatal("未收到本地通知帧")
	}
	c.Close()
	requireCode(t, c.Send("event"), ClientClosed)
}
