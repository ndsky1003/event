package event

import (
	"fmt"
	"testing"
	"time"

	"github.com/ndsky1003/event/v2/eventname"
)

func TestMain(m *testing.M) {
	fmt.Println("start")
	go NewServer().Listen("127.0.0.1:8080")
	time.Sleep(1e8)
	c := Dial("127.0.0.1:8080")
	c.On("ppxia", func(name string) error {
		fmt.Println("receive:", name)
		return nil
	})
	time.Sleep(1e8)

	fmt.Println("start end")

	m.Run()
	fmt.Println("end")
}

func TestOnRejectsNilCallback(t *testing.T) {
	var typedNil func() error
	for _, tc := range []struct {
		name     string
		callback any
	}{
		{name: "nil"},
		{name: "typed nil", callback: typedNil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c Client
			if err := c.On("x", tc.callback); err == nil {
				t.Fatal("空回调应返回错误")
			}
			if len(c.topics) != 0 {
				t.Fatal("空回调不应加入本地订阅")
			}
		})
	}
}

func TestOnRejectsVariadicCallback(t *testing.T) {
	var c Client
	if err := c.On("x", func(...int) error { return nil }); err == nil {
		t.Fatal("可变参数回调应返回错误")
	}
	if len(c.topics) != 0 {
		t.Fatal("可变参数回调不应加入本地订阅")
	}
}

func BenchmarkEmit(b *testing.B) {
	c := Dial("127.0.0.1:8080")
	time.Sleep(1e8)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = c.Emit(eventname.T("ppxia"), "lppp")
	}
}
