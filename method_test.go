package event

import (
	"context"
	"net"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ndsky1003/event/v2/msg"
	"github.com/ndsky1003/event/v2/msgtype"
)

// 直接读取监听端回包，避免客户端和服务端的计时器先结算。
func runCallbacks(t *testing.T, ttl time.Duration, callbacks ...func() error) *Error {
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
		return responseError(res)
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
			if err == nil || err.Code != RemoteClientHandlerPanic || stage.Load() != 2 {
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
	if err == nil || err.Code != RemoteClientTimeout || stage.Load() != 2 {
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
	if err == nil || err.Code != RemoteClientInternal || ran.Load() {
		t.Fatalf("Goexit 结算异常: %v", err)
	}
}
