//go:generate msgp -tests=false
package flags

type T uint8

// Flag 位定义。目前只用了 bit0，其余 7 位留作后续扩展。
const (
	// FlagWrapError bit0：是否包装错误。由发布者发送时设置，随消息贯穿
	// 整条链路（远端监听者、服务端、发布者自身），统一决定各层是否包装错误。
	WrapError T = 1 << iota
)

func (f *T) Remove(flag T) *T {
	*f &^= flag
	return f
}

func (f *T) With(flag T) *T {
	*f |= flag
	return f
}

func (f T) Has(flag T) bool {
	return f&flag != 0
}
