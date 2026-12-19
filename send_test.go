package event

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ndsky1003/event/v2/coder"
	"github.com/ndsky1003/event/v2/errcode"
	"github.com/ndsky1003/event/v2/flags"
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
	requireCode(t, c.Send(""), errcode.InvalidArgs)
	requireCode(t, c.Send("event", make([]any, 128)...), errcode.InvalidArgs)
	requireCode(t, c.Send("event"), errcode.NotConnected)
	socket, peer := net.Pipe()
	defer peer.Close()
	conn := New(ctx, socket, c)
	c.SetConn(conn)
	b := c.Builder().BuildReqRandOne().BuildEventName("event").BuildSendOption(SendOptions().SetCoderType(coder.Raw))
	requireCode(t, b.BuildArgs("wrong").Send(), errcode.EncodeError)
	requireCode(t, b.BuildArgs(make([]byte, maxFrameSize)).Send(), errcode.EncodeError)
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
		if err != nil || m.T != msgtype.Send || m.TimeOut != 0 || m.Seq != 0 || m.Coder != coder.Raw || !m.Flag.Has(flags.Debug) {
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
	requireCode(t, c.Send("event"), errcode.Closed)
}

func TestSendCallbackLogs(t *testing.T) {
	for _, debug := range []bool{true, false} {
		t.Run(map[bool]string{true: "debug", false: "plain"}[debug], func(t *testing.T) {
			file, err := os.CreateTemp(t.TempDir(), "callback")
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(file, nil)))
			defer slog.SetDefault(prev)
			c := &Client{opt: ClientOptions().SetName("listener").SetCoderType(coder.JSON)}
			for _, fn := range []any{
				func(int) error { return nil },
				func(string) error { return errors.New("business failure") },
				func(string) error { panic("panic failure") },
				func(string) error { runtime.Goexit(); return nil },
			} {
				if err := c.On("notify", fn); err != nil {
					t.Fatal(err)
				}
			}
			m, err := c.buildReq(msgtype.Send, "notify", *SendOptions().SetDebug(debug), "text")
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				c.func_call(nil, &m)
			}()
			<-done
			data, err := os.ReadFile(file.Name())
			if err != nil {
				t.Fatal(err)
			}
			log := string(data)
			if strings.Count(log, "send callback failed") != 1 || strings.Count(log, "panic failure") != 1 || strings.Contains(log, "write res") {
				t.Fatalf("通知应只记录一次错误且不回包: %s", log)
			}
			for _, part := range []string{"decode func", "business failure", "回调异常退出", "event=notify"} {
				if !strings.Contains(log, part) {
					t.Fatalf("日志缺少 %q: %s", part, log)
				}
			}
			for _, part := range []string{"stage:decode", "stage:invoke", "client:listener"} {
				if strings.Contains(log, part) != debug {
					t.Fatalf("调试设置未生效: %s", log)
				}
			}
		})
	}
}
