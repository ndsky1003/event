package event

import (
	"time"

	"github.com/ndsky1003/event/v2/coder"
)

type ClientOption struct {
	name           *string
	secret         *string
	check_interval *time.Duration //链接检测,不能说断链了就马上去连,这会造成不必要的资源消耗。单位就是 time.Duration 本身,不要再乘 time.Second
	is_wrap_error  *bool
	coder_type     *coder.T //事件参数的编码方式,默认为 Msgp
	connOption
	timeout *time.Duration //等待所有监听者响应的超时。单位就是 time.Duration 本身,不要再乘 time.Second
}

func ClientOptions() *ClientOption {
	return new(ClientOption)
}

func (this *ClientOption) SetName(name string) *ClientOption {
	if this == nil {
		return this
	}
	this.name = &name
	return this
}

func (this *ClientOption) SetSecret(secret string) *ClientOption {
	if this == nil {
		return this
	}
	this.secret = &secret
	return this
}

// SetCheckInterval 断线重连的检测间隔。t 是完整的 time.Duration，例如 2*time.Second，不是秒数。
func (this *ClientOption) SetCheckInterval(t time.Duration) *ClientOption {
	if this == nil {
		return this
	}
	this.check_interval = &t
	return this
}

// SetHeartInterval 心跳间隔。t 是完整的 time.Duration，例如 20*time.Second，不是秒数。
func (this *ClientOption) SetHeartInterval(t time.Duration) *ClientOption {
	if this == nil {
		return this
	}
	this.HeartInterval = &t
	return this
}

func (this *ClientOption) SetIsWrapError(b bool) *ClientOption {
	if this == nil {
		return this
	}
	this.is_wrap_error = &b
	return this
}

// SetCoderType 设置事件参数的编码方式（Raw/JSON/Msgp），默认为 Msgp。
func (this *ClientOption) SetCoderType(t coder.T) *ClientOption {
	if this == nil {
		return this
	}
	this.coder_type = &t
	return this
}

// SetTimeout 设置请求的默认超时。正值同时用于客户端和服务端，非正值仅使用服务端默认超时。
func (this *ClientOption) SetTimeout(t time.Duration) *ClientOption {
	if this == nil {
		return this
	}
	this.timeout = &t
	return this
}

func (this *ClientOption) merges(opts ...*ClientOption) *ClientOption {
	for _, opt := range opts {
		this.merge(opt)
	}
	return this
}

func (this *ClientOption) merge(opt *ClientOption) {
	if opt == nil {
		return
	}
	this.connOption.merge(&opt.connOption)
	if opt.name != nil {
		this.name = opt.name
	}

	if opt.check_interval != nil {
		this.check_interval = opt.check_interval
	}

	if opt.secret != nil {
		this.secret = opt.secret
	}

	if opt.is_wrap_error != nil {
		this.is_wrap_error = opt.is_wrap_error
	}
	if opt.coder_type != nil {
		this.coder_type = opt.coder_type
	}
	if opt.timeout != nil {
		this.timeout = opt.timeout
	}
}

type ServerOption struct {
	Timeout        *time.Duration //等待所有监听者响应的超时。单位就是 time.Duration 本身,不要再乘 time.Second
	heart_interval *time.Duration //传输层心跳间隔。单位就是 time.Duration 本身
	secret         *string
}

func ServerOptions() *ServerOption {
	return new(ServerOption)
}

func (this *ServerOption) merges(opts ...*ServerOption) *ServerOption {
	for _, opt := range opts {
		this.merge(opt)
	}
	return this
}

func (this *ServerOption) merge(opt *ServerOption) {
	if opt == nil {
		return
	}
	if opt.Timeout != nil {
		this.Timeout = opt.Timeout
	}
	if opt.heart_interval != nil {
		this.heart_interval = opt.heart_interval
	}
	if opt.secret != nil {
		this.secret = opt.secret
	}
}

// SetTimeout 设置请求未指定正超时时，服务端等待监听者响应的默认时长。
func (this *ServerOption) SetTimeout(t time.Duration) *ServerOption {
	if this == nil {
		return this
	}
	this.Timeout = &t
	return this
}

// SetHeartInterval 传输层心跳间隔。t 是完整的 time.Duration，例如 20*time.Second，不是秒数。
func (this *ServerOption) SetHeartInterval(t time.Duration) *ServerOption {
	if this == nil {
		return this
	}
	this.heart_interval = &t
	return this
}

func (this *ServerOption) SetSecret(secret string) *ServerOption {
	if this == nil {
		return this
	}
	this.secret = &secret
	return this
}

type SendOption struct {
	timeout     *time.Duration
	ct          *coder.T
	is_wrap_err *bool
}

func SendOptions() *SendOption {
	return &SendOption{}
}

// SetTimeout 覆盖本次请求两端的超时。非正值禁用客户端计时，服务端使用默认超时。
func (this *SendOption) SetTimeout(t time.Duration) *SendOption {
	if this == nil {
		return this
	}
	this.timeout = &t
	return this
}

// SetCoderType 设置本次发送的事件参数编码方式（Raw/JSON/Msgp），默认跟随客户端。
func (this *SendOption) SetCoderType(t coder.T) *SendOption {
	if this == nil {
		return this
	}
	this.ct = &t
	return this
}

// SetIsWrapError 设置本次发送是否包装错误，覆盖客户端的默认值。
// 该值会写进 msg.Msg.Flag 随消息贯穿整条链路，控制远端监听者、服务端与发布者自身的错误包装。
func (this *SendOption) SetIsWrapError(b bool) *SendOption {
	if this == nil {
		return this
	}
	this.is_wrap_err = &b
	return this
}

func (this *SendOption) merges(opts ...*SendOption) *SendOption {
	for _, opt := range opts {
		this.merge(opt)
	}
	return this
}

func (this *SendOption) merge(opt *SendOption) {
	if opt == nil {
		return
	}
	if opt.timeout != nil {
		this.timeout = opt.timeout
	}
	if opt.ct != nil {
		this.ct = opt.ct
	}
	if opt.is_wrap_err != nil {
		this.is_wrap_err = opt.is_wrap_err
	}
}

func (this *SendOption) mergeClientOption(opt *ClientOption) *SendOption {
	if this.timeout == nil && opt.timeout != nil {
		this.timeout = opt.timeout
	}
	if this.ct == nil && opt.coder_type != nil {
		this.ct = opt.coder_type
	}
	if this.is_wrap_err == nil && opt.is_wrap_error != nil {
		this.is_wrap_err = opt.is_wrap_error
	}
	return this
}
