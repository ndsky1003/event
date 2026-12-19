# event

Go 进程间事件总线，支持 TCP 和 Unix domain socket。服务端按事件名路由，客户端可以订阅、广播通知、等待执行结果，或随机选择一个监听者处理请求。

## 快速开始

需要 Go 1.24 或更高版本。在自己的 Go 模块中安装，导入路径保留 `/v2`。

```bash
go get github.com/ndsky1003/event/v2
```

把下面的示例保存为 `main.go`，确认本机 8080 端口空闲后运行 `go run .`。示例在一个进程内启动服务端和两个独立的 TCP 客户端。看到 `配置版本 42 已检查` 表示监听端确实执行了回调。

**`Dial` 和 `On` 都是异步的。** `Dial` 返回时可能还未连上，`On` 返回 nil 只表示回调已登记到本地。服务端没有匹配的监听者时，`Emit` 也会返回 nil。示例只重试可重复执行的版本检查，并用回调设置的标记判断是否送达。

```go
package main

import (
    "errors"
    "fmt"
    "sync/atomic"
    "time"

    "github.com/ndsky1003/event/v2"
)

func main() {
    const addr = "127.0.0.1:8080"
    srv := event.NewServer()
    go srv.Listen(addr)
    defer srv.Shutdown()

    sub := event.Dial(addr)
    defer sub.Close()
    var checked atomic.Bool
    if err := sub.On("config.check", func(version int) error {
        fmt.Printf("配置版本 %d 已检查\n", version)
        checked.Store(true)
        return nil
    }); err != nil {
        panic(err)
    }

    pub := event.Dial(addr, event.ClientOptions().SetTimeout(2*time.Second))
    defer pub.Close()
    deadline := time.Now().Add(10 * time.Second)
    for time.Now().Before(deadline) {
        err := pub.Emit("config.check", 42)
        if err != nil && !errors.Is(err, event.ErrClientNoConnect) {
            panic(err)
        }
        if checked.Load() {
            return
        }
        time.Sleep(100 * time.Millisecond)
    }
    panic("未收到版本检查事件")
}
```

示例退出时，主动关闭连接可能产生 `ErrConnClosed` 和 `EOF` 日志。

跨进程部署时，将服务端、监听者和发布者分别运行。需要确认特定监听者已就绪时，由应用协调启动顺序并确认订阅生效。对扣款等有副作用的操作，重试前应先做业务去重。

## 发布方式

| 同步调用 | 异步调用 | 投递范围 | 完成条件 |
| --- | --- | --- | --- |
| `Send` | — | 广播 | 本地发送队列入队 |
| `Emit` | `EmitAsync` | 广播 | 所有目标都已结算，任一失败则返回错误 |
| `EmitSomeOne` | `EmitSomeOneAsnyc` | 随机一个监听连接 | 该目标结算 |
| `EmitFastest` | `EmitFastestAsync` | 广播 | 首个结果，包括错误 |

- `Send` 会报告本地校验、编码和写入错误。队列满时等待空位。它不等待远端响应，监听端将解码和回调错误汇总到日志。
- `EmitFastest` 返回后其他回调仍可能执行。当前实现中，断线或投递失败也可能先于正常响应返回。适合可重复执行的读取或计算。
- 服务端按监听连接去重，同一连接匹配多个订阅时只投递一次。监听端会调用所有匹配的本地回调。没有匹配目标时，三种请求均返回成功。
- 连接断开后，库不会自动重发未完成的请求。超时或断线时，业务代码可能已经执行。

### 异步与批量

异步调用返回 `*event.Call`。从 `Done` 接收一次结果后再读取 `Err`、`Req` 和 `Res`。本地失败或超时等未收到响应的情况下，`Res` 为 nil。

```go
call := client.EmitAsync("config.check", 42)
// 等待期间可以处理其他工作。
result := <-call.Done
if result.Err != nil {
    log.Print(result.Err)
}
```

`EmitBatch` 先逐条发起异步请求，再等待所有结果。返回值与输入顺序一致。大批量发送时建议分批，避免积压过多在途请求。

```go
errs := client.EmitBatch("config.check", []any{41}, []any{42})
for i, err := range errs {
    if err != nil {
        log.Printf("第 %d 项失败，%v", i, err)
    }
}
```

### Builder 单次配置

`Builder()` 默认使用 `BuildReq()`。可选 `BuildReqRandOne()` 或 `BuildReqFastest()`。这些设置只影响 `Emit()` 和 `EmitAsync()`，`Send()` 始终广播。

```go
opt := event.SendOptions().
    SetTimeout(3 * time.Second).
    SetCoderType(coder.JSON).
    SetDebug(false)

err := client.Builder().
    BuildReqRandOne().
    BuildEventName("config.check").
    BuildArgs(42).
    BuildSendOption(opt).
    Emit()
```

## 订阅与参数

`client.On(topic, callback)` 要求非 nil、固定参数的函数，且只返回一个 `error`。普通事件名精确匹配。字符串变量需转换为 `eventname.T`，字符串字面量可以直接传入。

正则订阅用一对 `/` 包裹表达式。首参必须为 `[]string`，内容来自 `regexp.FindStringSubmatch`。需要匹配整个事件名时加上 `^` 和 `$`。单独的 `/` 会返回错误。

```go
err := client.On("/^config[.]([a-z]+)$/", func(match []string, version int) error {
    // 收到 config.check 时，match[0] 为 config.check，match[1] 为 check。
    log.Printf("操作 %s，版本 %d", match[1], version)
    return nil
})
```

同一条消息的匹配回调顺序执行。解码失败会跳过当前回调。回调返回错误或 panic 后，后续回调仍可执行。panic 记为 `errcode.HandlerPanic`，`runtime.Goexit()` 会结束本次回调序列并记为 `errcode.InternalError`。

### 编解码约定

请求和响应共用 [msg.Msg](msg/msg.go)，消息框架固定使用 Msgp。事件参数的编码方式由 `Msg.Coder` 指定。子包均从 `github.com/ndsky1003/event/v2/` 下导入。

| 编码器 | 参数约定 |
| --- | --- |
| `coder.Msgp`（默认） | 优先使用 tinylib/msgp 生成的方法，其他类型回退到 vmihailenco/msgpack 反射编解码 |
| `coder.JSON` | 每个参数独立编码，带 4 字节大端长度前缀 |
| `coder.Raw` | 只传 `[]byte`，支持多个参数，保留 nil 与空切片的区别。多个回调可能共享底层字节，修改前请用 `bytes.Clone` 复制 |

- 单条消息最多 127 个事件参数，编码后整个帧体上限为 64 KiB，包含消息头字段和参数。缺失参数补零值，多余参数忽略。
- 回调参数可用 `T` 或 `*T`。注册 `**T` 等多层指针返回 `errcode.InvalidArgs`。指针参数缺失或发送方传入 `(*T)(nil)` 时，回调收到指向零值的非空指针，等同于 `new(T)`。裸 `nil` 没有类型信息，解码结果取决于编码器。
- 使用内置 Msgp 时，值参数和指针参数都用 `*T` 解码，可命中生成的 `UnmarshalMsg`。含 `time.Time` 的结构体请确保两端使用一致的时间扩展格式。生成编码使用类型 5，反射编码使用类型 -1。
- 保持收发两端的具体类型、整数位宽和字段标签一致。反射解码到 `interface{}` 可能丢失原始类型，整数缩窄可能静默截断。

## 连接与配置

`event.NewServer()` 创建服务端。`Listen(addr)` 和 `Listens(addrs ...string)` 均阻塞，绑定地址失败会 panic。多地址监听时，第一个地址由调用方监听，其余地址各自启动 goroutine。

```go
srv := event.NewServer(event.ServerOptions().SetSecret(secret))
go srv.Listens(":8080", "unix:///tmp/event.sock")

client := event.Dial("unix:///tmp/event.sock", event.ClientOptions().
    SetName("worker-1").
    SetSecret(secret))
defer client.Close()
```

`unix://` 前缀使用 Unix domain socket，其余地址使用 TCP。Unix socket 启动时要求路径可用，正常关闭会自动删除路径。监听期间请勿替换该路径下的文件。

- 从其他 goroutine 调用 `srv.Shutdown()` 停止监听、关闭连接并等待服务端退出。可重复调用，`IsShutdown()` 可查询关闭状态。
- 客户端断线后自动重连并重新注册本地订阅。调用 `client.Close()` 永久停止重连。第一次返回关闭原因，后续调用返回 nil。

| 选项 | 服务端默认值 | 客户端默认值 | 作用 |
| --- | --- | --- | --- |
| `SetSecret` | 空 | 空 | 握手密钥，双方需一致 |
| `SetHeartInterval` | 20s | 10s | 传输层心跳间隔 |
| `SetTimeout` | 10s | 未设置 | 请求超时，支持单次覆盖 |
| `SetName` | — | 空 | 客户端名称 |
| `SetCheckInterval` | — | 2s | 重连检查间隔，拨号或握手失败时指数退避 |
| `SetCoderType` | — | `coder.Msgp` | 参数编码，支持单次覆盖 |
| `SetDebug` | — | true | 在错误文本和通知错误日志中附加调试上下文，支持单次覆盖 |

### 超时

单次 `SendOptions().SetTimeout` 优先于客户端默认值。正值通过 `Msg.TimeOut` 按 int64 纳秒传输，各端独立计时。

| 位置 | 计时起点 | 没有正超时时 |
| --- | --- | --- |
| 发布端 | 请求入队后 | 不启动本地响应计时器 |
| 服务端 | 确定目标后、开始投递前 | 使用服务端默认超时 |
| 监听端 | 开始处理消息时 | 顺序执行，不限制回调时间 |

监听端的所有匹配回调共享本条消息的时间预算。超时后跳过未启动的回调，已启动的业务代码可能继续运行。三端超时均使用 `errcode.DeadlineExceeded`，通过 `Source` 区分。本地等待超时还可用 `errors.Is(err, context.DeadlineExceeded)` 判断。`Send` 不携带响应超时。

## 错误处理

成功时 `err == nil`。错误码 `0` 代表 `errcode.StandardError`。用 `errors.As` 读取 [msg.Error](msg/err.go)，用 `errors.Is` 匹配本地哨兵错误。业务自定义码从 1001 开始。

```go
const VersionConflict errcode.T = 1001

// 监听端可返回 event.Err(VersionConflict, "版本冲突")。
err := client.Emit("config.check", 42)
var detail *msg.Error
switch {
case errors.Is(err, event.ErrClientNoConnect):
    log.Print("客户端尚未连接")
case errors.As(err, &detail) && detail.Code == VersionConflict:
    log.Printf("版本冲突，%s", detail.Msg)
case err != nil:
    log.Print(err)
}
```

### 错误来源与调试

[errcode.T](errcode/t.go) 描述失败原因，[source.T](source/t.go) 标记当前请求中的来源。升级错误协议需同步更新服务端和客户端。旧版带角色前缀的错误码已合并，例如监听端解码失败使用 `detail.Code == errcode.DecodeError && detail.Source == source.RemoteClient`。

| 来源 | 含义 |
| --- | --- |
| `source.Unknown` | 尚未指定来源，例如底层 `ErrConnClosed` |
| `source.Client` | 发布端本地失败，例如未连接、会话被替换或客户端关闭 |
| `source.Server` | 服务端路由、投递、等待或聚合失败 |
| `source.RemoteClient` | 监听端解码或回调失败，包括回调透传的嵌套调用错误 |

服务端回传的错误可匹配 `event.ErrServer`，监听端错误还可匹配 `event.ErrRemoteClient`。

`ClientOptions().SetDebug(false)` 关闭调试上下文，`SendOptions().SetDebug(true)` 可为单次发送重新开启。开启时，回调上下文包含连接和请求序号、事件、订阅、编解码方式、耗时、失败阶段和函数位置。调试开关不改变 `Code`、`Source` 或 `errors.Is` 的匹配规则。

`Error()` 返回消息，`Detail()` 包含错误码，传给 `slog` 时还会记录已知来源。`event.Wrap`、`event.Wrapf` 和带 `%w` 的 `event.Errf` 保留本地原因。`WithCause` 在副本上替换原因，`detail.Unwrap()` 返回各分支。标准库的 `errors.Unwrap` 只支持单分支接口。本地错误链不会跨网络传输。

### 回调错误与聚合

- `event.ToError(nil)` 返回 nil。普通 Go 错误使用 `errcode.BusinessStandardError`（1000），类型化 nil 指针使用 `errcode.InternalError`。读取错误文本时若 `Error()` 发生 panic，优先保留已转换的分支或原始业务错误。
- 单个错误保留错误码、消息和附加数据 `Data`。用 `%w` 包装时保留上下文。服务端转发单个错误时保留其来源。
- 单个回调返回 `errors.Join` 时，单分支保留原码，多个普通分支使用 `BusinessStandardError`。多个回调或监听者均返回普通错误时使用 `StandardError`。多项中含非标准码时使用 `AggregateError`，明细合并为文本，来源标记执行聚合的一端。外层 `event.Errf` 显式指定的错误码优先。
- 注册确认和请求响应使用 `msgtype.Res`。成功时 `BodyCount=0` 且 Data 为空，失败时 `BodyCount=1` 且 Data 为 Msgp 编码的 `msg.Error`。响应超限时发送短错误 `errcode.ResponseTooLarge` 并保留序号。

## 测试与性能

构建、竞态测试和分进程压测命令见 [验证方式](TODO.md#验证方式)。评估吞吐时请记录监听者数量、发布并发、在途窗口和错误数。[历史压测数据](TODO.md#历史压测数据)仅供同条件对比。[已知问题](TODO.md#待修复缺陷)记录当前边界和复现条件。
