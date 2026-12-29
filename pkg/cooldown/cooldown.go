package cooldown

import (
	"sync"
	"time"
)

type CooldownCache struct {
	mu    sync.Mutex
	items map[string]CooldownEntry
}
type CooldownEntry struct {
	at  time.Time
	ttl time.Duration
}

func New() *CooldownCache {
	return &CooldownCache{
		items: make(map[string]CooldownEntry)}
}

// 只判断是否过冷却期
func (c *CooldownCache) ShouldAlert(key string, cooldown time.Duration) bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	last, ok := c.items[key]
	if ok && time.Since(last.at) < cooldown {
		return false
	}
	return true
}

// 告警成功后记录时间戳
func (c *CooldownCache) MarkAlerted(key string, cooldown time.Duration) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items[key] = CooldownEntry{at: time.Now(), ttl: cooldown}
}

// 过期清理处理长期运行时map一直增长
func (c *CooldownCache) Clean() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	for key, e := range c.items {
		if now.Sub(e.at) >= e.ttl {
			delete(c.items, key)
		}
	}
}
