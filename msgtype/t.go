//go:generate msgp -tests=false

package msgtype

import "fmt"

type T uint8

const (
	Invalid    T = iota
	Verify       // 握手验证
	On           // 注册订阅
	Req          // 广播，等待全部响应
	ReqRandOne   // 随机投递给一个监听者，等待其响应
	ReqFastest   // 广播，采用最快的响应
	Res          // 注册确认或请求响应
	Send         // 广播通知，无需响应
)

var m = [...]string{
	Invalid:    "Invalid",
	Verify:     "Verify",
	On:         "On",
	Req:        "Req",
	ReqRandOne: "ReqRandOne",
	ReqFastest: "ReqFastest",
	Res:        "Res",
	Send:       "Send",
}

func (this T) String() string {
	if int(this) < len(m) && m[this] != "" {
		return m[this]
	}
	return fmt.Sprintf("未知:%d", uint8(this))
}
