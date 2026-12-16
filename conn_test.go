package event

import (
	"context"
	"errors"
	"math"
	"net"
	"os"
	"testing"
	"time"
)

func TestConnInfiniteTimeoutFactorsUseDefaults(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()

	opt := ConnOptions().
		SetHeartInterval(40 * time.Millisecond).
		SetReadTimeoutFactor(math.Inf(1)).
		SetWriteTimeoutFactor(math.Inf(1))
	c := New(context.Background(), a, nil, opt)
	defer c.Close()

	const want = 88 * time.Millisecond
	if c.readTimeout != want || c.writeTimeout != want {
		t.Fatalf("读写超时应为 %v，实际为 %v 和 %v", want, c.readTimeout, c.writeTimeout)
	}
}

// 连接关掉之后 write 必须返回真错误。
// 返回 nil 的话，上层 writeLocked 会以为"已经发出去了"，
// 消息其实没进发送队列 —— 静默丢数据。
func TestConnWriteAfterCloseIsNotSilentlyOK(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()

	c := New(context.Background(), a, nil, ConnOptions().SetHeartInterval(time.Second))
	if err := c.Close(); err != nil {
		t.Fatalf("Close 返回错误: %v", err)
	}

	if err := c.Write([]byte{1, 2, 3}); err == nil {
		t.Fatal("连接已关闭，write 不能返回 nil")
	} else if !errors.Is(err, ErrConnClosed) {
		t.Fatalf("期望 ErrConnClosed，实际 %v", err)
	}

	// Close 幂等：第二次不报错，且原因不会被覆盖
	if err := c.Close(); err != nil {
		t.Fatalf("第二次 Close 应返回 nil，实际 %v", err)
	}
	if err := c.CloseWithError(errors.New("later")); err != nil {
		t.Fatalf("第二次 CloseWithError 应返回 nil，实际 %v", err)
	}
	if err := c.Err(); !errors.Is(err, ErrConnClosed) {
		t.Fatalf("第一个关闭原因必须保留，实际 %v", err)
	}
	if !c.IsClosed() {
		t.Fatal("IsClosed 应为 true")
	}
}

// 帧超过上限必须被拒掉，而不是把长度字段写截断、把字节流搞乱。
func TestConnOversizedFrameRejected(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()

	c := New(context.Background(), a, nil, ConnOptions().SetHeartInterval(time.Second))
	defer c.Close()

	if _, err := newFrame(flag_msg, make([]byte, maxFrameSize+1)); err == nil {
		t.Fatal("超限帧应该被拒绝")
	}
	if f, err := newFrame(flag_msg, make([]byte, maxFrameSize)); err != nil {
		t.Fatalf("刚好到上限的帧不该被拒: %v", err)
	} else {
		f.Release()
	}
}

func TestConnWriteTimeoutReleasesBatchBuffers(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()

	opt := ConnOptions().SetHeartInterval(time.Second).SetWriteTimeoutFactor(0.02)
	c := New(context.Background(), a, nil, opt)
	defer c.Close()

	for range 2 {
		if err := c.Write(make([]byte, maxFrameSize)); err != nil {
			t.Fatalf("待发帧入队失败: %v", err)
		}
	}

	// 对端保持连接且不读，让整个批次触发写超时。
	if err := c.Serve(); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("期望写超时，实际为 %v", err)
	}
	if c.bufs != nil {
		t.Fatal("写泵退出后仍持有批量缓冲切片")
	}
}
