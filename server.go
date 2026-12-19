package event

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/antlabs/timer"
	"github.com/ndsky1003/event/v2/errcode"
	"github.com/ndsky1003/event/v2/eventname"
	"github.com/ndsky1003/event/v2/flags"
	"github.com/ndsky1003/event/v2/msg"
	"github.com/ndsky1003/event/v2/msgtype"
	"github.com/ndsky1003/event/v2/source"
	"github.com/ndsky1003/event/v2/topic"
)

// topicSids 一个 topic 条目加上它的监听者集合。
// exact / regs 里存的是这个指针，service.tps 也指向同一个对象，
// 所以连接断开时只摘掉自己注册过的那几条，不必遍历全部 topic。
type topicSids struct {
	tp   *topic.Topic
	sids map[uint32]struct{}
}

type server struct {
	sid atomic.Uint32
	opt *ServerOption
	seq atomic.Uint64
	tm  timer.Timer //时间轮
	// l 保护监听和连接的登记、topic 索引及 pending，
	// 也串行化监听启动时的关闭检查和 acceptWg 加计数。
	l         sync.Mutex
	listeners []net.Listener
	// acceptWg 跟踪监听流程，connWg 跟踪已接入的连接处理。
	// Shutdown 先等监听流程退出，确保 connWg 加计数结束，
	// 然后关闭连接并等待连接处理退出。
	acceptWg         sync.WaitGroup
	connWg           sync.WaitGroup
	closed           atomic.Bool
	handshakeCtx     context.Context
	cancelHandshakes context.CancelFunc
	// 普通 topic：事件名字符串相等，直接查表
	exact map[eventname.T]*topicSids
	// 正则 topic：字面量做 key 去重，匹配只能线性扫
	regs     map[eventname.T]*topicSids
	services map[uint32]*service
	pending  map[uint64]*server_call //server to client 调用的call
}

type server_call struct {
	tn         timer.TimeNoder //超时检测,如期返回就stop
	origin_sid uint32          //原始的sid
	origin_seq uint64          // frame.需要改成服务器的seq

	serverReqCount uint64
	// targets 这次请求实际投递给了哪些监听者。closeLocked 摘连接时扫 pending，
	// 用它找出这条连接欠着、还没回包的请求并立即结算。
	targets []uint32
	// settled 已经结算过的监听者。没有这张表，同一个 sid 被结算两次
	// （先收到 Res、之后连接又断了）就会把 uint64 计数减成负数，
	// pending 永远等不到 0，只能靠 Timeout 收尾。
	settled map[uint32]struct{}
	errs    []*msg.Error
	// 响应不携带请求标志，聚合时使用发布者的调试选项。
	flag flags.T
	// t 原始请求的消息类型。settleLocked 靠它区分 ReqFastest（谁先回谁赢，
	// leftCount 没归零也要立即结算）与 Req（等所有监听者回包）。
	t msgtype.T
}

// hasTarget 这次请求是否投递给了 sid。
// targets 通常只有几个（一个 topic 的监听者数量），线性扫比塞一张 map 便宜。
func (this *server_call) hasTarget(sid uint32) bool {
	return slices.Contains(this.targets, sid)
}

// pendingWrite 一条需要在锁外发出去的消息
type pendingWrite struct {
	sid uint32
	m   *msg.Msg
}

func NewServer(opts ...*ServerOption) *server {
	handshakeCtx, cancelHandshakes := context.WithCancel(context.Background())
	c := &server{
		tm:               timer.NewTimer(),
		services:         map[uint32]*service{},
		exact:            map[eventname.T]*topicSids{},
		regs:             map[eventname.T]*topicSids{},
		pending:          map[uint64]*server_call{},
		handshakeCtx:     handshakeCtx,
		cancelHandshakes: cancelHandshakes,
	}
	c.opt = ServerOptions().
		SetSecret("").
		SetTimeout(10 * time.Second).
		SetHeartInterval(20 * time.Second).
		merges(opts...)
	go c.tm.Run()
	return c
}

// connOptions 把服务端配置映射到传输层参数
func (this *ServerOption) connOptions() *connOption {
	o := ConnOptions()
	if this.heart_interval != nil {
		o.SetHeartInterval(*this.heart_interval)
	}
	return o
}

// Listens 监听多个地址。
// 第一个地址由当前 goroutine 监听，其余地址各起一个 goroutine。
// Shutdown 关闭监听后，阻塞的调用会返回。
func (this *server) Listens(addrs ...string) {
	for i, addr := range slices.Backward(addrs) {
		if i != 0 {
			go this.listen(addr)
		} else {
			this.listen(addr)
		}
	}
}

// Listen 在指定地址监听，阻塞直到该监听退出。
func (this *server) Listen(url string) {
	this.listen(url)
}

// listenAddr 按地址前缀监听：unix:// 走 Unix domain socket（同机），其余走 TCP。
// Close 时自动 unlink socket 文件，避免重启后 bind: address already in use。
func listenAddr(addr string) (net.Listener, error) {
	if path, ok := strings.CutPrefix(addr, "unix://"); ok {
		l, err := net.Listen("unix", path)
		if err != nil {
			return nil, err
		}
		if ul, ok := l.(*net.UnixListener); ok {
			ul.SetUnlinkOnClose(true) //正常close的时候会删除socket文件
		}
		return l, nil
	}
	return net.Listen("tcp", addr)
}

func (this *server) listen(url string) {
	if this.closed.Load() {
		slog.Error("server already shutdown, skip listen", "url", url)
		return
	}
	// 持锁复查关闭状态并加计数，与 Shutdown 获取同一把锁同步。
	this.l.Lock()
	if this.closed.Load() {
		this.l.Unlock()
		slog.Error("server already shutdown, skip listen", "url", url)
		return
	}
	this.acceptWg.Add(1)
	this.l.Unlock()
	defer this.acceptWg.Done()

	listen, err := listenAddr(url)
	if err != nil {
		panic(err)
	}
	if !this.add_listener(listen) {
		// Shutdown 正好落在 net.Listen 和登记之间，listener 已被就地关掉
		return
	}
	slog.Info("event server listening", "url", url)

	// tempDelay 记录 Accept 失败后的退避间隔：临时错误从 5ms 翻倍到 1s 封顶，
	// 成功 Accept 一次就归零，与 net/http.Server 的退避策略一致。
	var tempDelay time.Duration
	for {
		conn, err := listen.Accept()
		if err != nil {
			// Shutdown 之后 Accept 必然报错，这是正常退出路径，不是异常
			if this.closed.Load() {
				return
			}
			// listener 意外关闭（不是走 Shutdown），永久错误，重试没意义
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// 临时错误（EMFILE 之类）：指数退避，从 5ms 翻倍到 1s 封顶，
			// 避免忙循环刷日志。原来的固定 100ms sleep 在持续错误时仍是每秒 10 条日志。
			if _, ok := err.(net.Error); ok {
				if tempDelay == 0 {
					tempDelay = 5 * time.Millisecond
				} else {
					tempDelay *= 2
				}
				if maxDelay := time.Second; tempDelay > maxDelay {
					tempDelay = maxDelay
				}
				slog.Error("accept", "err", err, "retry_in", tempDelay)
				time.Sleep(tempDelay)
				continue
			}
			// 其它非临时错误：直接退出，别在这里死循环
			slog.Error("accept fatal", "err", err)
			return
		}
		tempDelay = 0 // 成功 accept 说明资源已恢复，退避归零

		this.connWg.Add(1)
		go func() {
			defer this.connWg.Done()
			this.handle_conn(conn)
		}()
	}
}

// add_listener 登记 listener。返回 false 表示服务端已经 Shutdown，
// 这个 listener 已被就地关掉，调用方应当直接退出。
func (this *server) add_listener(l net.Listener) bool {
	this.l.Lock()
	if this.closed.Load() {
		this.l.Unlock()
		if err := l.Close(); err != nil {
			slog.Error("close listener", "err", err)
		}
		return false
	}
	this.listeners = append(this.listeners, l)
	this.l.Unlock()
	return true
}

// Shutdown 停止服务端，重复调用会直接返回。
// 首次调用先取消握手，再关闭监听器并等待监听流程退出，
// 然后关闭已登记的连接，等待连接处理退出，最后停止时间轮。
//
// 监听器关闭会唤醒阻塞在 Accept 的 Listen / Listens 调用。
// 监听和连接的等待都在锁外进行。
func (this *server) Shutdown() error {
	if !this.closed.CompareAndSwap(false, true) {
		return nil
	}
	// 握手中的连接尚未登记到 services，需要单独取消。
	this.cancelHandshakes()

	this.l.Lock() // 等待已通过锁内关闭检查的 Listen 完成加计数。
	listeners := this.listeners
	this.listeners = nil
	sids := make([]uint32, 0, len(this.services))
	for sid := range this.services {
		sids = append(sids, sid)
	}
	this.l.Unlock()

	var errs []error
	for _, l := range listeners {
		if err := l.Close(); err != nil {
			errs = append(errs, serverFailure(errcode.InternalError, "close listener", err))
		}
	}
	// 等监听流程退出，确保所有 connWg.Add 已完成。
	this.acceptWg.Wait()

	// 关闭已登记的客户端连接，唤醒连接的读写泵。
	// 服务端结算这些连接未返回的响应。
	// 客户端检测到断线后结算本地待完成的 Call。
	for _, sid := range sids {
		if err := this.Close(sid, true); err != nil {
			errs = append(errs, err)
		}
	}
	this.connWg.Wait()

	this.tm.Stop()

	if len(errs) > 0 {
		return serverFailure(errcode.InternalError, "shutdown", errors.Join(errs...))
	}
	return nil
}

// IsShutdown 服务端是否已经关掉
func (this *server) IsShutdown() bool {
	return this.closed.Load()
}

// handle_conn 一条客户端连接的完整生命周期：握手 → 注册 → 跑读写泵 → 清理。
// 阻塞直到连接结束，所以清理一定发生，不会漏 service。
func (this *server) handle_conn(raw net.Conn) {
	sid := this.sid.Add(1)

	// New 只起 msgWorker（handler 还是 nil，先不接消息），
	// 真正的读写在 Serve() 里才起 readPump/writePump。
	conn := New(context.Background(), raw, nil, this.opt.connOptions())
	s := newService(this, sid, conn)
	conn.SetHandler(s)

	if err := s.handshake(this.handshakeCtx); err != nil {
		if this.handshakeCtx.Err() == nil {
			slog.Error("handshake", "err", err)
		}
		if e := conn.Close(); e != nil {
			slog.Error("close conn", "err", e)
		}
		return
	}
	if this.closed.Load() {
		if e := conn.Close(); e != nil {
			slog.Error("close conn", "err", e)
		}
		return
	}
	this.l.Lock()
	if this.closed.Load() {
		// Shutdown 正好落在握手和登记之间：别把自己挂上去，直接收场
		this.l.Unlock()
		if e := conn.Close(); e != nil {
			slog.Error("close conn", "err", e)
		}
		return
	}
	this.services[sid] = s
	this.l.Unlock()
	slog.Info("event service ready", "name", s.name, "sid", sid)

	// Serve 阻塞到 readPump/writePump 都退出；心跳与断连检测由 Conn 负责
	if err := conn.Serve(); err != nil && !errors.Is(err, ErrConnClosed) {
		slog.Error("service die", "sid", sid, "err", err)
	}
	// 连接结束：把自己从 topic/services 里摘掉，并结算它欠着的响应。
	// 传 false 是因为连接已经关了，不需要再关一次。
	this.Close(sid, false)
	slog.Info("event service exit", "name", s.name, "sid", sid)
}

func (this *server) Close(sid uint32, isCloseSon bool) error {
	this.l.Lock()
	writes, err := this.closeLocked(sid, isCloseSon)
	this.l.Unlock()

	// 写回必须在锁外：write 自己会拿 this.l
	for _, w := range writes {
		this.write(w.sid, w.m)
	}
	return err
}

// closeLocked 摘掉一条连接。必须在持 this.l 时调用，返回需要锁外发出的消息。
func (this *server) closeLocked(sid uint32, isCloseSon bool) (writes []pendingWrite, err error) {
	s, ok := this.services[sid]
	if !ok {
		return
	}
	delete(this.services, sid)

	// 只处理这条连接注册过的 topic，最后一个订阅者离开时移除索引条目。
	for _, ts := range s.tps {
		delete(ts.sids, sid)
		if len(ts.sids) != 0 {
			continue
		}
		name := ts.tp.GetEventName()
		if ts.tp.IsReg {
			delete(this.regs, name)
		} else {
			delete(this.exact, name)
		}
	}
	s.tps = nil

	// 它作为监听者参与、还没回包的请求：现在永远不会回包了。
	// 不结算的话发布者只能干等 Timeout（默认 10s）。
	//
	// 这里扫全部 pending，而不是给每条连接维护一个"我欠着哪些 seq"的表：
	// 断线是罕见路径，请求是热路径。per-request 维护那张表实测要付约 7% 吞吐
	// （每个监听者两次 map 写），扫 pending 只在断线时付 O(pending × targets)。
	e := Errf(errcode.Disconnected, "service id:%d connection lost before response", sid).WithSource(source.RemoteClient)
	for seq, s_call := range this.pending {
		if !s_call.hasTarget(sid) {
			continue
		}
		frame := &msg.Msg{T: msgtype.Res, Seq: seq}
		setResponseError(frame, e, source.Server)
		if w := this.settleLocked(sid, s.name, frame); w != nil {
			writes = append(writes, *w)
		}
	}

	if isCloseSon {
		err = s.Close()
	}
	return
}

func (this *server) on(sid uint32, frame *msg.Msg) {
	en := frame.EventName
	tp, err := topic.New(en)
	if err != nil {
		// 非法正则（正常客户端已在 On 里用 topic.New 校验过，这里几乎只有伪造消息）：
		// 永久错误，重试也没用，直接断开这条连接，别写回错误让它无限重试。
		slog.Error("on invalid topic", "en", en, "err", err)
		this.Close(sid, true)
		return
	}
	this.l.Lock()
	s, ok := this.services[sid]
	if !ok {
		// 连接已经断了（service 已被 closeLocked 摘掉），这是 msgWorker 在连接关闭后
		// drain 出来的残留 On 消息。绝不能再把 sid 写回 topic 索引——否则会留下一个
		// 永远没人清理的"幽灵监听者"，后续广播到它必然失败。
		this.l.Unlock()
		return
	}
	var ts *topicSids
	if tp.IsReg {
		ts = this.regs[en]
	} else {
		ts = this.exact[en]
	}
	if ts == nil {
		ts = &topicSids{tp: tp, sids: map[uint32]struct{}{}}
		if tp.IsReg {
			this.regs[en] = ts
		} else {
			this.exact[en] = ts
		}
	}
	ts.sids[sid] = struct{}{}
	s.addTopicLocked(ts)
	this.l.Unlock()
	this.write(sid, &msg.Msg{T: msgtype.Res, Seq: frame.Seq})
}

// matchLocked 找出监听 et 的所有 topic 条目。
// 普通 topic 是字符串相等，直接查表命中；只有正则必须线性扫。
// 旧实现是把所有 topic 都 Match 一遍（代码自注"性能损耗极其严重"），
// 现在锁内的工作量只剩"一次查表 + 正则条数"。
func (this *server) matchLocked(et eventname.T, fn func(ts *topicSids)) {
	if ts, ok := this.exact[et]; ok {
		fn(ts)
	}
	for _, ts := range this.regs {
		if ts.tp.Match(et) {
			fn(ts)
		}
	}
}

// targetsLocked 同一连接同时匹配普通和正则订阅时只投递一次。
func (this *server) targetsLocked(et eventname.T) []uint32 {
	seen := make(map[uint32]struct{})
	var candidates []uint32
	this.matchLocked(et, func(ts *topicSids) {
		for lsid := range ts.sids {
			if _, ok := seen[lsid]; ok {
				continue
			}
			seen[lsid] = struct{}{}
			candidates = append(candidates, lsid)
		}
	})
	return candidates
}

// send 只广播，不跟踪投递结果。单个监听者投递失败不影响其余监听者。
func (this *server) send(frame *msg.Msg) {
	this.l.Lock()
	targets := this.targetsLocked(frame.EventName)
	this.l.Unlock()
	for _, sid := range targets {
		_ = this.write(sid, frame)
	}
}

func (this *server) req(sid uint32, frame *msg.Msg) {
	et := frame.EventName
	server_seq := this.seq.Add(1)
	origin_seq := frame.Seq
	frame.Seq = server_seq
	s_call := &server_call{
		origin_sid: sid,
		origin_seq: origin_seq,
		settled:    make(map[uint32]struct{}),
		flag:       frame.Flag,
		t:          frame.T,
	}
	this.l.Lock()
	this.pending[server_seq] = s_call
	candidates := this.targetsLocked(et)
	// ReqRandOne 随机选一个监听者，只投递给它（其余不执行）；Req 仍是广播全部。
	if frame.T == msgtype.ReqRandOne && len(candidates) > 1 {
		candidates = []uint32{candidates[rand.IntN(len(candidates))]}
	}
	for _, lsid := range candidates {
		s_call.serverReqCount++
		// 记下投递给了谁：连接半路死掉时 closeLocked 扫 pending 要用它收尾
		s_call.targets = append(s_call.targets, lsid)
	}
	isDone := s_call.serverReqCount > 0
	if isDone {
		// 请求指定的正超时优先。持锁安装定时器，避免与回包结算竞争。
		ttl := time.Duration(frame.TimeOut)
		if ttl <= 0 {
			ttl = *this.opt.Timeout
		}
		s_call.tn = afterTimeout(this.tm, ttl, func() {
			this.release_timeout(server_seq)
		})
	}
	this.l.Unlock()

	for _, lsid := range candidates {
		if err := this.write(lsid, frame); err != nil {
			// 投递失败意味着这个监听者永远不会回包。不补偿计数的话，
			// pending 只能等到 Timeout（默认 10s）才释放，发布者白等 10 秒
			// ——实测：监听者 Stop 后紧接着 Emit，耗时 10.009s 才拿到 timeout。
			this.dispatch_failed(lsid, server_seq, err)
		}
	}
	if !isDone {
		this.l.Lock()
		delete(this.pending, server_seq)
		this.l.Unlock()
		this.write(sid, &msg.Msg{T: msgtype.Res, Seq: origin_seq})
	}
}

// dispatch_failed 处理"投递失败、这个监听者永远不会回包"的情况：
// 直接复用 settle 的计数递减与错误聚合，减到 0 就把结果写回发布者，
// 不必再等 Timeout。
func (this *server) dispatch_failed(sid uint32, server_seq uint64, e error) {
	frame := &msg.Msg{T: msgtype.Res, Seq: server_seq}
	var detail *msg.Error
	if !errors.As(e, &detail) {
		detail = Err(errcode.DispatchFailed, e.Error())
	}
	setResponseError(frame, detail, source.Server)
	this.settle(sid, this.service_name(sid), frame)
}

// settle 结算一个监听者的响应（或"它永远不会回包"这件事）。
func (this *server) settle(sid uint32, serviceName string, m *msg.Msg) {
	this.l.Lock()
	w := this.settleLocked(sid, serviceName, m)
	this.l.Unlock()

	if w != nil {
		this.write(w.sid, w.m)
	}
}

// settleLocked 必须在持 this.l 时调用。返回 nil 表示这次不用写回发布者。
func (this *server) settleLocked(sid uint32, serviceName string, m *msg.Msg) *pendingWrite {
	server_seq := m.Seq
	s_call, ok := this.pending[server_seq]
	if !ok || !s_call.hasTarget(sid) {
		return nil
	}
	if _, dup := s_call.settled[sid]; dup {
		// 这个监听者已经结算过（比如先收到 Res、之后连接又断了）。
		// 再减一次计数就下溢成天文数字，pending 再也等不到 0。
		return nil
	}
	s_call.settled[sid] = struct{}{}
	s_call.serverReqCount--
	leftCount := s_call.serverReqCount
	if detail := responseError(m, source.Server); detail != nil {
		if s_call.flag.Has(flags.Debug) {
			detail.Msg = fmt.Sprintf("Name:[%s],listenerSID:%d,publisherSID:%d,publisherSeq:%d,Err:[%s]", serviceName, sid, s_call.origin_sid, s_call.origin_seq, detail.Msg)
		}
		s_call.errs = append(s_call.errs, detail)
	}
	// 是否在锁外写回，必须在锁内用局部变量决定：
	// 锁外再读 s_call.serverReqCount 会与其它 goroutine 的 -- 竞争，
	// 导致重复写回、或把没聚合完整的错误先发出去（TODO.md 第 1 条）。
	// ReqFastest 谁先回谁赢：leftCount 没归零也要立即结算写回发布者；
	// Req 必须等所有监听者都回包。ReqRandOne 只投递一个，leftCount 恒为 0，不受影响。
	if leftCount != 0 && s_call.t != msgtype.ReqFastest {
		return nil
	}
	// 复用已结算的响应，清除监听端传入的请求字段。
	*m = msg.Msg{T: msgtype.Res, Seq: s_call.origin_seq}
	if len(s_call.errs) > 0 {
		setResponseError(m, aggregateErrors(s_call.errs, errcode.StandardError, source.Server), source.Server)
	}
	if s_call.tn != nil {
		s_call.tn.Stop()
	}
	delete(this.pending, server_seq)
	return &pendingWrite{sid: s_call.origin_sid, m: m}
}

// write 把消息投递给 sid，并把投递错误回给调用方。
// 连接收尾由 handle_conn 负责，这里只负责"送没送出去"。
// 返回值必须被关心 pending 计数的调用方（req）使用，其余调用方可以忽略。
func (this *server) write(sid uint32, m *msg.Msg) error {
	// Shutdown 之后不再投递：一是没意义，二是断连接时 closeLocked 会结算一批
	// 欠着的响应，那些回包正好都要 write 出去，不在这里挡住就会刷一堆错误日志。
	if this.closed.Load() {
		return serverFailure(errcode.ServiceUnavailable, "server shutdown", nil)
	}
	this.l.Lock()
	s, ok := this.services[sid]
	this.l.Unlock()
	if !ok {
		return serverFailure(errcode.ServiceNotFound, fmt.Sprintf("service id:%d not found", sid), nil)
	}
	if err := s.Write(m); err != nil {
		slog.Error("write", "err", err)
		return err
	}
	return nil
}

// service_name 取连接名字，取不到说明已经被摘掉了
func (this *server) service_name(sid uint32) string {
	this.l.Lock()
	defer this.l.Unlock()
	if s, ok := this.services[sid]; ok {
		return s.name
	}
	return ""
}

func (this *server) release_timeout(server_seq uint64) {
	this.l.Lock()
	s_call, ok := this.pending[server_seq]
	if ok {
		if s_call.tn != nil {
			s_call.tn.Stop()
		}
		delete(this.pending, server_seq)
	}
	this.l.Unlock()

	if ok {
		frame := &msg.Msg{
			T:   msgtype.Res,
			Seq: s_call.origin_seq,
		}
		setResponseError(frame, Err(errcode.DeadlineExceeded, "timeout waiting for listener"), source.Server)
		this.write(s_call.origin_sid, frame)
	}
}
