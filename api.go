package event

import (
	"errors"
	"reflect"

	"github.com/ndsky1003/event/v2/eventname"
	"github.com/ndsky1003/event/v2/msgtype"
	"github.com/ndsky1003/event/v2/topic"
)

func (this *Client) Emit(en eventname.T, args ...any) error {
	call := <-this.EmitAsync(en, args...).Done
	return call.Err
}

func (this *Client) EmitAsync(en eventname.T, args ...any) (call *Call) {
	opt := SendOptions()
	opt.mergeClientOption(this.opt)
	return this.send(msgtype.Req, en, *opt, args...)
}

// EmitSomeOne 随机选一个监听者投递（其余监听者不执行回调），等它返回。
// 与 Emit（广播给全部）不同，适用于"一件事只该被一个节点处理"的竞争消费者场景。
func (this *Client) EmitSomeOne(en eventname.T, args ...any) error {
	call := <-this.EmitSomeOneAsnyc(en, args...).Done
	return call.Err
}

func (this *Client) EmitSomeOneAsnyc(en eventname.T, args ...any) *Call {
	opt := SendOptions()
	opt.mergeClientOption(this.opt)
	return this.send(msgtype.ReqRandOne, en, *opt, args...)
}

// EmitFastest 广播给所有监听者，谁先回包就用谁的结果。
// 注意：所有监听者都会执行回调，只是结果只取最快的一个。因此只适用于
// 无副作用 / 幂等的场景（多副本读、冗余计算），有副作用的 topic 会重复执行。
func (this *Client) EmitFastest(en eventname.T, args ...any) error {
	call := <-this.EmitFastestAsync(en, args...).Done
	return call.Err
}

func (this *Client) EmitFastestAsync(en eventname.T, args ...any) *Call {
	opt := SendOptions()
	opt.mergeClientOption(this.opt)
	return this.send(msgtype.ReqFastest, en, *opt, args...)
}

// EmitBatch 批量发布：并发发送同一事件的多个参数组合，等所有监听者都响应后返回。
// 语义等同"并发调 N 次 EmitAsync 再等全部"，区别是这些消息会一起进发送队列，
// writePump 能攒批（writev 次数少、QPS 高）。返回与 argsList 一一对应的错误。
func (this *Client) EmitBatch(en eventname.T, argsList ...[]any) []error {
	if len(argsList) == 0 {
		return nil
	}
	calls := make([]*Call, 0, len(argsList))
	for _, args := range argsList {
		calls = append(calls, this.EmitAsync(en, args...))
	}
	errs := make([]error, len(calls))
	for i, call := range calls {
		<-call.Done
		errs[i] = call.Err
	}
	return errs
}

func (this *Client) Builder() *builder {
	return &builder{client: this}
}

// On 在本地添加回调，由后台任务向服务端注册 topic。
// 回调必须使用固定参数列表。
// 正则 topic 的回调首参必须是 []string，用于接收正则匹配结果。
func (this *Client) On(t eventname.T, Func any) error {
	if t == "" {
		return errors.New("eventname must not empty")
	}
	rv := reflect.ValueOf(Func)
	if !rv.IsValid() {
		return errors.New("regist func is nil")
	}
	if rv.Kind() != reflect.Func {
		return errors.New("on a not func")
	}
	if rv.IsNil() {
		return errors.New("regist func is nil")
	}
	rt := rv.Type()
	if rt.NumOut() != 1 {
		return errors.New("on regist func must has 1 return value")
	}
	if rt.Out(0) != errType {
		return errors.New("on regist func must has 1 return value of error")
	}
	if rt.IsVariadic() {
		return errors.New("variadic callbacks are not supported")
	}
	inCount := rt.NumIn()
	length := inCount
	newtp, err := topic.New(t)
	if err != nil {
		return err
	}
	var inStart int
	if newtp.IsReg {
		if inCount < 1 {
			return errors.New("regist reg Func, first param must exist")
		}
		if rt.In(0) != sliceType {
			return errors.New("regist reg Func, first param must []string type")
		}
		inStart = 1
		inCount = inCount - 1
	}

	argsType := make([]*argType, 0, inCount)
	for i := inStart; i < length; i++ {
		at := rt.In(i)
		argsType = append(argsType, &argType{at: at})
	}
	mType := &method{
		function:  rv,
		argsType:  argsType,
		argsCount: inCount,
	}
	this.rwl.Lock()
	var isExist bool
	var methods []*method
	var existIdx int
	for i := range this.topics {
		if this.topics[i].tp.Equal(t) {
			methods = append(this.topics[i].methods, mType)
			existIdx = i
			isExist = true
			break
		}
	}
	var append_topic *topicEntry
	if isExist {
		this.topics[existIdx].methods = methods
	} else {
		methods = []*method{mType}
		append_topic = &topicEntry{tp: newtp, methods: methods}
		this.topics = append(this.topics, append_topic)
	}
	this.rwl.Unlock()
	if append_topic != nil {
		this.regist_topic(append_topic)
	}
	return nil
}
