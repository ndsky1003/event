package event

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ndsky1003/event/v2/coder"
	"github.com/ndsky1003/event/v2/eventname"
	"github.com/ndsky1003/event/v2/flags"
	"github.com/ndsky1003/event/v2/msg"
	"github.com/ndsky1003/event/v2/msgtype"
)

// Client 保存跨重连的订阅和单调递增的请求序号。
type Client struct {
	url    string
	seq    atomic.Uint64
	opt    *ClientOption
	closed atomic.Bool
	ctx    context.Context
	cancel context.CancelFunc
	dialer net.Dialer

	// rwl 保护 topics，并串行化会话切换与 On。收发只需原子读取当前会话。
	rwl     sync.RWMutex
	topics  []*topicEntry
	session atomic.Pointer[session]
}

func Dial(url string, opts ...*ClientOption) *Client {
	c := &Client{url: url}
	c.opt = ClientOptions().
		SetName("").
		SetCheckInterval(2 * time.Second).
		SetHeartInterval(10 * time.Second).
		SetSecret("").
		SetIsWrapError(true).
		SetCoderType(coder.Msgp).
		merges(opts...)
	c.ctx, c.cancel = context.WithCancel(context.TODO())

	go c.keepAlive()
	return c
}

// maxBackoffFactor 重连退避的上限倍数：拨号/握手连续失败时，间隔从
// check_interval 指数翻倍，封顶到 check_interval * maxBackoffFactor（默认 2s → 32s）。
const maxBackoffFactor = 16

// keepAlive 拨号 → 握手 → 跑连接 → 断了再连。
// 心跳与断连检测已经下沉到 Conn 的看门狗，这里不再发应用层 Ping。
// 拨号/握手失败时指数退避（避免服务器不可达时疯狂重试刷日志），
// 连接成功建立过则退避归零。Close 之后退出，不再重连。
func (this *Client) keepAlive() {
	interval := *this.opt.check_interval
	backoff := interval
	maxBackoff := interval * maxBackoffFactor
	for {
		select {
		case <-this.ctx.Done():
			return
		default:
		}
		conn, err := this.connect(this.ctx)
		if conn != nil {
			this.disconnect(conn)
		}
		if err != nil {
			slog.Error("keepAlive", "err", err)
		}

		// 拨号/握手失败则指数退避，成功建立过则归零
		if conn == nil {
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		} else {
			backoff = interval
		}

		// 重连间隔（响应 Close，不再用 time.Sleep）
		select {
		case <-time.After(backoff):
		case <-this.ctx.Done():
			return
		}
	}
}

// dial 按地址前缀拨号：unix:// 走 Unix domain socket（同机），其余走 TCP。
func (this *Client) dial(ctx context.Context, addr string) (net.Conn, error) {
	if path, ok := strings.CutPrefix(addr, "unix://"); ok {
		return this.dialer.DialContext(ctx, "unix", path)
	}
	return this.dialer.DialContext(ctx, "tcp", addr)
}

// connect 完成握手并安装连接后，阻塞到连接结束。
// 建连失败时返回 nil 和错误，供 keepAlive 累加退避间隔。
func (this *Client) connect(ctx context.Context) (*Conn, error) {
	raw, err := this.dial(ctx, this.url)
	if err != nil {
		return nil, clientFailure(ClientNotConnected, "dial", err)
	}
	conn := New(ctx, raw, this, &this.opt.connOption)
	if err := this.handshake(ctx, conn); err != nil {
		conn.CloseWithError(err)
		return nil, err
	}
	if !this.SetConn(conn) {
		err := connectionError(ErrConnClosed)
		conn.CloseWithError(err)
		return nil, err
	}
	slog.Info("client connected", "name", *this.opt.name, "url", this.url)
	return conn, conn.Serve()
}

// handshake 在 pump 启动前完成鉴权。必须单 goroutine 调用。
func (this *Client) handshake(ctx context.Context, conn *Conn) error {
	// 关闭 socket 会唤醒正在阻塞的握手读写。
	stop := context.AfterFunc(ctx, func() {
		conn.CloseWithError(ctx.Err())
	})
	defer stop()

	req := &msg.MsgVerifyReq{
		Name:   *this.opt.name,
		Secret: *this.opt.secret,
	}
	body, err := coder.Encode(coder.Msgp, nil, req)
	if err != nil {
		return clientFailure(ClientEncodeError, "encode verify req", err)
	}
	if err = conn.WriteToConn(5*time.Second, body); err != nil {
		return clientFailure(ClientInternal, "write verify req", err)
	}

	body, err = conn.Read(5 * time.Second)
	if err != nil {
		return clientFailure(ClientInternal, "read verify res", err)
	}
	var res msg.MsgVerifyRes
	if _, err = coder.Decode(coder.Msgp, body, &res); err != nil {
		return clientFailure(ClientDecodeError, "decode verify res", err)
	}
	if res.Err != "" {
		return failure(ClientUnauthorized, res.Err, ErrServer, ErrClient)
	}
	return nil
}

// HandleMsg 结算服务端回包，或异步执行收到的业务请求。
// 业务回调使用收到请求的连接写回响应。
func (this *Client) HandleMsg(conn *Conn, body []byte) error {
	m, err := decodeFrame(body)
	if err != nil {
		return clientFailure(ClientDecodeError, "decode message", err)
	}
	switch m.T {
	case msgtype.Res:
		if s := this.session.Load(); s != nil && s.conn == conn {
			s.resolve(m)
		}
	case msgtype.On:
		return clientFailure(ClientDecodeError, "unexpected registration request", nil)
	default:
		go this.func_call(conn, m)
	}
	return nil
}

// SetConn 在握手成功后安装新会话，并为已有的每个 topic 安排一次注册。
func (this *Client) SetConn(conn *Conn) bool {
	this.rwl.Lock()
	if this.closed.Load() {
		this.rwl.Unlock()
		return false
	}
	old := this.session.Load()
	if old != nil && old.conn == conn {
		this.rwl.Unlock()
		return true
	}
	var s *session
	if conn != nil {
		s = newSession(this, conn)
	}
	this.session.Store(s)
	// topics 只追加，已有条目的 tp 不变。锁外遍历本次快照即可。
	topics := this.topics
	this.rwl.Unlock()

	if old != nil {
		old.stop(connectionError(ErrClientConnReset))
	}
	if s != nil {
		for _, entry := range topics {
			go this.on(s, entry.tp.GetEventName())
		}
	}
	return true
}

// disconnect 只摘除结束的那条连接，迟到的断线通知不影响新会话。
func (this *Client) disconnect(conn *Conn) {
	this.rwl.Lock()
	s := this.session.Load()
	if s == nil || s.conn != conn {
		this.rwl.Unlock()
		return
	}
	this.session.Store(nil)
	this.rwl.Unlock()
	s.stop(failure(ClientConnReset, "connection lost", ErrClientConnReset, ErrClient))
}

// Close 关闭客户端并终止重连循环，幂等。第一次调用返回关闭原因（ErrClient 包装），
// 之后返回 nil。返回值仅是原因说明，关闭本身不会失败，可安全忽略。
func (this *Client) Close() error {
	return this.CloseWithErr(connectionError(ErrConnClosed))
}

// CloseWithErr 关闭客户端并指定关闭原因。幂等：只有第一个调用者真正执行关闭并
// 返回该原因，后续调用返回 nil。err 为 nil 时回退为 ErrClient。
func (this *Client) CloseWithErr(err error) error {
	if !this.closed.CompareAndSwap(false, true) {
		return nil
	}
	if err == nil {
		err = ErrClient
	}
	this.rwl.Lock()
	s := this.session.Swap(nil)
	this.rwl.Unlock()
	this.cancel()
	if s != nil {
		s.stop(failure(ClientClosed, "client closed", ErrConnClosed, ErrClient, err))
	}
	return err
}

func (this *Client) parse(ct coder.T, req_body_data []byte, req_args_count int, m *method) (argsValue []reflect.Value, err error) {
	argsValue = make([]reflect.Value, m.argsCount)
	rest := req_body_data
	for i := 0; i < m.argsCount; i++ {
		argType := m.argsType[i]
		argValue := reflect.New(argType.at)
		if i < req_args_count {
			if rest, err = coder.Decode(ct, rest, argValue.Interface()); err != nil {
				ft := m.function.Type()
				err = Wrapf(RemoteDecodeError, err, "decode %v argument %d", ft, i)
				return
			}
		}
		argsValue[i] = argValue.Elem()
	}
	return
}

// callbackInfo 记录当前回调的位置。仅在需要包装错误时解析函数名和源码位置。
type callbackInfo struct {
	topic   eventname.T
	method  *method
	index   int
	stage   string
	started time.Time
}

func (info callbackInfo) wrap(c *Client, req *msg.Msg, detail *Error) *Error {
	if !req.Flag.Has(flags.WrapError) {
		return detail
	}
	name := ""
	if c.opt != nil && c.opt.name != nil {
		name = *c.opt.name
	}
	handler := "unknown"
	if info.method != nil {
		pc := info.method.function.Pointer()
		if fn := runtime.FuncForPC(pc); fn != nil {
			file, line := fn.FileLine(pc)
			handler = fmt.Sprintf("%s(%s:%d)", fn.Name(), filepath.Base(file), line)
		}
	}
	trace := ""
	if detail.TraceID != "" {
		trace = ",traceID:" + detail.TraceID
	}
	detail.Msg = fmt.Sprintf("[client:%s,topic:%s,event:%s,type:%s,serverSeq:%d,flag:%#x,"+
		"coder:%s(%d),args:%d,bytes:%d,timeout:%s,elapsed:%s,"+
		"stage:%s,callback:%d,handler:%s%s,err:%s]",
		name, info.topic, req.EventName, req.T, req.Seq, req.Flag, req.Coder, req.Coder,
		req.BodyCount, len(req.Data), time.Duration(req.TimeOut), time.Since(info.started),
		info.stage, info.index, handler, trace, detail.Msg)
	return detail
}

func (this *Client) func_call(conn *Conn, req *msg.Msg) {
	et := req.EventName
	// 同一条消息的所有回调共享一个截止时间。未指定超时时直接同步调用。
	ctx := context.Background()
	if req.TimeOut > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(req.TimeOut))
		defer cancel()
	}
	var errs []*Error
	info := callbackInfo{stage: "match"}
	if req.Flag.Has(flags.WrapError) {
		info.started = time.Now()
	}
	// runtime.Goexit 会执行 defer，但 recover 返回 nil，需单独记录回调流程是否完成。
	completed := false
	defer func() {
		r := recover()
		if r != nil {
			slog.Error("func_call panic", "event", et, "err", r)
		}
		if req.T == msgtype.Send {
			return
		}
		res := &msg.Msg{T: msgtype.Res, Seq: req.Seq}
		if r != nil {
			setResponseError(res, info.wrap(this, req, Errf(RemoteHandlerPanic, "回调 panic:%v", r)))
		} else if !completed {
			setResponseError(res, info.wrap(this, req, Err(RemoteInternal, "回调异常退出")))
		} else if len(errs) > 0 {
			setResponseError(res, aggregateErrors(errs, RemoteStandardError, RemoteAggregateError))
		}
		if err := writeClientMessage(conn, res); err != nil {
			slog.Error("func_call write res", "err", err)
		}
	}()
	this.rwl.RLock()
	var topics []topicEntry
	for _, e := range this.topics {
		if e.tp.Match(et) {
			topics = append(topics, *e)
		}
	}
	this.rwl.RUnlock()

callbacks:
	for _, e := range topics {
		info.topic = e.tp.GetEventName()
		for i, method := range e.methods {
			info.method, info.index, info.stage = method, i+1, "decode"
			args, err := this.parse(req.Coder, req.Data, int(req.BodyCount), method)
			if err != nil {
				if req.T != msgtype.Send {
					errs = append(errs, info.wrap(this, req, callbackError(err)))
				}
				continue
			}
			if e.tp.IsReg {
				args = append([]reflect.Value{reflect.ValueOf(e.tp.FindStringSubmatch(et))}, args...)
			}
			info.stage = "invoke"
			err, stop := method.callUntil(ctx, et, args)
			if err != nil && req.T != msgtype.Send {
				errs = append(errs, info.wrap(this, req, callbackError(err)))
			}
			if stop {
				break callbacks
			}
		}
	}
	completed = true
}

func writeClientMessage(c *Conn, m *msg.Msg) error {
	if c == nil {
		return connectionError(ErrClientNoConnect)
	}
	body, err := encodeFrame(m)
	if err != nil {
		return clientFailure(ClientEncodeError, "encode message", err)
	}
	if err := c.Write(body); err != nil {
		if errors.Is(err, ErrConnClosed) || c.IsClosed() {
			return failure(ClientClosed, err.Error(), ErrClient, ErrConnClosed, err)
		}
		return clientFailure(ClientInternal, "write message", err)
	}
	return nil
}

// send 仅向当前连接入队，不分配序号、登记请求或启动超时计时。
func (this *Client) send(en eventname.T, opt SendOption, args ...any) error {
	m, err := this.buildReq(msgtype.Send, en, opt, args...)
	if err != nil {
		return err
	}
	s := this.session.Load()
	if this.closed.Load() {
		return connectionError(ErrConnClosed)
	}
	if s == nil {
		return connectionError(ErrClientNoConnect)
	}
	return writeClientMessage(s.conn, &m)
}

// emitAsync 在业务参数编码完成后选择会话。登记后即使断线也不跨连接重发。
func (this *Client) emitAsync(t msgtype.T, en eventname.T, opt SendOption, args ...any) *Call {
	req, err := this.buildReq(t, en, opt, args...)
	call := NewCall(&req)
	if err != nil {
		call.Err = err
		call.done()
		return call
	}
	s := this.session.Load()
	if s == nil && this.closed.Load() {
		call.Err = connectionError(ErrConnClosed)
		call.done()
		return call
	}
	s.sendCall(call)
	return call
}

// buildReq 合并发送选项并编码参数。请求序号由会话在登记时分配。
func (this *Client) buildReq(t msgtype.T, en eventname.T, opt SendOption, args ...any) (msg.Msg, error) {
	opt.mergeClientOption(this.opt)
	req := msg.Msg{T: t, EventName: en, Coder: *opt.ct}
	if t != msgtype.Send && (opt.is_wrap_err == nil || *opt.is_wrap_err) {
		req.Flag.With(flags.WrapError)
	}
	if en == "" {
		return req, clientFailure(ClientInvalidArgs, "event name empty", nil)
	}
	// BodyCount 是 int8，溢出会导致接收端跳过参数解码。
	if len(args) > math.MaxInt8 {
		return req, clientFailure(ClientInvalidArgs, fmt.Sprintf("too many args:%d,limit %d", len(args), math.MaxInt8), nil)
	}
	req.BodyCount = int8(len(args))
	for _, arg := range args {
		data, err := coder.Encode(req.Coder, req.Data, arg)
		if err != nil {
			req.Data = nil
			return req, clientFailure(ClientEncodeError, "encode argument", err)
		}
		req.Data = data
	}
	if t != msgtype.Send && opt.timeout != nil && *opt.timeout > 0 {
		req.TimeOut = int64(*opt.timeout)
	}
	return req, nil
}

// on 构造一次注册请求，由指定会话负责发送和重试。
func (this *Client) on(s *session, name eventname.T) {
	opt := SendOptions().
		SetTimeout(2 * time.Second)
	req, err := this.buildReq(msgtype.On, name, *opt)
	if err != nil {
		slog.Error("build registration request", "topic", name, "err", err)
		return
	}
	s.on(req)
}
