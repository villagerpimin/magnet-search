package server

import (
	"sync"
	"time"

	"github.com/pigzhu/magnet-search/internal/app"
)

// 检索结果缓存的默认参数。
const (
	// cacheTTL 缓存有效期，超时后重新检索。
	// 完整结果与"有引擎失败"的结果一律按这个时长缓存：
	// 结果不全时由用户点「刷新」或「清空缓存」立刻重来，不做自动的短 TTL。
	cacheTTL = 30 * time.Minute
	// cacheMaxEntries 最多保留多少份结果。
	cacheMaxEntries = 8
)

// searchCache 保存最近若干次检索的完整排序结果。
// 翻页时直接对缓存结果切片，避免每点一次页码就重跑一遍网络检索。
type searchCache struct {
	mu      sync.Mutex
	entries map[string]*cacheEntry
	order   []string
	ttl     time.Duration
	max     int
}

// cacheEntry 是一份缓存的检索结果。
type cacheEntry struct {
	// outcome 完整排序结果
	outcome *app.Outcome
	// created 写入时间
	created time.Time
	// partial 结果是否残缺（写入时有引擎失败），只用于统计与提示
	partial bool
}

// newSearchCache 创建缓存。
func newSearchCache() *searchCache {
	return &searchCache{
		entries: make(map[string]*cacheEntry),
		ttl:     cacheTTL,
		max:     cacheMaxEntries,
	}
}

// get 取出未过期的缓存结果，第二个返回值表示这份结果是否残缺。
func (c *searchCache) get(key string) (*app.Outcome, bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return nil, false, false
	}
	if time.Since(entry.created) > c.ttl {
		delete(c.entries, key)
		c.removeOrder(key)
		return nil, false, false
	}
	return entry.outcome, entry.partial, true
}

// put 写入缓存，超过上限时淘汰最旧的一份。
// 有引擎失败的结果只做标记（供界面提示），有效期与完整结果一致。
func (c *searchCache) put(key string, outcome *app.Outcome) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.entries[key]; !ok {
		c.order = append(c.order, key)
	}
	c.entries[key] = &cacheEntry{
		outcome: outcome,
		created: time.Now(),
		partial: len(outcome.Failures) > 0,
	}
	for len(c.order) > c.max {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.entries, oldest)
	}
}

// clear 清空缓存并返回被清掉的条目数。
func (c *searchCache) clear() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(c.entries)
	c.entries = make(map[string]*cacheEntry)
	c.order = nil
	return n
}

// size 返回当前缓存条目数与其中残缺结果的条数。
func (c *searchCache) size() (total, partial int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range c.entries {
		if e.partial {
			partial++
		}
	}
	return len(c.entries), partial
}

// removeOrder 从顺序表里移除某个键。
func (c *searchCache) removeOrder(key string) {
	for i, k := range c.order {
		if k == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			return
		}
	}
}
