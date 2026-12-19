package event

import (
	"testing"

	"github.com/ndsky1003/event/v2/coder"
	"github.com/ndsky1003/event/v2/errcode"
	"github.com/ndsky1003/event/v2/msg"
	"github.com/ndsky1003/event/v2/msgtype"
	"github.com/ndsky1003/event/v2/source"
	"github.com/tinylib/msgp/msgp"
)

func TestRequestResponseFrames(t *testing.T) {
	req := &msg.Msg{T: msgtype.Req, TimeOut: 12345678901, Seq: 7, EventName: "topic", Coder: coder.Raw}
	body, err := encodeFrame(req, source.Server)
	if err != nil {
		t.Fatal(err)
	}
	ttl, _, err := msgp.ReadInt64Bytes(msgp.Locate("g", body))
	if err != nil || ttl != req.TimeOut {
		t.Fatalf("超时字段编码异常: %d, %v", ttl, err)
	}
	got, err := decodeFrame(body)
	if err != nil || got == nil || got.TimeOut != req.TimeOut || got.T != req.T || got.Seq != req.Seq || got.EventName != req.EventName {
		t.Fatalf("请求解码异常: %v", err)
	}
	body, err = encodeFrame(&msg.Msg{T: msgtype.Res, Seq: req.Seq}, source.Server)
	if err != nil {
		t.Fatal(err)
	}
	count, _, err := msgp.ReadMapHeaderBytes(body)
	keys := []string{"t", "g", "e", "f", "q", "d", "c", "b"}
	if err != nil || int(count) != len(keys) {
		t.Fatalf("响应字段数异常: %d, %v", count, err)
	}
	for _, key := range keys {
		if !msgp.HasKey(key, body) {
			t.Fatalf("响应缺少字段 %q", key)
		}
	}
	res, err := decodeFrame(body)
	if err != nil || res == nil || res.T != msgtype.Res || res.Seq != req.Seq || res.BodyCount != 0 || res.Data != nil || responseError(res, source.Client) != nil {
		t.Fatalf("成功响应解码异常: %+v %v", res, err)
	}
}

func TestEncodeFrameSizeLimit(t *testing.T) {
	for _, typ := range []msgtype.T{msgtype.On, msgtype.Req, msgtype.ReqRandOne, msgtype.ReqFastest, msgtype.Send, msgtype.Res} {
		t.Run(typ.String(), func(t *testing.T) {
			m := &msg.Msg{T: typ, Seq: 42, Data: make([]byte, maxFrameSize-256, maxFrameSize)}
			// 用同一长度前缀测出消息头开销，将编码后的大小补齐到上限。
			body, err := m.MarshalMsg(nil)
			if err != nil {
				t.Fatal(err)
			}
			m.Data = m.Data[:len(m.Data)+maxFrameSize-len(body)]
			body, err = encodeFrame(m, source.RemoteClient)
			if err != nil || len(body) != maxFrameSize {
				t.Fatalf("上限内的帧应原样发送: size=%d err=%v", len(body), err)
			}
			m.Data = append(m.Data, 0)
			body, err = encodeFrame(m, source.RemoteClient)
			if typ != msgtype.Res {
				if err == nil || body != nil {
					t.Fatalf("应拒绝超长请求: size=%d err=%v", len(body), err)
				}
				return
			}
			if err != nil || len(body) > maxFrameSize {
				t.Fatalf("超长响应降级失败: size=%d err=%v", len(body), err)
			}
			res, err := decodeFrame(body)
			if err != nil || res.T != msgtype.Res || res.Seq != 42 {
				t.Fatalf("降级响应异常: %v %v", res, err)
			}
			requireCode(t, responseError(res, source.Client), errcode.ResponseTooLarge)
		})
	}
}

func TestMissingResponseFields(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fields map[string]any
	}{
		{"both", map[string]any{"t": msgtype.Res, "q": uint64(42)}},
		{"count", map[string]any{"t": msgtype.Res, "q": uint64(42), "b": nil}},
		{"data", map[string]any{"t": msgtype.Res, "q": uint64(42), "d": int8(0)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := coder.Encode(coder.Msgp, nil, tc.fields)
			if err != nil {
				t.Fatal(err)
			}
			c := &Client{}
			s := newSession(c, nil)
			c.session.Store(s)
			call := NewCall(&msg.Msg{T: msgtype.On, Seq: 42, EventName: "invalid"})
			s.pending[42] = pendingCall{call: call}
			if err := c.HandleMsg(nil, body); err != nil {
				t.Fatal(err)
			}
			select {
			case got := <-call.Done:
				requireCode(t, got.Err, errcode.DecodeError)
				if len(s.registered) != 0 || len(s.pending) != 0 {
					t.Fatal("缺字段的响应未正确结算")
				}
			default:
				t.Fatal("缺字段的响应没有结束等待")
			}
		})
	}
}

func TestZeroErrorCode(t *testing.T) {
	raw := Err(0, "standard")
	var res msg.Msg
	setResponseError(&res, ToError(raw), source.Server)
	got := responseError(&res, source.Client)
	if got == nil || got.Code != errcode.StandardError || got.Source != source.Server || got.Msg != raw.Msg {
		t.Fatalf("显式零码应保留为 errcode.StandardError，得到 %v", got)
	}
	res.Data = msgp.AppendString(msgp.AppendString(msgp.AppendMapHeader(nil, 1), "m"), "missing code")
	if got := responseError(&res, source.Client); got == nil || got.Code != errcode.DecodeError {
		t.Fatalf("应拒绝缺失错误码的响应，得到 %v", got)
	}
}

func TestMalformedRegistrationResponse(t *testing.T) {
	valid, err := Err(errcode.BusinessStandardError, "").MarshalMsg(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, res := range []msg.Msg{
		{BodyCount: 1}, {BodyCount: 1, Data: []byte{0xc1}}, {BodyCount: 1, Data: []byte{0x80}},
		{BodyCount: 1, Data: append(valid, 0)}, {BodyCount: 0, Data: valid}, {BodyCount: 2, Data: valid},
	} {
		res.T, res.Seq = msgtype.Res, 42
		call := NewCall(&msg.Msg{T: msgtype.On, Seq: 42, EventName: "invalid"})
		s := newSession(&Client{}, nil)
		s.pending[42] = pendingCall{call: call}
		s.resolve(&res)
		select {
		case got := <-call.Done:
			requireCode(t, got.Err, errcode.DecodeError)
			if len(s.registered) != 0 || len(s.pending) != 0 {
				t.Fatal("损坏的注册响应未正确结算")
			}
		default:
			t.Fatal("无效响应没有完成请求")
		}
	}
}
