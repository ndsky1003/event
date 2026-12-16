package event

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/ndsky1003/event/v2/coder"
	"github.com/ndsky1003/event/v2/msg"
	"github.com/ndsky1003/event/v2/msgtype"
)

// service 服务端一条客户端连接的封装。
// 传输（帧、攒批 writev、心跳、看门狗、关闭）全部交给 Conn，
// 这里只负责 msg.Msg 的编解码与分发。
// 消息框架统一用 coder.Msgp，事件参数仍由 msg.Msg.Coder 字段声明，两者互不影响。
type service struct {
	id     uint32
	name   string
	server *server
	conn   *Conn

	// tps 这条连接注册过的 topic 条目。连接断开时只摘这几条，
	// 不必遍历服务端全部的 topic 索引。由 server.l 保护。
	tps []*topicSids
}

// addTopicLocked 记录注册关系，去重。必须在持 server.l 时调用。
func (this *service) addTopicLocked(ts *topicSids) {
	if slices.Contains(this.tps, ts) {
		return
	}
	// for _, x := range this.tps {
	// 	if x == ts {
	// 		return
	// 	}
	// }
	this.tps = append(this.tps, ts)
}

func newService(server *server, id uint32, conn *Conn) *service {
	return &service{
		id:     id,
		name:   fmt.Sprintf("sid-%d", id),
		server: server,
		conn:   conn,
	}
}

// handshake 鉴权握手。必须在 conn.Serve() 之前调用：
// 那时 readPump/writePump 都还没起，可以直接同步读写 socket。
func (this *service) handshake(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() {
		this.conn.CloseWithError(ctx.Err())
	})
	defer stop()

	body, err := this.conn.Read(5 * time.Second)
	if err != nil {
		return fmt.Errorf("%w,read verify req:%w", ErrServer, err)
	}
	var req msg.MsgVerifyReq
	if _, err = coder.Decode(coder.Msgp, body, &req); err != nil {
		return fmt.Errorf("%w,decode verify req:%w", ErrServer, err)
	}

	res := &msg.MsgVerifyRes{}
	if *this.server.opt.secret != "" && req.Secret != *this.server.opt.secret {
		res.Err = fmt.Errorf("%w,invalid secret", ErrServer).Error()
		if e := this.writeHandshakeRes(res); e != nil {
			return fmt.Errorf("%w,write verify res:%w", ErrServer, e)
		}
		return fmt.Errorf("%w,invalid secret,name:%s", ErrServer, req.Name)
	}
	this.name = req.Name
	return this.writeHandshakeRes(res)
}

func (this *service) writeHandshakeRes(res *msg.MsgVerifyRes) error {
	body, err := coder.Encode(coder.Msgp, nil, res)
	if err != nil {
		return fmt.Errorf("%w,encode verify res:%w", ErrServer, err)
	}
	if err = this.conn.WriteToConn(5*time.Second, body); err != nil {
		return fmt.Errorf("%w,write verify res:%w", ErrServer, err)
	}
	return nil
}

// HandleMsg 解码业务帧，并以该 service 的连接 ID 同步分发。
// 同步调用 server.handle 保证同一条连接上的注册、发布和响应按帧到达顺序处理。
func (this *service) HandleMsg(conn *Conn, body []byte) error {
	var frame msg.Msg
	if _, err := coder.Decode(coder.Msgp, body, &frame); err != nil {
		return fmt.Errorf("%w,decode body err:%w", ErrServer, err)
	}
	switch frame.T {
	case msgtype.On, msgtype.Req, msgtype.ReqRandOne, msgtype.ReqFastest, msgtype.Res:
		this.server.handle(this.id, this.name, &frame)
	default:
		slog.Info("invalid msg", "msg", frame)
	}
	return nil
}

// Write 编码后投递给 Conn 的发送队列。
// 不再自己维护 sendChan：Conn 里已经有了，而且会攒批 writev。
func (this *service) Write(m *msg.Msg) error {
	body, err := coder.Encode(coder.Msgp, nil, m)
	if err != nil {
		return fmt.Errorf("%w,encode msg err:%w", ErrServer, err)
	}
	if err = this.conn.Write(body); err != nil {
		return fmt.Errorf("%w,conn write err:%w", ErrServer, err)
	}
	return nil
}

// Close 关闭底层连接。幂等（Conn.Close 自身幂等）。
func (this *service) Close() error {
	if err := this.conn.Close(); err != nil {
		return fmt.Errorf("%w,close conn err:%w", ErrServer, err)
	}
	return nil
}
