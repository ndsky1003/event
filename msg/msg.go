//go:generate msgp -tests=false

package msg

import (
	"fmt"

	"github.com/ndsky1003/event/v2/coder"
	"github.com/ndsky1003/event/v2/eventname"
	"github.com/ndsky1003/event/v2/flags"
	"github.com/ndsky1003/event/v2/msgtype"
)

// 下面这些 msgpack tag 是线上字段名，不是给反射库看的装饰：
// msgpack map 格式每条消息都要带字段名，用短名一条能省下 50 字节上下。
// 反射路径（vmihailenco/msgpack）和 msgp codegen 生成的代码都认 msgpack 这个
// tag key（实测：msgp 忽略 msgp:"..." 和 json:"..."，只认 msgpack:"..."），
// 所以给这些类型跑 codegen 不会改变线上格式。
//
// 注意：改 tag 等于改协议。字段名对不上时解码端不会报错，只会静默丢字段
// （msgpack 默认忽略未知 key），所以两端必须来自同一份源码。
type MsgVerifyReq struct {
	Name   string `msgpack:"n"`
	Secret string `msgpack:"s"`
}

type MsgVerifyRes struct {
	Err string `msgpack:"e"`
}

// Msg 用于订阅、事件请求和响应，T 决定消息类型。
// 响应只使用 T、Seq、BodyCount 和 Data。成功时计数为 0 且 Data 为空，
// 失败时计数为 1 且 Data 为 Msgp 编码的 Error。
type Msg struct {
	T         msgtype.T   `msgpack:"t"`
	TimeOut   int64       `msgpack:"g"` // 等待响应的时长（纳秒），非正值沿用服务端默认超时
	EventName eventname.T `msgpack:"e"`
	Flag      flags.T     `msgpack:"f"` // 标志位，bit0 起逐个使用，其余留作扩展
	Seq       uint64      `msgpack:"q"` // 请求序号，响应沿用对应请求的序号
	BodyCount int8        `msgpack:"d"` // 事件参数个数，最多 127 个
	Coder     coder.T     `msgpack:"c"` // 事件参数的编码方式（Raw/JSON/Msgp）
	Data      []byte      `msgpack:"b,allownil"`
}

func (this *Msg) String() string {
	if this == nil {
		return ""
	}
	return fmt.Sprintf("%+v", *this)
}
