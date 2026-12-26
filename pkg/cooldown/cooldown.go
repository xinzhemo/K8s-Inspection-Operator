package cooldown

import (
	"sync"
	"time"
)

type CooldownCache struct {
	mu    sync.Mutex
	items map[string]time.Time
}

func New() *CooldownCache {
	return &CooldownCache{
		items: make(map[string]time.Time),
	}
}

// 只判断是否过冷却期
func (c *CooldownCache) ShouldAlert(key string, cooldown time.Duration) bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	last, ok := c.items[key]
	if ok && time.Since(last) < cooldown {
		return false
	}
	return true
}

// 告警成功后记录时间戳
func (c *CooldownCache) MarkAlerted(key string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items[key] = time.Now()
}

// 过期清理处理长期运行时map一直增长
func (c *CooldownCache) Clean(cooldown time.Duration) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	for key, last := range c.items {
		if now.Sub(last) >= cooldown {
			delete(c.items, key)
		}
	}
}
