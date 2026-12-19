package event

import (
	"context"
	"fmt"
	"net"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ndsky1003/event/v2/coder"
	"github.com/ndsky1003/event/v2/errcode"
	"github.com/ndsky1003/event/v2/msg"
	"github.com/ndsky1003/event/v2/msgtype"
	"github.com/ndsky1003/event/v2/source"
	"github.com/tinylib/msgp/msgp"
)

// 直接读取监听端回包，避免客户端和服务端的计时器先结算。
func runCallbacks(t *testing.T, ttl time.Duration, callbacks ...func() error) *msg.Error {
	t.Helper()
	c := &Client{}
	for _, fn := range callbacks {
		if err := c.On("test", fn); err != nil {
			t.Fatal(err)
		}
	}
	socket, peer := net.Pipe()
	defer peer.Close()
	conn := New(context.Background(), socket, c)
	defer conn.Close()
	go c.func_call(conn, &msg.Msg{T: msgtype.Req, Seq: 7, TimeOut: int64(ttl), EventName: "test"})
	select {
	case f := <-conn.sendChan:
		defer f.Release()
		res, err := decodeFrame(f.body)
		if err != nil || res.T != msgtype.Res || res.Seq != 7 {
			t.Fatalf("回调响应异常: %v %v", res, err)
		}
		return responseError(res, source.Client)
	case <-time.After(2 * time.Second):
		t.Fatal("未收到监听端回包")
		return nil
	}
}

func TestCallbackPanicIsolation(t *testing.T) {
	for _, ttl := range []time.Duration{0, time.Second} {
		t.Run(ttl.String(), func(t *testing.T) {
			var stage atomic.Int32
			err := runCallbacks(t, ttl,
				func() error { stage.Store(1); panic("boom") },
				func() error { stage.CompareAndSwap(1, 2); return nil },
			)
			if err == nil || err.Code != errcode.HandlerPanic || stage.Load() != 2 {
				t.Fatalf("panic 后未按顺序执行后续回调: %v, stage=%d", err, stage.Load())
			}
		})
	}
}

func TestCallbackSharedDeadline(t *testing.T) {
	const ttl = 300 * time.Millisecond
	release := make(chan struct{})
	defer close(release)
	var stage atomic.Int32
	start := time.Now()
	err := runCallbacks(t, ttl,
		func() error { time.Sleep(150 * time.Millisecond); stage.Store(1); return nil },
		func() error { stage.CompareAndSwap(1, 2); <-release; return nil },
		func() error { stage.Store(3); return nil },
	)
	elapsed := time.Since(start)
	if err == nil || err.Source != source.RemoteClient || err.Code != errcode.DeadlineExceeded || stage.Load() != 2 {
		t.Fatalf("超时后应跳过后续回调: %v, stage=%d", err, stage.Load())
	}
	if elapsed < ttl || elapsed > ttl+120*time.Millisecond {
		t.Fatalf("回调未共享 %v 的总预算，实际等待 %v", ttl, elapsed)
	}
}

func TestTimedCallbackGoexit(t *testing.T) {
	var ran atomic.Bool
	err := runCallbacks(t, time.Second,
		func() error { runtime.Goexit(); return nil },
		func() error { ran.Store(true); return nil },
	)
	if err == nil || err.Code != errcode.InternalError || ran.Load() {
		t.Fatalf("Goexit 结算异常: %v", err)
	}
}

// 模拟 msgp 为含时间字段的结构体生成的 map 编解码方法。
type timedArgument struct {
	At time.Time
}

func (a *timedArgument) MarshalMsg(b []byte) ([]byte, error) {
	b = msgp.AppendMapHeader(b, 1)
	b = msgp.AppendString(b, "At")
	return msgp.AppendTime(b, a.At), nil
}

func (a *timedArgument) UnmarshalMsg(b []byte) ([]byte, error) {
	_, b, err := msgp.ReadMapHeaderBytes(b)
	if err != nil {
		return nil, err
	}
	_, b, err = msgp.ReadStringBytes(b)
	if err != nil {
		return nil, err
	}
	a.At, b, err = msgp.ReadTimeBytes(b)
	return b, err
}

func TestCallbackPointerArguments(t *testing.T) {
	addr, _ := startServer(t)
	c := Dial(addr, ClientOptions().SetCheckInterval(20*time.Millisecond))
	defer c.Close()
	requireSource(t, c.On("pointer", func(**timedArgument) error { return nil }), errcode.InvalidArgs, source.Client)
	want := &timedArgument{At: time.Unix(1700000000, 123456789).UTC()}
	var calls atomic.Int32
	err := c.On("pointer", func(first *timedArgument, empty *timedArgument, last timedArgument, missing *timedArgument) error {
		if first == nil || !first.At.Equal(want.At) || !last.At.Equal(want.At) ||
			empty == nil || !empty.At.IsZero() || missing == nil || !missing.At.IsZero() {
			return fmt.Errorf("参数解码异常: %v %v %v %v", first, empty, last, missing)
		}
		calls.Add(1)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	waitForRegistration(t, c)
	for _, ct := range []coder.T{coder.Msgp, coder.JSON} {
		err := c.Builder().BuildEventName("pointer").BuildSendOption(SendOptions().SetCoderType(ct).SetTimeout(2*time.Second)).BuildArgs(want, (*timedArgument)(nil), want).Emit()
		if err != nil {
			t.Fatalf("%s: %v", ct, err)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("回调执行 %d 次", calls.Load())
	}
}
