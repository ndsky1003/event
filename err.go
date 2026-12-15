package event

import (
	"errors"
	"fmt"
	"reflect"
)

var (
	ErrClientNoConnect = errors.New("ErrNoConnect")
	ErrClient          = errors.New("ErrClient")
	ErrClientEncode    = errors.New("ErrClientEncode")
	ErrClientDecode    = errors.New("ErrClientDecode")
	ErrServer          = errors.New("ErrServer")
	ErrRemoteClient    = errors.New("ErrRemoteClient")
	// ErrConnClosed 连接已关闭（主动 Close 或 pump 退出后）。用 errors.Is 判断，
	// 用它区分"正常收尾"和"异常断连"。
	ErrConnClosed = errors.New("ErrConnClosed")
)

var sliceType = reflect.TypeFor[[]string]()
var errType = reflect.TypeFor[error]()

const (
	ClientInternal         T = 400 //参数错误
	ClientUnauthorized     T = 401 //未授权
	ClientInvalidArgs      T = 402 //参数错误
	ClientForbidden        T = 403 //禁止访问
	ClientNotFound         T = 404 //找不到
	ClientMethodNotAllowed T = 405 //方法禁用
	ClientCallError        T = 406 //方法禁用
	ClientReturnInvalid    T = 407 //返回类型错误
	ClientTooManyRequests  T = 429 //请求过多
	ClientSendChanExhaust  T = 497 //请求队列已经耗尽
	ClientCanceled         T = 498 //请求取消
	ClientStandardError    T = 499 //客户端标准错误
)

// server
const (
	ServerInternal           T = 500 //服务器内部错误
	ServerServiceUnavailable T = 503 //服务不可用
	ServerDeadlineExceeded   T = 504 //网关超时
	ServerServiceNotFound    T = 505 //服务未找到
	ServerStandardError      T = 599 //服务器标准错误
)

// remote
const (
	RemoteInternal      T = 600 //远程内部错误
	RemoteTimeout       T = 601 //远程超时错误
	RemoteStandardError T = 699 //远程标准错误
)

type T = uint16

// 所有错误，由这个接口包装，以便以msgp序列化，然后传递
type Error struct {
	Code    T      `msgpack:"c"`          // 错误码 (用于程序逻辑判断，如 1001=UserNotFound)
	Msg     string `msgpack:"m"`          // 错误信息 (用于日志和人类阅读)
	Data    []byte `msgpack:"d,allownil"` // (可选) 附加数据，例如具体的校验失败字段
	TraceID string `msgpack:"t"`          // (可选) 分布式追踪 ID
}

func (e *Error) Error() string {
	if e.Code == ClientStandardError || e.Code == ServerStandardError || e.Code == RemoteStandardError {
		return e.Msg
	}
	return fmt.Sprintf("code=%d msg=%s", e.Code, e.Msg)
}

func Err(code T, msg string) *Error {
	return &Error{Code: code, Msg: msg}
}

func Errf(code T, msg string, args ...any) *Error {
	return &Error{Code: code, Msg: fmt.Sprintf(msg, args...)}
}
