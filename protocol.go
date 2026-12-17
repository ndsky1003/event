package event

import (
	"fmt"

	"github.com/ndsky1003/event/v2/coder"
	"github.com/ndsky1003/event/v2/msg"
	"github.com/ndsky1003/event/v2/msgtype"
	"github.com/tinylib/msgp/msgp"
)

// decodeFrame 一次解码完整消息，按 T 校验请求和响应。
func decodeFrame(body []byte) (*msg.Msg, error) {
	// Msgp 缺字段时保留初始值，用非法计数区分缺失的 d 和显式的 0。
	m := &msg.Msg{BodyCount: -1}
	rest, err := coder.Decode(coder.Msgp, body, m)
	if err != nil {
		return nil, err
	}
	if len(rest) != 0 {
		return nil, fmt.Errorf("invalid message frame")
	}
	switch m.T {
	case msgtype.Res:
		// 成功响应必须显式携带 b，即使值为 nil。保留 Seq 让 responseError 结算失败。
		if m.BodyCount == 0 && m.Data == nil && !msgp.HasKey("b", body) {
			m.BodyCount = -1
		}
	case msgtype.On, msgtype.Send, msgtype.Req, msgtype.ReqRandOne, msgtype.ReqFastest:
		if m.BodyCount < 0 {
			return nil, fmt.Errorf("invalid request body count")
		}
	default:
		return nil, fmt.Errorf("unknown message type %d", m.T)
	}
	return m, nil
}

// encodeFrame 保留响应的原序号，超长错误退回可发送的短错误。
func encodeFrame(m *msg.Msg) ([]byte, error) {
	body, err := coder.Encode(coder.Msgp, nil, m)
	if err != nil || len(body) <= maxFrameSize || m.T != msgtype.Res {
		return body, err
	}
	short := &msg.Msg{T: msgtype.Res, Seq: m.Seq}
	setResponseError(short, Err(ServerResponseTooLarge, "response exceeds frame size limit"))
	return coder.Encode(coder.Msgp, nil, short)
}

func setResponseError(res *msg.Msg, detail *Error) {
	data, err := detail.MarshalMsg(nil)
	if err != nil {
		data, _ = Err(ServerInternal, "encode response error").MarshalMsg(nil)
	}
	res.BodyCount = 1
	res.Data = data
}

// responseError 只有空的成功响应可以返回 nil。损坏的错误体也必须结算请求。
func responseError(res *msg.Msg) *Error {
	if res.BodyCount == 0 && len(res.Data) == 0 {
		return nil
	}
	if res.BodyCount != 1 {
		return clientFailure(ClientDecodeError, "invalid response body count", nil)
	}
	var detail Error
	rest, err := detail.UnmarshalMsg(res.Data)
	if err != nil || len(rest) != 0 || detail.Code == Success {
		return clientFailure(ClientDecodeError, "invalid response error", err)
	}
	return &detail
}
