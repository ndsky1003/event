package event

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/antlabs/timer"
	"github.com/ndsky1003/event/v2/errcode"
	"github.com/ndsky1003/event/v2/eventname"
	"github.com/ndsky1003/event/v2/msg"
	"github.com/ndsky1003/event/v2/msgtype"
	"github.com/ndsky1003/event/v2/source"
)

// session 只服务一条连接。注册重试、回包和超时都在原会话上完成。
type session struct {
	client *Client
	conn   *Conn

	mu         sync.Mutex
	registered map[eventname.T]struct{}
	pending    map[uint64]pendingCall // nil 表示已停止，禁止再添加请求
	callTimer  timer.Timer
}

type pendingCall struct {
	call    *Call
	timeout interface{ Stop() bool }
}

func newSession(c *Client, conn *Conn) *session {
	return &session{
		client:     c,
		conn:       conn,
		registered: make(map[eventname.T]struct{}),
		pending:    make(map[uint64]pendingCall),
	}
}

// stop 摘走所有未完成请求。之后到达的回包或超时无法再次结算。
func (s *session) stop(err error) {
	s.mu.Lock()
	calls := s.pending
	s.pending = nil
	if s.callTimer != nil {
		s.callTimer.Stop()
	}
	s.mu.Unlock()

	s.conn.Close()
	for _, p := range calls {
		if p.timeout != nil {
			p.timeout.Stop()
		}
		p.call.Err = err
		p.call.done()
	}
}

// on 只在本会话中重试。每次复制请求，使用独立的序号、错误和完成通知。
func (s *session) on(req msg.Msg) {
	for s.conn.ctx.Err() == nil {
		attempt := req
		call := NewCall(&attempt)
		s.sendCall(call)
		<-call.Done
		if call.Err == nil || errors.Is(call.Err, ErrClientNoConnect) ||
			errors.Is(call.Err, ErrClientConnReset) || errors.Is(call.Err, ErrConnClosed) {
			return
		}
		select {
		case <-s.conn.ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
			slog.Error("register topic", "topic", req.EventName, "err", call.Err)
		}
	}
}

// resolve 把响应结算到对应的 Call 上
func (s *session) resolve(got *msg.Msg) {
	detail := responseError(got, source.Client)
	s.mu.Lock()
	call := s.takePendingLocked(got.Seq)
	if call != nil && call.Req.T == msgtype.On && detail == nil {
		s.registered[call.Req.EventName] = struct{}{}
	}
	s.mu.Unlock()
	if call == nil {
		return
	}
	call.Res = got
	if detail != nil {
		// 按来源恢复本地错误链，调试开关只影响错误文本。
		if detail.Source == source.Client {
			detail = detail.WithCause(append([]error{ErrClient}, detail.Unwrap()...)...)
		} else {
			causes := append([]error{ErrServer}, detail.Unwrap()...)
			if detail.Source == source.RemoteClient {
				causes = append(causes, ErrRemoteClient)
			}
			detail = detail.WithCause(causes...)
		}
		call.Err = detail
	}
	call.done()
}

// takePendingLocked 取走请求的结算权。调用方持有 mu。
func (s *session) takePendingLocked(seq uint64) *Call {
	pending, ok := s.pending[seq]
	if !ok {
		return nil
	}
	delete(s.pending, seq)
	if pending.timeout != nil {
		pending.timeout.Stop()
	}
	return pending.call
}

func (s *session) failCall(seq uint64, err error) {
	s.mu.Lock()
	call := s.takePendingLocked(seq)
	s.mu.Unlock()
	if call != nil {
		call.Err = err
		call.done()
	}
}

func (s *session) sendCall(call *Call) {
	ttl := time.Duration(call.Req.TimeOut)
	if err := s.track(call); err != nil {
		call.Err = connectionError(err)
		call.done()
		return
	}
	seq := call.Req.Seq
	if err := writeClientMessage(s.conn, call.Req); err != nil {
		s.failCall(seq, err)
	} else if ttl > 0 {
		s.scheduleCallTimeout(seq, ttl)
	}
}

// track 在写入前登记请求。选择会话后如果已切换连接，不能再把请求交给旧会话。
func (s *session) track(call *Call) *msg.Error {
	if s == nil {
		return ErrClientNoConnect
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client.closed.Load() {
		return ErrConnClosed
	}
	if s.pending == nil || s.client.session.Load() != s {
		return ErrClientConnReset
	}
	seq := s.client.seq.Add(1)
	call.Req.Seq = seq
	s.pending[seq] = pendingCall{call: call}
	return nil
}

const wheelTick = 10 * time.Millisecond
const maxWheelTTL = (1<<32 - 2) * wheelTick

// scheduleCallTimeout 从入队成功后开始计时。若回包或断线已结算请求，则无需计时。
func (s *session) scheduleCallTimeout(seq uint64, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pending, ok := s.pending[seq]
	if !ok {
		return
	}

	expire := func() {
		s.failCall(seq, clientFailure(errcode.DeadlineExceeded, "waiting for response", context.DeadlineExceeded))
	}
	if s.callTimer == nil && ttl >= wheelTick && ttl <= maxWheelTTL {
		s.callTimer = timer.NewTimer()
		go s.callTimer.Run()
	}
	pending.timeout = afterTimeout(s.callTimer, ttl, expire)
	s.pending[seq] = pending
}

// afterTimeout 两端使用相同的时间轮精度。超出时间轮范围时使用 Go 定时器。
func afterTimeout(wheel timer.Timer, ttl time.Duration, expire func()) timer.TimeNoder {
	if ttl < wheelTick || ttl > maxWheelTTL {
		return time.AfterFunc(ttl, expire)
	}
	// 时间轮按整格截断，先向上取整。
	return wheel.AfterFunc(ttl+wheelTick-1, expire)
}
