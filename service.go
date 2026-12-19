package event

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/ndsky1003/event/v2/coder"
	"github.com/ndsky1003/event/v2/errcode"
	"github.com/ndsky1003/event/v2/msg"
	"github.com/ndsky1003/event/v2/msgtype"
	"github.com/ndsky1003/event/v2/source"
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
		return serverFailure(errcode.InternalError, "read verify req", err)
	}
	var req msg.MsgVerifyReq
	if _, err = coder.Decode(coder.Msgp, body, &req); err != nil {
		return serverFailure(errcode.DecodeError, "decode verify req", err)
	}

	res := &msg.MsgVerifyRes{}
	if *this.server.opt.secret != "" && req.Secret != *this.server.opt.secret {
		res.Err = "invalid secret"
		if e := this.writeHandshakeRes(res); e != nil {
			return e
		}
		return serverFailure(errcode.Unauthorized, fmt.Sprintf("invalid secret,name:%s", req.Name), nil)
	}
	this.name = req.Name
	return this.writeHandshakeRes(res)
}

func (this *service) writeHandshakeRes(res *msg.MsgVerifyRes) error {
	body, err := coder.Encode(coder.Msgp, nil, res)
	if err != nil {
		return serverFailure(errcode.EncodeError, "encode verify res", err)
	}
	if err = this.conn.WriteToConn(5*time.Second, body); err != nil {
		return serverFailure(errcode.InternalError, "write verify res", err)
	}
	return nil
}

// HandleMsg 在同一连接上按收包顺序同步处理注册、投递和结算。
func (this *service) HandleMsg(conn *Conn, body []byte) error {
	m, err := decodeFrame(body)
	if err != nil {
		return serverFailure(errcode.DecodeError, "decode body", err)
	}
	switch m.T {
	case msgtype.Res:
		this.server.settle(this.id, this.name, m)
	case msgtype.Send:
		this.server.send(m)
	case msgtype.On:
		this.server.on(this.id, m)
	default:
		this.server.req(this.id, m)
	}
	return nil
}

// Write 编码后投递给 Conn 的发送队列。
// 不再自己维护 sendChan：Conn 里已经有了，而且会攒批 writev。
func (this *service) Write(m *msg.Msg) error {
	body, err := encodeFrame(m, source.Server)
	if err != nil {
		return serverFailure(errcode.EncodeError, "encode msg", err)
	}
	if err = this.conn.Write(body); err != nil {
		return serverFailure(errcode.DispatchFailed, "conn write", err)
	}
	return nil
}

// Close 关闭底层连接。幂等（Conn.Close 自身幂等）。
func (this *service) Close() error {
	if err := this.conn.Close(); err != nil {
		return serverFailure(errcode.InternalError, "close conn", err)
	}
	return nil
}
