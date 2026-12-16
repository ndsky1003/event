package event

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

const (
	flag_msg byte = 1 << iota
	flag_ping
	flag_pong
)
const magic = 0xAA

const (
	// 帧格式为 [magic 1 字节][flag 1 字节][body 长度 4 字节，大端序][body]。
	frameHeaderSize = 1 + 1 + 4
	maxFrameSize    = 64 << 10 // body 上限为 64 KiB。
	// 每帧最多占两个 iovec，按 1024 个 iovec 控制一批的帧数。
	maxBatchFrames = 512
	sendChanSize   = 30
	msgChanSize    = maxBatchFrames // 接收队列容量按一个发送批次设置。
)

// Handler 处理业务帧。conn 是收到该帧的连接，body 是帧体。
// 同一条连接上的调用按收包顺序串行执行。
type Handler interface {
	HandleMsg(conn *Conn, body []byte) error
}

// connOption 配置连接层的心跳和读写超时。
type connOption struct {
	HeartInterval      *time.Duration // 写侧空闲达到该间隔时尝试发送 PING。
	ReadTimeoutFactor  *float64       // 每次设置读 deadline 时使用 HeartInterval × 此系数，默认 2.2。
	WriteTimeoutFactor *float64       // 每次设置写 deadline 时使用 HeartInterval × 此系数，默认 2.2。
}

func ConnOptions() *connOption {
	return new(connOption)
}

func (this *connOption) SetHeartInterval(d time.Duration) *connOption {
	if this == nil {
		return this
	}
	this.HeartInterval = &d
	return this
}

func (this *connOption) SetReadTimeoutFactor(f float64) *connOption {
	if this == nil {
		return this
	}
	this.ReadTimeoutFactor = &f
	return this
}

func (this *connOption) SetWriteTimeoutFactor(f float64) *connOption {
	if this == nil {
		return this
	}
	this.WriteTimeoutFactor = &f
	return this
}

func (this *connOption) merges(opts ...*connOption) *connOption {
	for _, opt := range opts {
		this.merge(opt)
	}
	return this
}

func (this *connOption) merge(opt *connOption) {
	if opt == nil {
		return
	}
	if opt.HeartInterval != nil {
		this.HeartInterval = opt.HeartInterval
	}
	if opt.ReadTimeoutFactor != nil {
		this.ReadTimeoutFactor = opt.ReadTimeoutFactor
	}
	if opt.WriteTimeoutFactor != nil {
		this.WriteTimeoutFactor = opt.WriteTimeoutFactor
	}
}

// frame 保存一帧待发数据。每帧持有独立的帧头，body 直接引用调用方的字节。
type frame struct {
	hdr  [frameHeaderSize]byte
	body []byte
}

func newFrame(flag byte, data []byte) (*frame, error) {
	if len(data) > maxFrameSize {
		return nil, fmt.Errorf("frame size %d exceeds maximum %d", len(data), maxFrameSize)
	}
	f := framePool.Get().(*frame)
	f.hdr[0] = magic
	f.hdr[1] = flag
	binary.BigEndian.PutUint32(f.hdr[2:], uint32(len(data)))
	f.body = data
	return f, nil
}

var framePool = sync.Pool{
	New: func() any { return new(frame) },
}

func (this *frame) Release() {
	this.hdr = [frameHeaderSize]byte{}
	this.body = nil
	framePool.Put(this)
}

type Conn struct {
	conn net.Conn
	r    *bufio.Reader
	hbuf [frameHeaderSize]byte // 握手由 Read 使用，Serve 后由 readPump 独占。

	handler Handler

	heartInterval               time.Duration
	readTimeout                 time.Duration
	writeTimeout                time.Duration
	readDeadlineRefreshInterval time.Duration

	// Serve 后只有 writePump 写 socket，其他 goroutine 通过 sendChan 投递。
	// 关闭时通过 ctx 和 closed 通知生产者，sendChan 保持打开以避免并发投递 panic。
	sendChan chan *frame
	bufs     net.Buffers // writePump 专用，攒一批的 iovec 列表

	// readPump 把业务帧入队，msgWorker 按顺序调用 Handler。
	// Handler 处理过慢导致队列满时，readPump 返回错误并结束连接。
	msgChan chan []byte

	setReadDeadlineTime time.Time // 最近一次设置读 deadline 的时刻，由 Serve 初始化，readPump 更新。
	nextWriteDeadline   time.Time // 当前底层写 deadline，由 writePump 独占。

	closed atomic.Bool
	ctx    context.Context
	cancel context.CancelFunc

	l        sync.Mutex
	closeErr error
}

// New 创建连接并启动消息处理协程。读写泵由 Serve 启动。
func New(ctx context.Context, conn net.Conn, handler Handler, opts ...*connOption) *Conn {
	// 先设置默认值，再用 opts 中非 nil 的字段覆盖。
	const defaultHeartInterval = 5 * time.Second
	opt := ConnOptions().
		SetHeartInterval(defaultHeartInterval).
		SetReadTimeoutFactor(2.2).
		SetWriteTimeoutFactor(2.2).
		merges(opts...)

	if *opt.HeartInterval <= 0 {
		slog.Warn("invalid heart interval, fallback to default", "got", *opt.HeartInterval, "default", defaultHeartInterval)
		opt.SetHeartInterval(defaultHeartInterval)
	}

	if factor := *opt.ReadTimeoutFactor; factor <= 0 || math.IsNaN(factor) || math.IsInf(factor, 1) {
		opt.SetReadTimeoutFactor(2.2)
	}

	if factor := *opt.WriteTimeoutFactor; factor <= 0 || math.IsNaN(factor) || math.IsInf(factor, 1) {
		opt.SetWriteTimeoutFactor(2.2)
	}

	heartInterval := *opt.HeartInterval
	readTimeout := time.Duration(float64(heartInterval) * *opt.ReadTimeoutFactor)
	// 跳过一次续期最多让出心跳间隔或读超时中较短者的十分之一。
	const readDeadlineRefreshDivisor = 10

	c := &Conn{
		conn:                        conn,
		r:                           bufio.NewReaderSize(conn, 16<<10),
		handler:                     handler,
		heartInterval:               heartInterval,
		readTimeout:                 readTimeout,
		writeTimeout:                time.Duration(float64(heartInterval) * *opt.WriteTimeoutFactor),
		readDeadlineRefreshInterval: min(heartInterval, readTimeout) / readDeadlineRefreshDivisor,
		sendChan:                    make(chan *frame, sendChanSize),
		bufs:                        make(net.Buffers, 0, maxBatchFrames*2),
		msgChan:                     make(chan []byte, msgChanSize),
	}
	c.closed.Store(false)
	c.ctx, c.cancel = context.WithCancel(ctx)

	go c.msgWorker()
	return c
}

// Close 关闭底层连接并取消内部 context，可重复调用。
func (this *Conn) Close() error {
	return this.CloseWithError(ErrConnClosed)
}

// CloseWithError 保留首次记录的关闭原因，err 为 nil 时使用 ErrConnClosed。
// 只有取得关闭权的调用会取消 context、关闭底层连接并清理待发队列。
func (this *Conn) CloseWithError(err error) error {
	if err == nil {
		err = ErrConnClosed
	}
	this.l.Lock()
	if this.closeErr == nil {
		this.closeErr = err
	}
	this.l.Unlock()
	if !this.closed.CompareAndSwap(false, true) {
		return nil
	}
	this.cancel()
	closeErr := this.conn.Close()
	// Serve 尚未启动时，也要释放已入队的帧。
	for {
		select {
		case f := <-this.sendChan:
			f.Release()
		default:
			return closeErr
		}
	}
}

// Err 返回已记录的关闭原因。原因尚未记录时返回 nil。
func (this *Conn) Err() error {
	this.l.Lock()
	defer this.l.Unlock()
	return this.closeErr
}

func (this *Conn) IsClosed() bool {
	return this.closed.Load()
}

// Serve 设置首次读 deadline，启动读写泵并等待两者退出，返回已记录的关闭原因。
func (this *Conn) Serve() error {
	// 覆盖握手 Read 留下的 deadline，让首帧使用连接层的读超时。
	this.setReadDeadlineTime = time.Now()
	if err := this.conn.SetReadDeadline(this.setReadDeadlineTime.Add(this.readTimeout)); err != nil {
		this.CloseWithError(fmt.Errorf("set read deadline: %w", err))
		return this.Err()
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if err := this.writePump(); err != nil {
			this.CloseWithError(err)
		}
	}()
	go func() {
		defer wg.Done()
		if err := this.readPump(); err != nil {
			this.CloseWithError(err)
		}
	}()
	wg.Wait()

	this.Close()
	return this.Err()
}

// SetHandler 设置业务处理器。必须在 Serve() 之前调用。
func (this *Conn) SetHandler(h Handler) {
	this.handler = h
}

// WriteToConn 在 Serve 前用于握手，将每个 data 编成一帧，在同一个写 deadline 下直接写入底层连接。
func (this *Conn) WriteToConn(timeout time.Duration, datas ...[]byte) (err error) {
	var bufs net.Buffers
	frames := make([]*frame, 0, len(datas))
	for _, data := range datas {
		f, err := newFrame(flag_msg, data)
		if err != nil {
			for _, x := range frames {
				x.Release()
			}
			// 参数错误发生在写入前，连接仍可继续使用。
			return err
		}
		frames = append(frames, f)
		bufs = append(bufs, f.hdr[:])
		if len(f.body) > 0 {
			bufs = append(bufs, f.body)
		}
	}
	defer func() {
		for _, f := range frames {
			f.Release()
		}
	}()
	if err := this.conn.SetWriteDeadline(time.Now().Add(timeout)); err != nil {
		err = fmt.Errorf("set write deadline: %w", err)
		this.CloseWithError(err)
		return err
	}
	if _, err := bufs.WriteTo(this.conn); err != nil {
		err = fmt.Errorf("write frame: %w", err)
		this.CloseWithError(err)
		return err
	}
	return nil
}

// Read 在 Serve 前用于握手，在一个读 deadline 下读取一帧并返回 body。
func (this *Conn) Read(timeout time.Duration) (body []byte, err error) {
	if err = this.conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return nil, fmt.Errorf("set read deadline: %w", err)
	}
	_, body, err = this.read()
	return
}

// closedErr 返回已记录的关闭原因，原因尚未记录时使用 ErrConnClosed。
func (this *Conn) closedErr() error {
	if err := this.Err(); err != nil {
		return err
	}
	return ErrConnClosed
}

// Write 将业务帧加入发送队列。队列满时等待有空位或 context 取消。
// 返回 nil 表示帧已入队，实际写入由 writePump 完成。
// 帧直接引用 data，入队后调用方须在发送完成前保持 data 不变。
func (this *Conn) Write(data []byte) error {
	if this.closed.Load() {
		return this.closedErr()
	}
	if err := this.ctx.Err(); err != nil {
		return err
	}
	f, err := newFrame(flag_msg, data)
	if err != nil {
		return err
	}
	select {
	case this.sendChan <- f:
		return nil
	case <-this.ctx.Done():
		f.Release()
		return this.closedErr()
	}
}

// TryWrite 尝试非阻塞入队，返回 true 表示帧已入队。data 的使用约束与 Write 相同。
// PING 和 PONG 使用此方法，避免读写泵等待队列腾出空位。
func (this *Conn) TryWrite(flag byte, data []byte) bool {
	if this.closed.Load() {
		return false
	}
	if err := this.ctx.Err(); err != nil {
		return false
	}
	f, err := newFrame(flag, data)
	if err != nil {
		return false
	}
	select {
	case this.sendChan <- f:
		return true
	default:
		f.Release()
		return false
	}
}

// writeBatch 由 writePump 独占调用，使用 net.Buffers 将一批帧写入底层连接。
func (this *Conn) writeBatch(frames []*frame) error {
	if len(frames) == 0 {
		return nil
	}
	this.bufs = this.bufs[:0]
	for _, f := range frames {
		this.bufs = append(this.bufs, f.hdr[:])
		if len(f.body) > 0 {
			this.bufs = append(this.bufs, f.body)
		}
	}

	// 写 deadline 限制底层写入的阻塞时间。首次写入时覆盖握手留下的期限。
	// 剩余额度不足 writeTimeout/4 时才续期，减少 fd 加锁和定时器操作。
	now := time.Now()
	if this.nextWriteDeadline.IsZero() || now.After(this.nextWriteDeadline.Add(-this.writeTimeout/4)) {
		this.nextWriteDeadline = now.Add(this.writeTimeout)
		if err := this.conn.SetWriteDeadline(this.nextWriteDeadline); err != nil {
			return fmt.Errorf("set write deadline: %w", err)
		}
	}

	// 直接传底层连接，让 net.Buffers 在支持的连接上使用 writev。
	// WriteTo 会消费切片，复制切片头可以保留 this.bufs 供下一批复用。
	bufs := this.bufs
	if _, err := bufs.WriteTo(this.conn); err != nil {
		// 写入可能已发送部分帧。将错误交给 writePump 的调用方关闭连接。
		return fmt.Errorf("writev %d frames: %w", len(frames), err)
	}
	return nil
}

// read 先读满 6 字节帧头，再按帧头声明的长度读满 body。
func (this *Conn) read() (flag byte, body []byte, err error) {
	if _, err = io.ReadFull(this.r, this.hbuf[:]); err != nil {
		return
	}
	if this.hbuf[0] != magic {
		err = fmt.Errorf("bad magic: 0x%x", this.hbuf[0])
		return
	}
	flag = this.hbuf[1]
	size := binary.BigEndian.Uint32(this.hbuf[2:])
	if size > maxFrameSize {
		err = fmt.Errorf("frame size %d exceeds maximum %d", size, maxFrameSize)
		return
	}
	if size == 0 {
		// PING 和 PONG 发送空 body。
		return
	}
	body = make([]byte, size)
	// 业务帧可能排队等待处理，因此每帧持有独立的 body。
	// bufio.Reader 合并底层读取，避免帧头和帧体各触发一次 syscall。
	_, err = io.ReadFull(this.r, body)
	return
}

// ping 由写侧定时器触发，以非阻塞方式尝试发送 PING。
func (this *Conn) ping() {
	if !this.TryWrite(flag_ping, nil) {
		slog.Warn("ping", "err", "send buffer full, skip ping")
	}
}

// pong 尝试把 PONG 加入发送队列。入队失败时记录日志，读泵继续处理接收的数据。
func (this *Conn) pong() {
	if !this.TryWrite(flag_pong, nil) {
		slog.Warn("pong", "err", "send pong buffer full")
	}
}

// writePump 批量写入发送队列中的帧，每次成功写入后重置空闲计时器。
// 空闲计时器到期时尝试发送 PING。接收方向静默由 readPump 的读 deadline 检测。
func (this *Conn) writePump() (err error) {
	pingTimer := time.NewTimer(this.heartInterval)
	defer pingTimer.Stop()

	batch := make([]*frame, 0, maxBatchFrames)
	defer func() {
		// 写失败时，bufs 仍可能引用尚未写出的帧数据。
		this.bufs = nil
		for _, f := range batch {
			f.Release()
		}
	}()

	for {
		var f *frame
		select {
		case <-this.ctx.Done():
			return this.ctx.Err()
		case f = <-this.sendChan:
		case <-pingTimer.C:
			this.ping()
			pingTimer.Reset(this.heartInterval)
			continue
		}

		// 只收集当前可取的帧，队列暂空或批次已满时立即写入。
		batch = append(batch, f)
	drain:
		for len(batch) < maxBatchFrames {
			select {
			case f = <-this.sendChan:
				batch = append(batch, f)
			default:
				break drain
			}
		}

		if err = this.writeBatch(batch); err != nil {
			return err
		}
		for _, x := range batch {
			x.Release()
		}
		batch = batch[:0]

		// 从本批写入完成时重新计算发送空闲时间。
		if !pingTimer.Stop() {
			select {
			case <-pingTimer.C:
			default:
			}
		}
		pingTimer.Reset(this.heartInterval)
	}
}

// readPump 逐帧读取。相邻两次设置读 deadline 至少间隔 readDeadlineRefreshInterval。
// 窗口内沿用已有 deadline，因此部分帧后的静默额度会比 readTimeout 少至多一个续期窗口。
func (this *Conn) readPump() error {
	for {
		if err := this.ctx.Err(); err != nil {
			return err
		}
		if time.Since(this.setReadDeadlineTime) >= this.readDeadlineRefreshInterval {
			this.setReadDeadlineTime = time.Now()
			if err := this.conn.SetReadDeadline(this.setReadDeadlineTime.Add(this.readTimeout)); err != nil {
				return fmt.Errorf("set read deadline: %w", err)
			}
		}

		flag, body, err := this.read()
		if err != nil {
			// 分开报告读超时与其他读错误，并保留底层错误。
			if os.IsTimeout(err) {
				return fmt.Errorf("peer silent: %w", err)
			}
			return fmt.Errorf("read error: %w", err)
		}

		switch flag {
		case flag_msg:
			if this.handler != nil {
				select {
				case this.msgChan <- body:
				case <-this.ctx.Done():
					return this.ctx.Err()
				default:
					return errors.New("msgChan is full")
				}
			}
		case flag_ping:
			this.pong()
		case flag_pong:
			// PONG 走常规读超时路径，无需回复。
		default:
			return fmt.Errorf("unknown flag: %d", flag)
		}
	}
}

// msgWorker 按收包顺序串行调用 Handler。
// 收到取消信号后继续取出已排队的帧，队列暂空时退出。
func (this *Conn) msgWorker() {
	for {
		select {
		case body := <-this.msgChan:
			this.dispatchMsg(body)
		case <-this.ctx.Done():
			for {
				select {
				case body := <-this.msgChan:
					this.dispatchMsg(body)
				default:
					return
				}
			}
		}
	}
}

func (this *Conn) dispatchMsg(body []byte) {
	h := this.handler
	if h == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			slog.Error("handler panic", "err", r)
		}
	}()
	if err := h.HandleMsg(this, body); err != nil {
		slog.Error("handler msg", "err", err)
	}
}
