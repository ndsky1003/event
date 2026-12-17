package event

import (
	"github.com/ndsky1003/event/v2/eventname"
	"github.com/ndsky1003/event/v2/msgtype"
)

type builder struct {
	client *Client
	t      msgtype.T
	en     eventname.T
	opt    SendOption
	args   []any
}

func (this *builder) BuildReq() *builder {
	this.t = msgtype.Req
	return this
}

func (this *builder) BuildReqRandOne() *builder {
	this.t = msgtype.ReqRandOne
	return this
}

func (this *builder) BuildReqFastest() *builder {
	this.t = msgtype.ReqFastest
	return this
}

func (this *builder) BuildEventName(en eventname.T) *builder {
	this.en = en
	return this
}

func (this *builder) BuildSendOption(opts ...*SendOption) *builder {
	this.opt.merges(opts...)
	return this
}

func (this *builder) BuildArgs(args ...any) *builder {
	this.args = args
	return this
}

// Send 始终广播通知。BuildReq 系列选项只影响 Emit 和 EmitAsync。
func (this *builder) Send() error {
	return this.client.send(this.en, this.opt, this.args...)
}

func (this *builder) Emit() (err error) {
	call := <-this.EmitAsync().Done
	return call.Err
}

func (this *builder) EmitAsync() (call *Call) {
	return this.client.emitAsync(this.t, this.en, this.opt, this.args...)
}
