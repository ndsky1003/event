//go:generate msgp -tests=false

package msgtype

import "fmt"

type T uint8

const (
	Invalid T = iota
	// Ping / Pong 已经不再使用：心跳与断连检测下沉到了传输层（conn.go 的
	// flag_ping / flag_pong 帧），不再走应用层消息。
	// 枚举值保留原位是为了不改变后面几项的线上取值——删掉会让 Verify 从 3 变 1。
	Verify
	On         //监听事件
	Req        //请求,默认响应所有的,所有均没error,才代表这次调用成功了
	ReqRandOne //请求,随机选一个监听者,只投递给它(其余不执行)
	ReqFastest //请求,广播给所有监听者,谁先返回用谁的结果
	Res        //响应
)

var m = [...]string{
	Invalid:    "Invalid",
	Verify:     "Verify",
	On:         "On",
	Req:        "Req",
	ReqRandOne: "ReqRandOne",
	ReqFastest: "ReqFastest",
	Res:        "Res",
}

func (this T) String() string {
	if int(this) < len(m) && m[this] != "" {
		return m[this]
	}
	return fmt.Sprintf("未知:%d", uint8(this))
}
