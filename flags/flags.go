//go:generate msgp -tests=false
package flags

type T uint8

// 请求标志位。
const (
	// Debug 由发布者设置，控制监听端和服务端是否附加调试上下文。
	Debug T = 1 << iota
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
