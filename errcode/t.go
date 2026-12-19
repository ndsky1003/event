//go:generate msgp -tests=false

package errcode

// T 是错误码。框架错误从 0 开始，业务自定义错误从 1001 开始。
type T uint16

// 框架错误码只描述失败原因。
const (
	StandardError      T = iota // 普通 Go 错误
	InternalError               // 内部错误
	Unauthorized                // 握手密钥校验失败
	InvalidArgs                 // 事件名、参数数量或类型无效
	ReturnInvalid               // 回调返回值签名无效
	DeadlineExceeded            // 等待响应或回调超时
	NotConnected                // 尚未建立连接
	ConnReset                   // 会话已失效或被替换
	Closed                      // 客户端或连接已关闭
	EncodeError                 // 消息或参数编码失败
	DecodeError                 // 消息或参数解码失败
	ServiceUnavailable          // 服务暂时不可用
	ServiceNotFound             // 目标连接不存在
	DispatchFailed              // 消息投递失败
	ResponseTooLarge            // 响应超过帧大小上限
	AggregateError              // 多个错误合并且包含自定义错误
	HandlerPanic                // 回调发生 panic
	Disconnected                // 监听者在响应前断开连接
)

// BusinessStandardError 表示业务回调返回的普通 Go 错误。自定义业务码从 1001 起。
const BusinessStandardError T = 1000
