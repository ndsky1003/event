package event

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/antlabs/timer"
	"github.com/ndsky1003/event/v2/coder"
	"github.com/ndsky1003/event/v2/eventname"
	"github.com/ndsky1003/event/v2/flags"
	"github.com/ndsky1003/event/v2/msg"
	"github.com/ndsky1003/event/v2/msgtype"
)

// 锁顺序固定为 rwl -> l：持 l 的代码路径不得再去拿 rwl，
// 否则会和 On / regist_topic_lock 交叉死锁。
type Client struct {
	url    string
	seq    atomic.Uint64
	opt    *ClientOption
	closed atomic.Bool
	ctx    context.Context
	cancel context.CancelFunc
	dialer net.Dialer

	rwl    sync.RWMutex // protect topics 与 conn；On / SetConn / disconnect / Close 写
	topics []*topicEntry

	l         sync.Mutex // 保护 conn、pending 和 callTimer
	conn      *Conn
	pending   map[uint64]pendingCall
	callTimer timer.Timer
}

type pendingCall struct {
	call    *Call
	timeout interface{ Stop() bool }
}

func Dial(url string, opts ...*ClientOption) *Client {
	c := &Client{
		url:     url,
		pending: make(map[uint64]pendingCall),
	}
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
		return nil, fmt.Errorf("%w dial err: %w", ErrClient, err)
	}
	conn := New(ctx, raw, this, &this.opt.connOption)
	if err := this.handshake(ctx, conn); err != nil {
		conn.CloseWithError(err)
		return nil, err
	}
	if !this.SetConn(conn) {
		err := fmt.Errorf("%w,client is shutdown。", ErrClient)
		conn.CloseWithError(err)
		return nil, err
	}
	slog.Info("client connected", "name", *this.opt.name, "url", this.url)
	this.regist_topic(nil)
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
		return fmt.Errorf("%w,encode verify req err:%w", ErrClient, err)
	}
	if err = conn.WriteToConn(5*time.Second, body); err != nil {
		return fmt.Errorf("%w,write verify req err:%w", ErrClient, err)
	}

	body, err = conn.Read(5 * time.Second)
	if err != nil {
		return fmt.Errorf("%w,read verify res err:%w", ErrClient, err)
	}
	var res msg.MsgVerifyRes
	if _, err = coder.Decode(coder.Msgp, body, &res); err != nil {
		return fmt.Errorf("%w,decode verify res err:%w", ErrClient, err)
	}
	if res.Err != "" {
		return fmt.Errorf("%w,%v", ErrServer, res.Err)
	}
	return nil
}

// HandleMsg 结算服务端回包，或异步执行收到的业务请求。
// 业务回调使用收到请求的连接写回响应。
func (this *Client) HandleMsg(conn *Conn, body []byte) error {
	var got msg.Req
	if _, err := coder.Decode(coder.Msgp, body, &got); err != nil {
		return fmt.Errorf("%w,read body err:%w", ErrClientDecode, err)
	}
	switch got.T {
	case msgtype.Req, msgtype.ReqRandOne, msgtype.ReqFastest:
		go this.func_call(conn, &got)
	case msgtype.Res, msgtype.On:
		this.resolve(&got)
	default:
		slog.Info("invalid msg", "msg", got)
	}
	return nil
}

// resolve 把响应结算到对应的 Call 上
func (this *Client) resolve(got *msg.Req) {
	this.l.Lock()
	call := this.takePendingLocked(got.Seq)
	this.l.Unlock()
	if call == nil {
		return
	}
	if got.Err != "" {
		var err error
		if call.Msg.Flag.Has(flags.WrapError) {
			err = fmt.Errorf("%w,%v", ErrServer, got.Err)
		} else {
			err = errors.New(got.Err)
		}
		call.Err = err
	}
	call.done()
}

// SetConn 换上新的连接，关闭旧连接并结算它欠的 pending。
// 只在 connect 成功握手后调用；重连成功后旧连接上未完成的响应一并作废。
func (this *Client) SetConn(conn *Conn) bool {
	if this.closed.Load() {
		return false
	}
	this.rwl.Lock()
	defer this.rwl.Unlock()
	this.l.Lock()
	defer this.l.Unlock()
	if this.closed.Load() {
		return false
	}
	if c := this.conn; c != nil && c != conn {
		c.CloseWithError(nil)
	}
	this.conn = conn
	this.stopLocked(fmt.Errorf("%w,reset connection", ErrClient))
	return true
}

// disconnect 在连接结束时收尾：清掉 conn 指针并结算它欠的 pending。
// 仅当当前连接就是 conn 时才处理，避免迟到的旧连接事件污染新连接。
func (this *Client) disconnect(conn *Conn) {
	this.rwl.Lock()
	defer this.rwl.Unlock()
	this.l.Lock()
	defer this.l.Unlock()

	if c := this.conn; c != nil && c == conn {
		this.conn = nil
		this.stopLocked(fmt.Errorf("%w,connection lost", ErrClient))
	}
}

// Close 关闭客户端并终止重连循环，幂等。第一次调用返回关闭原因（ErrClient 包装），
// 之后返回 nil。返回值仅是原因说明，关闭本身不会失败，可安全忽略。
func (this *Client) Close() error {
	return this.CloseWithErr(fmt.Errorf("%w shutdown", ErrClient))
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
	defer this.rwl.Unlock()
	this.l.Lock()
	defer this.l.Unlock()

	this.cancel()
	if this.conn != nil {
		this.conn.Close()
		this.conn = nil
	}
	this.stopLocked(fmt.Errorf("%w,%w client closed", ErrClient, err))
	if this.callTimer != nil {
		this.callTimer.Stop()
	}
	return err
}

// stopLocked 必须持有 rwl 写锁与 l
func (this *Client) stopLocked(err error) {
	for seq := range this.pending {
		call := this.takePendingLocked(seq)
		call.Err = err
		call.done()
	}
	this.pending = make(map[uint64]pendingCall)
	for i := range this.topics {
		this.topics[i].tp.IsRegistSuccess = false
	}
}

// takePendingLocked 取走请求的结算权。调用方持有 l。
func (this *Client) takePendingLocked(seq uint64) *Call {
	pending, ok := this.pending[seq]
	if !ok {
		return nil
	}
	delete(this.pending, seq)
	if pending.timeout != nil {
		pending.timeout.Stop()
	}
	return pending.call
}

func (this *Client) failCall(seq uint64, err error) {
	this.l.Lock()
	call := this.takePendingLocked(seq)
	this.l.Unlock()
	if call != nil {
		call.Err = err
		call.done()
	}
}

func (this *Client) parse(coderType coder.T, req_body_data []byte, req_args_count int, m *method) (argsValue []reflect.Value, err error) {
	argsValue = make([]reflect.Value, m.argsCount)
	rest := req_body_data
	for i := 0; i < m.argsCount; i++ {
		argType := m.argsType[i]
		argValue := reflect.New(argType.at)
		if i < req_args_count {
			if rest, err = coder.Decode(coderType, rest, argValue.Interface()); err != nil {
				ft := m.function.Type()
				err = fmt.Errorf("%w,parse func[%v] body [%v] arg err:%w", ErrClient, ft, i, err)
				return
			}
		}
		argsValue[i] = argValue.Elem()
	}
	return
}

func (this *Client) func_call(conn *Conn, req *msg.Req) {
	et := req.EventName
	res := &msg.Req{
		T:         msgtype.Res,
		Seq:       req.Seq,
		EventName: et,
		Flag:      req.Flag,
	}
	// 回调在独立 goroutine 执行。捕获 panic 后，沿原连接回传错误供服务端结算。
	defer func() {
		if r := recover(); r != nil {
			slog.Error("func_call panic", "event", et, "err", r)
			res.Err = fmt.Errorf("%w,回调 panic:%v", ErrClient, r).Error()
			if err := writeClientMessage(conn, res); err != nil {
				slog.Error("func_call write res", "err", err)
			}
		}
	}()
	this.rwl.RLock()
	var isHaveTP bool
	var topics_tmp []topicEntry
	for _, e := range this.topics {
		if e.tp.Match(et) {
			topics_tmp = append(topics_tmp, *e)
			isHaveTP = true
		}
	}
	this.rwl.RUnlock()
	if isHaveTP {
		var errs []error
		for _, e := range topics_tmp {
			tp := e.tp
			for _, method := range e.methods {
				args, err := this.parse(req.Coder, req.Data, int(req.BodyCount), method)
				if err != nil {
					errs = append(errs, err)
					continue
				}
				if tp.IsReg {
					args = append([]reflect.Value{reflect.ValueOf(tp.FindStringSubmatch(et))}, args...)
				}
				returnValues := method.function.Call(args)
				err_value := returnValues[0]
				if err_value.IsValid() && !err_value.IsNil() {
					appendErr := err_value.Interface().(error)
					if req.Flag.Has(flags.WrapError) {
						appendErr = fmt.Errorf("[client:%v,topic:%v,event:%s,err:%w]", *this.opt.name, tp.GetEventName(), et, appendErr)
					}
					errs = append(errs, appendErr)
				}
			}
		}
		if len(errs) > 0 {
			res.Err = errors.Join(errs...).Error()
		}
	}

	if err := writeClientMessage(conn, res); err != nil {
		slog.Error("func_call write res", "err", err)
	}
}

func writeClientMessage(c *Conn, m *msg.Req) error {
	if c == nil {
		return fmt.Errorf("%w client connection is nil", ErrClient)
	}
	body, err := coder.Encode(coder.Msgp, nil, m)
	if err != nil {
		return fmt.Errorf("%w, err:%w", ErrClient, err)
	}
	return c.Write(body)

}

// regist_topic 在后台上报 topic。tp 为 nil 时上报当前所有未确认的订阅。
func (this *Client) regist_topic(tp *topicEntry) {
	if tp == nil { //regist_all
		this.rwl.Lock()
		defer this.rwl.Unlock()
		for _, v := range this.topics {
			if !v.tp.IsRegistSuccess {
				go this.regist_topic_for(v)
			}
		}

	} else { //regist_one
		go this.regist_topic_for(tp)
	}
}

func (this *Client) regist_topic_for(topic *topicEntry) {
	for {
		err := this.regist_topic_one(topic)
		if err == nil {
			return
		}
		if errors.Is(err, ErrClientNoConnect) {
			return
		}
		select {
		case <-this.ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
		slog.Error("regist_topic_for", "err", err)
	}
}

func (this *Client) regist_topic_one(topic *topicEntry) error {
	if topic == nil {
		return nil
	}
	opt := SendOptions().SetTimeout(2 * time.Second)
	opt.mergeClientOption(this.opt)
	tp := topic.tp
	name := tp.GetEventName()
	call := <-this.send(msgtype.On, name, *opt).Done
	if call.Err != nil {
		return fmt.Errorf("%w, emit_on:[%v] err:%w", ErrClient, name, call.Err)
	}
	this.rwl.Lock()
	defer this.rwl.Unlock()
	this.l.Lock()
	defer this.l.Unlock()
	if call.conn != this.conn {
		return fmt.Errorf("%w, emit_on:[%v] connection changed before registration was recorded", ErrClient, name)
	}
	tp.IsRegistSuccess = true
	return nil
}

func (this *Client) send(t msgtype.T, en eventname.T, opt SendOption, args ...any) (call *Call) {
	m := &msg.Req{
		T:         t,
		EventName: en,
		Coder:     *opt.ct,
	}
	// flag bit0：是否包装错误。默认 true（保持历史行为），SendOption 可覆盖。
	// 这个 flag 随消息贯穿整条链路，控制远端监听者/服务端/发布者自身的错误包装。
	if opt.wrap == nil || *opt.wrap {
		m.Flag.With(flags.WrapError)
	}
	call = NewCall(m)
	if m.EventName == "" {
		call.Err = fmt.Errorf("%w,%v", ErrClient, "event name empty")
		call.done()
		return
	}
	// BodyCount 是 int8。超过 127 个参数会溢出成负数，
	// 接收端 parse() 的 `i < req_args_count` 直接恒假，参数被静默丢掉。
	// 与其悄悄错，不如在这里报错。
	if len(args) > math.MaxInt8 {
		call.Err = fmt.Errorf("%w,too many args:%d,limit %d", ErrClient, len(args), math.MaxInt8)
		call.done()
		return
	}
	m.BodyCount = int8(len(args))
	m.Data = nil
	if len(args) > 0 {
		var err error
		for _, arg := range args {
			if m.Data, err = coder.Encode(m.Coder, m.Data, arg); err != nil {
				err = fmt.Errorf("%w: %w", ErrClientEncode, err)
				break
			}
		}
		if err != nil {
			m.Data = nil
			call.Err = err
			call.done()
			return
		}
	}
	var ttl time.Duration
	if opt.timeout != nil {
		ttl = *opt.timeout
	}
	this.sendCall(call, ttl)
	return
}

func (this *Client) sendCall(call *Call, ttl time.Duration) error {
	seq := this.seq.Add(1)
	call.Msg.Seq = seq
	this.l.Lock()
	conn := this.conn
	if this.closed.Load() || conn == nil {
		this.l.Unlock()
		err := fmt.Errorf("%w client connection is nil:%w", ErrClient, ErrClientNoConnect)
		call.Err = err
		call.done()
		return err
	}
	if call.Msg.T == msgtype.On {
		call.conn = conn
	}
	this.pending[seq] = pendingCall{call: call}
	this.l.Unlock()

	if err := writeClientMessage(conn, call.Msg); err != nil {
		this.failCall(seq, err)
		return err
	}
	if ttl > 0 {
		this.scheduleCallTimeout(seq, ttl)
	}
	return nil
}

const wheelTick = 10 * time.Millisecond
const maxWheelTTL = (1<<32 - 2) * wheelTick

// scheduleCallTimeout 从入队成功后开始计时。若回包或断线已结算请求，则无需计时。
func (this *Client) scheduleCallTimeout(seq uint64, ttl time.Duration) {
	this.l.Lock()
	defer this.l.Unlock()
	pending, ok := this.pending[seq]
	if !ok || this.closed.Load() {
		return
	}

	expire := func() {
		this.failCall(seq, fmt.Errorf("%w: waiting for response: %w", ErrClient, context.DeadlineExceeded))
	}
	if ttl < wheelTick || ttl > maxWheelTTL {
		// 时间轮以 10 ms 为一格。超出粒度或范围时用 Go 定时器。
		pending.timeout = time.AfterFunc(ttl, expire)
	} else {
		if this.callTimer == nil {
			this.callTimer = timer.NewTimer()
			go this.callTimer.Run()
		}
		// 时间轮向下取整，先向上补齐一个时间片。
		pending.timeout = this.callTimer.AfterFunc(ttl+wheelTick-1, expire)
	}
	this.pending[seq] = pending
}
