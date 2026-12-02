package rdb

import "sync"

// 事件类型：网页端靠这些类型渲染锁等待、冲突和分支决策。
const (
	EvLockWait    = "lock-wait"
	EvLockAcquire = "lock-acquire"
	EvConflict    = "conflict"
	EvDecision    = "decision"
	EvError       = "error"
	EvInfo        = "info"
)

// Event 是引擎运行过程中对外可见的一条观测事件。
type Event struct {
	Seq     int64          `json:"seq"`
	Session string         `json:"session"`
	Type    string         `json:"type"`
	Table   string         `json:"table,omitempty"`
	Message string         `json:"message"`
	Detail  map[string]any `json:"detail,omitempty"`
}

// EventBus 是进程内发布订阅。订阅者通道有缓冲，发布永不阻塞：
// 慢的网页消费者只会丢事件，不会拖住数据库执行。
type EventBus struct {
	mu      sync.Mutex
	subs    map[int64]chan Event
	nextSub int64
	seq     int64 // 全局事件序号
}

func newEventBus() *EventBus {
	return &EventBus{subs: map[int64]chan Event{}}
}

func (b *EventBus) Subscribe() (int64, <-chan Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := b.nextSub
	b.nextSub++
	ch := make(chan Event, 256)
	b.subs[id] = ch
	return id, ch
}

func (b *EventBus) Unsubscribe(id int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ch, ok := b.subs[id]; ok {
		delete(b.subs, id)
		close(ch)
	}
}

func (b *EventBus) publish(e Event) Event {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.seq++
	e.Seq = b.seq
	for _, ch := range b.subs {
		select {
		case ch <- e:
		default:
		}
	}
	return e
}

// 本地收集器：一次 Exec 调用内同步积累事件，放进 HTTP 响应。
type eventCollector struct {
	bus    *EventBus
	events []Event
}

func (c *eventCollector) add(session, typ, table, msg string, detail map[string]any) {
	ev := Event{
		Session: session,
		Type:    typ,
		Table:   table,
		Message: msg,
		Detail:  detail,
	}
	if c.bus != nil {
		ev = c.bus.publish(ev)
	}
	c.events = append(c.events, ev)
}
