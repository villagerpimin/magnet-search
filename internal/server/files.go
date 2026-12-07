package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/pigzhu/magnet-search/internal/httpx"
	"github.com/pigzhu/magnet-search/internal/magnet"
	"github.com/pigzhu/magnet-search/internal/metadata"
	"github.com/pigzhu/magnet-search/internal/torrent"
)

// 文件列表缓存的参数。
const (
	// torrentCacheTTL 是文件列表缓存有效期
	torrentCacheTTL = 30 * time.Minute
	// torrentCacheMax 是最多缓存多少份种子元数据
	torrentCacheMax = 256
	// torrentMissTTL 是"确认拿不到文件列表"的缓存时长。
	// 没有它，用户每点开一次详情就重拉一遍镜像，失败时白等十几秒；
	// 有了它，失败结果也只在短时间内记住，缓存可以手动清空。
	torrentMissTTL = 10 * time.Minute
	// torrentMissMax 是负缓存最多保留多少条
	torrentMissMax = 512
	// metadataTimeout 是通过 DHT 抓元数据的总预算
	metadataTimeout = 25 * time.Second
	// filesTimeout 是 /api/files 的总预算
	filesTimeout = 30 * time.Second
)

// maxTorrentFileSize 是允许解析的 .torrent 大小上限。
// 正常种子通常只有几十 KB；超过上限的响应不下载解析，避免异常镜像拖垮内存。
const maxTorrentFileSize = 16 << 20

// torrentCache 缓存按 info hash 拉取到的文件列表，并记住短时间内的失败。
type torrentCache struct {
	mu      sync.Mutex
	entries map[string]*torrentCacheEntry
	order   []string
	// misses 记录拉取失败的时间，值为拉取时刻
	misses map[string]time.Time
}

// torrentCacheEntry 是一份缓存的种子元数据。
type torrentCacheEntry struct {
	// meta 文件列表
	meta *torrent.Metainfo
	// created 写入时间
	created time.Time
}

// newTorrentCache 创建文件列表缓存。
func newTorrentCache() *torrentCache {
	return &torrentCache{
		entries: make(map[string]*torrentCacheEntry),
		misses:  make(map[string]time.Time),
	}
}

// get 取出未过期的文件列表。
func (c *torrentCache) get(hash string) (*torrent.Metainfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[hash]
	if !ok {
		return nil, false
	}
	if time.Since(entry.created) > torrentCacheTTL {
		delete(c.entries, hash)
		c.removeOrder(hash)
		return nil, false
	}
	return entry.meta, true
}

// put 写入文件列表，超过上限时淘汰最旧的一份。
func (c *torrentCache) put(hash string, meta *torrent.Metainfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.entries[hash]; !ok {
		c.order = append(c.order, hash)
	}
	c.entries[hash] = &torrentCacheEntry{meta: meta, created: time.Now()}
	delete(c.misses, hash)
	for len(c.order) > torrentCacheMax {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.entries, oldest)
	}
}

// missed 判断该哈希是否在近期失败过。
func (c *torrentCache) missed(hash string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	at, ok := c.misses[hash]
	if !ok {
		return false
	}
	if time.Since(at) > torrentMissTTL {
		delete(c.misses, hash)
		return false
	}
	return true
}

// markMiss 记录一次拉取失败。
func (c *torrentCache) markMiss(hash string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.misses) >= torrentMissMax {
		// 简单清理：丢掉过期项，仍然超量时清空重来
		for h, at := range c.misses {
			if time.Since(at) > torrentMissTTL {
				delete(c.misses, h)
			}
		}
		if len(c.misses) >= torrentMissMax {
			c.misses = make(map[string]time.Time)
		}
	}
	c.misses[hash] = time.Now()
}

// clear 清空文件缓存与失败记录，返回各自的条数。
func (c *torrentCache) clear() (entries int, misses int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entries, misses = len(c.entries), len(c.misses)
	c.entries = make(map[string]*torrentCacheEntry)
	c.order = nil
	c.misses = make(map[string]time.Time)
	return entries, misses
}

// removeOrder 从顺序表里移除某个键。
func (c *torrentCache) removeOrder(hash string) {
	for i, k := range c.order {
		if k == hash {
			c.order = append(c.order[:i], c.order[i+1:]...)
			return
		}
	}
}

// filesResponse 是文件列表接口的响应：种子元数据加上数据来源。
type filesResponse struct {
	*torrent.Metainfo
	// Source 数据来源：cache（内存缓存）、mirror（公共种子缓存站）、dht（对等端元数据）
	Source string `json:"source"`
}

// handleFiles 按 info hash 拉取种子元数据并返回文件列表与分类汇总。
//
// 取数顺序：内存缓存 → 公共 .torrent 镜像 → DHT 对等端（BEP 9）。
// 镜像只覆盖部分资源，对等端元数据能补上大部分缺口；两者都失败时记一次负缓存，
// 短时间内不再重试，用户可以手动清空缓存后立刻重试。
func (s *Server) handleFiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "只支持 GET"})
		return
	}
	hash, ok := magnet.NormalizeInfoHash(r.URL.Query().Get("hash"))
	if !ok || magnet.IsNullInfoHash(hash) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "info hash 不正确"})
		return
	}
	refresh := refreshRequested(r)
	if !refresh {
		if meta, ok := s.torrents.get(hash); ok {
			writeJSON(w, http.StatusOK, filesResponse{Metainfo: meta, Source: "cache"})
			return
		}
		if s.torrents.missed(hash) {
			writeJSON(w, http.StatusNotFound, map[string]string{
				"error": "刚才没拿到该磁力的文件数据，稍后再试或清空缓存重试",
			})
			return
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), filesTimeout)
	defer cancel()
	meta, source, err := s.loadMetainfo(ctx, hash)
	if err != nil {
		s.torrents.markMiss(hash)
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "暂无该磁力的文件数据"})
		return
	}
	s.torrents.put(hash, meta)
	writeJSON(w, http.StatusOK, filesResponse{Metainfo: meta, Source: source})
}

// loadMetainfo 同时尝试公共镜像与 DHT 对等端，谁先给出合法元数据就用谁。
//
// 两条通路互相独立：镜像只覆盖一部分资源，DHT 需要能出 UDP 且资源还有人在做种，
// 并行跑可以把"两边都失败"的等待时间压到最慢的那条，而不是两者相加。
func (s *Server) loadMetainfo(ctx context.Context, hash string) (*torrent.Metainfo, string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	type fetchResult struct {
		meta   *torrent.Metainfo
		source string
		err    error
	}
	results := make(chan fetchResult, 2)

	go func() {
		meta, err := s.loadFromMirror(ctx, hash)
		results <- fetchResult{meta: meta, source: "mirror", err: err}
	}()
	go func() {
		meta, err := s.loadFromPeers(ctx, hash)
		results <- fetchResult{meta: meta, source: "dht", err: err}
	}()

	var firstErr error
	for i := 0; i < 2; i++ {
		select {
		case r := <-results:
			if r.err == nil && r.meta != nil {
				return r.meta, r.source, nil
			}
			if firstErr == nil {
				firstErr = r.err
			}
		case <-ctx.Done():
			if firstErr == nil {
				firstErr = ctx.Err()
			}
			return nil, "", firstErr
		}
	}
	if firstErr == nil {
		firstErr = fmt.Errorf("镜像与对等端都没有元数据")
	}
	return nil, "", firstErr
}

// loadFromMirror 从公共 .torrent 缓存站取元数据。
func (s *Server) loadFromMirror(ctx context.Context, hash string) (*torrent.Metainfo, error) {
	metaCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	data, err := s.fetchTorrent(metaCtx, hash)
	if err != nil {
		return nil, err
	}
	meta, err := torrent.Parse(data)
	if err != nil {
		return nil, err
	}
	// 缓存服务偶尔会返回与请求哈希不一致的内容，必须核对后再展示
	if meta.InfoHash != hash {
		return nil, fmt.Errorf("种子文件与 info hash 不匹配")
	}
	return meta, nil
}

// loadFromPeers 通过 DHT 找到 peer 并用 BEP 9 抓取元数据。
func (s *Server) loadFromPeers(ctx context.Context, hash string) (*torrent.Metainfo, error) {
	raw, err := metadata.Fetch(ctx, metadata.Config{
		Nodes:          s.defaults.ResolvedDHTNodes(),
		OverallTimeout: metadataTimeout,
		// 复用检索时确认过的协议族：IPv4 被拦截时只连 IPv6 peer
		Families: s.currentFamilies(),
	}, hash)
	if err != nil {
		return nil, err
	}
	meta, err := torrent.ParseInfo(raw)
	if err != nil {
		return nil, err
	}
	if meta.InfoHash != hash {
		return nil, fmt.Errorf("对等端元数据与 info hash 不匹配")
	}
	return meta, nil
}

// fetchTorrent 从公共种子缓存拉取 .torrent 文件。
// 代理按界面里的设置优先生效，失败后回退直连。
func (s *Server) fetchTorrent(ctx context.Context, hash string) ([]byte, error) {
	s.settingsMu.RLock()
	saved := s.settings
	s.settingsMu.RUnlock()

	chain := splitList(saved.Proxy)
	chain = append(chain, "")
	client, err := httpx.New(httpx.Options{
		Proxies:       chain,
		ProxyUsername: saved.ProxyUsername,
		ProxyPassword: saved.ProxyPassword,
		Timeout:       10 * time.Second,
		Retries:       0,
	})
	if err != nil {
		return nil, err
	}

	mirrors := []string{
		"https://itorrents.net/torrent/%s.torrent",
		"https://itorrents.org/torrent/%s.torrent",
	}
	var lastErr error
	for _, base := range mirrors {
		data, err := client.Get(ctx, fmt.Sprintf(base, hash))
		if err == nil && len(data) > 0 {
			if len(data) > maxTorrentFileSize {
				lastErr = fmt.Errorf("种子文件过大: %d 字节", len(data))
				continue
			}
			if raw, err := gunzipTorrent(data); err == nil {
				return raw, nil
			}
			lastErr = fmt.Errorf("种子文件解压失败")
			continue
		}
		lastErr = err
	}
	return nil, fmt.Errorf("获取种子失败: %w", lastErr)
}

// gunzipTorrent 在响应体是 gzip 时解压，并再次限制解压后的大小。
func gunzipTorrent(data []byte) ([]byte, error) {
	if len(data) < 2 || data[0] != 0x1f || data[1] != 0x8b {
		return data, nil
	}
	r, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	raw, err := io.ReadAll(io.LimitReader(r, maxTorrentFileSize+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxTorrentFileSize {
		return nil, fmt.Errorf("解压后种子文件过大: %d 字节", len(raw))
	}
	return raw, nil
}
