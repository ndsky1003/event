//go:generate msgp -tests=false

package source

// T 标识错误产生的位置，独立于错误码。
type T uint8

const (
	Unknown      T = iota
	Client         // 发起请求的客户端
	Server         // 路由服务端
	RemoteClient   // 执行回调的监听端
)

func (s T) String() string {
	switch s {
	case Client:
		return "client"
	case Server:
		return "server"
	case RemoteClient:
		return "remote_client"
	default:
		return "unknown"
	}
}
