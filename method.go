package event

import (
	"reflect"

	"github.com/ndsky1003/event/v2/topic"
)

type method struct {
	function  reflect.Value
	argsType  []*argType
	argsCount int
}

// topicEntry 保存跨连接保留的本地订阅及回调列表。
type topicEntry struct {
	tp      *topic.Topic
	methods []*method
}

type argType struct {
	at reflect.Type
}
