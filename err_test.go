package event

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ndsky1003/event/v2/coder"
	"github.com/ndsky1003/event/v2/eventname"
	"github.com/ndsky1003/event/v2/msg"
	"github.com/tinylib/msgp/msgp"
)

func TestBusinessErrorRoundTrip(t *testing.T) {
	for _, code := range []T{BusinessStandardError, BusinessStandardError + 1, 65535} {
		want := Errf(code, "版本冲突 %d", 42)
		want.Data = []byte{1, 2}
		want.TraceID = "trace-42"
		data, err := want.MarshalMsg(nil)
		if err != nil {
			t.Fatal(err)
		}
		var got msg.Error
		rest, err := got.UnmarshalMsg(data)
		if err != nil || len(rest) != 0 || !reflect.DeepEqual(want, &got) {
			t.Fatalf("错误信息往返不一致: got=%+v want=%+v err=%v", got, *want, err)
		}
	}
}

func TestErrorText(t *testing.T) {
	for _, code := range []T{ClientStandardError, ServerStandardError, RemoteClientStandardError, BusinessStandardError} {
		if got := Err(code, "原始错误").Error(); got != "原始错误" {
			t.Fatalf("错误码 %d 未保留原文: %q", code, got)
		}
	}
	err := Err(BusinessStandardError+1, "订单不存在")
	if got := err.Error(); got != "订单不存在" {
		t.Fatalf("业务错误信息异常: %q", got)
	}
	if got := err.Detail(); got != "code=1001 msg=订单不存在" {
		t.Fatalf("完整错误描述异常: %q", got)
	}
	if got := slog.AnyValue(err).Resolve().String(); got != err.Detail() {
		t.Fatalf("日志错误描述异常: %q", got)
	}
}

func TestWrapError(t *testing.T) {
	if Wrap(ClientInternal, nil) != nil || Wrapf(ClientInternal, nil, "read %d", 1) != nil {
		t.Fatal("包装 nil 应返回 nil")
	}
	cause := &fs.PathError{Op: "read", Path: "config", Err: io.EOF}
	for _, err := range []error{
		Wrap(ClientInternal, cause),
		Wrapf(ClientInternal, cause, "load %d", 42),
		Errf(ClientInternal, "load: %w", cause),
	} {
		var detail *Error
		var pathErr *fs.PathError
		if !errors.As(err, &detail) || detail.Code != ClientInternal || !errors.As(err, &pathErr) || pathErr != cause || !errors.Is(err, io.EOF) {
			t.Fatalf("未保留错误链: %v", err)
		}
		if children := detail.Unwrap(); len(children) != 1 || children[0] != cause {
			t.Fatalf("单个底层错误异常: %v", children)
		}
	}
	if got := Wrapf(ClientStandardError, io.EOF, "read %d", 42).Error(); got != "read 42: EOF" {
		t.Fatalf("包装后的错误文本异常: %s", got)
	}
	multi := Errf(ServerInternal, "%w / %w", io.EOF, ErrConnClosed)
	if !errors.Is(multi, io.EOF) || !errors.Is(multi, ErrConnClosed) {
		t.Fatal("多个 %w 应保留所有错误")
	}
	if children := multi.Unwrap(); len(children) != 2 || children[0] != io.EOF || children[1] != ErrConnClosed {
		t.Fatalf("多个 %%w 应直接保留各分支: %v", children)
	}
}

func TestWithCause(t *testing.T) {
	pathErr := &fs.PathError{Op: "read", Path: "config", Err: io.EOF}
	input := []error{nil, ErrClient, nil, pathErr}
	base := Err(ClientInternal, "read").WithCause(ErrConnClosed)
	got := base.WithCause(input...)
	input[1] = nil
	var found *fs.PathError
	if len(got.Unwrap()) != 2 || !errors.Is(got, ErrClient) || !errors.Is(got, io.EOF) ||
		!errors.As(got, &found) || found != pathErr {
		t.Fatalf("未保留独立的非空错误分支: %v", got.Unwrap())
	}
	if errors.Is(got, ErrConnClosed) || !errors.Is(base, ErrConnClosed) || len(base.WithCause(nil).Unwrap()) != 0 {
		t.Fatal("替换或清空错误链时影响了原错误")
	}
}

func TestWrappedErrorWire(t *testing.T) {
	src := Errf(BusinessStandardError, "update: %w", io.EOF)
	data, err := src.MarshalMsg(nil)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := Err(src.Code, src.Msg).MarshalMsg(nil)
	if err != nil || !bytes.Equal(data, plain) {
		t.Fatalf("本地错误链不应改变编码: %v", err)
	}
	for _, stream := range []bool{false, true} {
		dst := Err(ClientInternal, "previous").WithCause(ErrClient, ErrServer)
		if stream {
			err = dst.DecodeMsg(msgp.NewReader(bytes.NewReader(data)))
		} else {
			_, err = dst.UnmarshalMsg(data)
		}
		if err != nil || dst.Code != src.Code || dst.Msg != "update: EOF" || len(dst.Unwrap()) != 0 {
			t.Fatalf("错误解码异常 stream=%v: %v, %v", stream, dst, err)
		}
	}
}

func requireCode(t *testing.T, err error, code T) *Error {
	t.Helper()
	var detail *Error
	if !errors.As(err, &detail) || detail.Code != code {
		t.Fatalf("期望错误码 %d，实际 %v", code, err)
	}
	return detail
}

func TestLocalErrorCodes(t *testing.T) {
	c := &Client{opt: ClientOptions().SetCoderType(coder.Raw)}
	requireCode(t, c.On("bad", func() {}), ClientReturnInvalid)
	requireCode(t, c.On("/[/", func([]string) error { return nil }), ClientInvalidArgs)
	requireCode(t, c.Emit(""), ClientInvalidArgs)
	err := c.Emit("test", "not bytes")
	requireCode(t, err, ClientEncodeError)
	if !errors.Is(err, ErrClient) {
		t.Fatal(err)
	}
	err = c.HandleMsg(nil, []byte{0xc1})
	requireCode(t, err, ClientDecodeError)
	if !errors.Is(err, ErrClient) {
		t.Fatal(err)
	}
}

func TestCallbackErrorContext(t *testing.T) {
	addr, _ := startServer(t)
	c := Dial(addr, ClientOptions().SetName("worker").SetCheckInterval(20*time.Millisecond))
	defer c.Close()
	const pattern = "/^order[0-9]+$/"
	if err := c.On(pattern, func([]string, string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := c.On(pattern, func([]string, string) error {
		return &Error{Code: 1001, Msg: "missing", TraceID: "trace-42"}
	}); err != nil {
		t.Fatal(err)
	}
	waitForRegistration(t, c)
	call := <-c.Builder().BuildEventName("order17").BuildArgs("private-value").
		BuildSendOption(SendOptions().SetTimeout(time.Second).SetCoderType(coder.JSON)).EmitAsync().Done
	detail := requireCode(t, call.Err, 1001)
	for _, field := range []string{
		"client:worker", "topic:" + pattern, "event:order17", "type:Req", "serverSeq:",
		"listenerSID:", "publisherSID:", fmt.Sprintf("publisherSeq:%d,", call.Req.Seq),
		"flag:0x1", "coder:JSON(1)", "args:1", fmt.Sprintf("bytes:%d,", len(call.Req.Data)),
		"timeout:1s", "elapsed:", "stage:invoke", "callback:2", "TestCallbackErrorContext.",
		"err_test.go:", "traceID:trace-42", "err:missing",
	} {
		if !strings.Contains(detail.Msg, field) {
			t.Fatalf("缺少 %q: %s", field, detail.Msg)
		}
	}
	if strings.Contains(detail.Msg, "private-value") {
		t.Fatal("错误上下文泄漏了参数值")
	}
}

func TestResponseErrorCodes(t *testing.T) {
	addr, _ := startServer(t, ServerOptions().SetTimeout(400*time.Millisecond))
	connect := func() *Client {
		c := Dial(addr, ClientOptions().SetCheckInterval(20*time.Millisecond))
		t.Cleanup(func() { c.Close() })
		waitFor(t, 3*time.Second, "connect", func() bool { return isConnected(c) })
		return c
	}
	sub, other, pub := connect(), connect(), connect()
	business := Err(BusinessStandardError+1, "conflict")
	business.Data = []byte("version")
	business.TraceID = "trace"
	release := make(chan struct{})
	defer close(release)
	on := func(c *Client, name eventname.T, fn any) {
		if err := c.On(name, fn); err != nil {
			t.Fatal(err)
		}
	}
	on(sub, "business", func() error { return business })
	on(sub, "wrapped", func() error { return fmt.Errorf("outer: %w", Err(1001, "missing")) })
	on(sub, "joined", func() error {
		return fmt.Errorf("outer: %w", errors.Join(Err(1001, "first"), Err(1002, "second")))
	})
	on(sub, "empty", func() error { return errors.New("") })
	on(sub, "panic", func() error { panic("boom") })
	on(sub, "decode", func(int) error { return nil })
	on(sub, "timeout", func() error { <-release; return nil })
	on(sub, "large", func() error { return errors.New(strings.Repeat("x", 64<<10)) })
	for _, c := range []*Client{sub, other} {
		on(c, "aggregate", func() error { return errors.New(strings.Repeat("x", 36<<10)) })
		waitForRegistration(t, c)
	}
	for _, wrap := range []bool{true, false} {
		call := <-pub.Builder().BuildEventName("business").BuildSendOption(SendOptions().SetIsWrapError(wrap).SetCoderType(coder.JSON)).EmitAsync().Done
		err := call.Err
		detail := requireCode(t, err, business.Code)
		if call.Res == nil || call.Res.Seq != call.Req.Seq || call.Res.BodyCount != 1 {
			t.Fatalf("错误响应未关联原请求: %+v", call.Res)
		}
		var wire msg.Error
		if rest, decodeErr := wire.UnmarshalMsg(call.Res.Data); decodeErr != nil || len(rest) != 0 ||
			wire.Code != detail.Code || wire.Msg != detail.Msg || !bytes.Equal(wire.Data, detail.Data) || wire.TraceID != detail.TraceID {
			t.Fatalf("响应 Data 未包含完整的 Msgp Error: %+v, %v", wire, decodeErr)
		}
		if !bytes.Equal(detail.Data, business.Data) || detail.TraceID != business.TraceID ||
			!strings.Contains(detail.Msg, "conflict") || (!wrap && detail.Msg != "conflict") ||
			errors.Is(err, ErrServer) != wrap || errors.Is(err, ErrRemoteClient) != wrap {
			t.Fatalf("业务错误回传异常 wrap=%t: %+v", wrap, *detail)
		}
	}
	wrapped := pub.Builder().BuildEventName("wrapped").BuildSendOption(SendOptions().SetIsWrapError(false)).Emit()
	detail := requireCode(t, wrapped, 1001)
	if wrapped.Error() != "outer: missing" || detail.Detail() != "code=1001 msg=outer: missing" {
		t.Fatalf("包装后的错误描述异常: %q", detail.Detail())
	}
	joined := pub.Builder().BuildEventName("joined").BuildSendOption(SendOptions().SetIsWrapError(false)).Emit()
	if got := requireCode(t, joined, RemoteClientAggregateError); got.Msg != "outer: code=1001 msg=first\ncode=1002 msg=second" {
		t.Fatalf("聚合响应异常: %q", got.Msg)
	}
	empty := pub.Builder().BuildEventName("empty").BuildSendOption(SendOptions().SetIsWrapError(false)).Emit()
	if requireCode(t, empty, BusinessStandardError).Error() != "" {
		t.Fatal(empty)
	}
	panicErr := pub.Emit("panic")
	requireCode(t, panicErr, RemoteClientHandlerPanic)
	if !errors.Is(panicErr, ErrRemoteClient) {
		t.Fatalf("监听端错误应能匹配 ErrRemoteClient: %v", panicErr)
	}
	decode := requireCode(t, pub.Emit("decode", "abc"), RemoteClientDecodeError)
	if !strings.Contains(decode.Msg, "stage:decode") || !strings.Contains(decode.Msg, "event:decode") {
		t.Fatalf("解码错误缺少回调上下文: %v", decode)
	}
	requireCode(t, pub.Emit("timeout"), ServerDeadlineExceeded)
	for name, want := range map[eventname.T]T{"large": RemoteClientResponseTooLarge, "aggregate": ServerResponseTooLarge} {
		select {
		case call := <-pub.EmitAsync(name).Done:
			requireCode(t, call.Err, want)
			if errors.Is(call.Err, ErrRemoteClient) != (want == RemoteClientResponseTooLarge) {
				t.Fatalf("超长响应的错误来源异常: %s, %v", name, call.Err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("超长响应未结算: %s", name)
		}
	}
}

func TestToErrorJoinedErrors(t *testing.T) {
	first := Err(1001, "first")
	first.TraceID, first.Data = "trace", []byte("data")
	second := Err(1002, "second")
	joined := errors.Join(first, second)
	const details = "code=1001 msg=first\ncode=1002 msg=second"
	for _, tc := range []struct {
		err  error
		code T
		text string
	}{
		{joined, RemoteClientAggregateError, details},
		{fmt.Errorf("both: %w / %w", first, second), RemoteClientAggregateError, "both: first / second\n" + details},
		{fmt.Errorf("outer: %w!", joined), RemoteClientAggregateError, "outer: " + details + "!"},
		{errors.Join(errors.New("plain"), second), RemoteClientAggregateError, "plain\ncode=1002 msg=second"},
		{errors.Join(errors.New("a"), errors.New("b")), BusinessStandardError, "a\nb"},
		{Errf(1003, "explicit: %w", joined), 1003, "explicit: first\nsecond"},
	} {
		got := ToError(tc.err)
		if got.Code != tc.code || got.Msg != tc.text || got.Data != nil || got.TraceID != "" {
			t.Fatalf("输入 %q，期望 %d %q，实际 %+v", tc.err, tc.code, tc.text, *got)
		}
	}
	single := ToError(fmt.Errorf("outer: %w", errors.Join(first)))
	if single.Code != first.Code || single.Msg != "outer: first" || single.TraceID != first.TraceID ||
		!bytes.Equal(single.Data, first.Data) || first.Msg != "first" {
		t.Fatalf("单个业务错误的上下文异常: %+v", *single)
	}
}

func TestToErrorNil(t *testing.T) {
	if ToError(nil) != nil {
		t.Fatal("nil 应保持为 nil")
	}
	var typedNil *Error
	if got := ToError(typedNil); got == nil || got.Code != RemoteClientInternal {
		t.Fatalf("类型化 nil 指针应返回 RemoteClientInternal，得到 %v", got)
	}
}

func TestStandardErrorClassification(t *testing.T) {
	plain := ToError(errors.New("plain"))
	if plain.Code != BusinessStandardError || !plain.IsStandard() || plain.Error() != "plain" {
		t.Fatalf("普通业务错误分类异常: %v", plain)
	}
	custom := ToError(fmt.Errorf("outer: %w", Err(BusinessStandardError+1, "custom")))
	if custom.Code != BusinessStandardError+1 || custom.IsStandard() {
		t.Fatalf("包装后的业务错误丢失状态码: %v", custom)
	}
	for _, pair := range [][2]T{{RemoteClientStandardError, RemoteClientAggregateError}, {ServerStandardError, ServerAggregateError}} {
		standard, aggregate := pair[0], pair[1]
		if got := aggregateErrors([]*Error{plain, plain}, standard, aggregate); got.Code != standard || got.Error() != "plain\nplain" {
			t.Fatalf("普通错误聚合异常: %v", got)
		}
		if got := aggregateErrors([]*Error{plain, custom}, standard, aggregate); got.Code != aggregate || got.IsStandard() || got.Msg != "plain\ncode=1001 msg=outer: custom" {
			t.Fatalf("自定义错误聚合异常: %v", got.Detail())
		}
	}
}
