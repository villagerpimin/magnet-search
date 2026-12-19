package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pigzhu/magnet-search/internal/magnet"
	"github.com/pigzhu/magnet-search/internal/whatslink"
)

// 预览信息与预览图的缓存参数。
const (
	// previewCacheTTL 预览信息缓存有效期
	previewCacheTTL = 30 * time.Minute
	// previewCacheMax 最多缓存多少份预览信息
	previewCacheMax = 256
	// previewMissTTL "确认拿不到预览信息"的缓存时长。
	// 与文件列表一样：失败也短暂记住，免得每点一次详情就重打一次上游。
	previewMissTTL = 10 * time.Minute
	// previewMissMax 负缓存最多保留多少条
	previewMissMax = 512
	// previewTimeout 查询 whatslink.info 的总预算
	previewTimeout = 15 * time.Second
	// previewDefaultGap 两次 whatslink.info 查询的最小间隔。
	// 匿名调用按 IP 限配额，连续打开多个详情时排队放行，避免撞上限额后整批失败。
	previewDefaultGap = time.Second
	// previewImageTTL 预览图缓存有效期
	previewImageTTL = 2 * time.Hour
	// previewImageMaxBytes 预览图缓存最多占用的内存
	previewImageMaxBytes = 48 << 20
	// previewImageTimeout 取一张预览图的预算
	previewImageTimeout = 20 * time.Second
	// previewImageLimit 单张预览图的大小上限
	previewImageLimit = 8 << 20
	// previewAPILimit 查询接口响应解压后的大小上限
	previewAPILimit = 1 << 20
)

// gunzipLimited 在响应体被 gzip 压缩时解压，并把解压结果限制在 limit 字节以内；非 gzip 响应原样返回。
// 共享客户端显式设置了 Accept-Encoding: gzip，Go 的 Transport 因此不会自动解压，
// 查询接口与图片主机都可能返回压缩后的字节。
func gunzipLimited(data []byte, limit int64) ([]byte, error) {
	if len(data) < 2 || data[0] != 0x1f || data[1] != 0x8b {
		return data, nil
	}
	r, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("响应解压后超过 %d 字节上限", limit)
	}
	return raw, nil
}

// previewResponse 是 /api/preview 的响应，截图地址已改写成走本地代理的路径。
type previewResponse struct {
	// InfoHash 被查询的 info hash
	InfoHash string `json:"info_hash"`
	// Type 内容形态：FILE / FOLDER
	Type string `json:"type"`
	// FileType 内容类型：video / audio / folder 等
	FileType string `json:"file_type"`
	// Name 资源名称
	Name string `json:"name"`
	// Size 总大小（字节）
	Size int64 `json:"size"`
	// Count 包含的文件数
	Count int `json:"count"`
	// Source 数据来源，固定为 whatslink
	Source string `json:"source"`
	// Screenshots 预览图列表，没有时为空数组
	Screenshots []previewShot `json:"screenshots"`
}

// previewShot 是一张预览图：Time 是视频内时间位置（秒，未知为 0），
// URL 指向本服务的图片代理 /api/preview/image。
type previewShot struct {
	Time int64  `json:"time"`
	URL  string `json:"url"`
}

// previewCache 缓存按 info hash 查询到的预览信息，并记住短时间内的失败。
type previewCache struct {
	mu      sync.Mutex
	entries map[string]*previewEntry
	order   []string
	misses  map[string]time.Time
}

// previewEntry 是一份缓存的预览信息。
type previewEntry struct {
	link    *whatslink.Link
	created time.Time
}

// newPreviewCache 创建预览信息缓存。
func newPreviewCache() *previewCache {
	return &previewCache{
		entries: make(map[string]*previewEntry),
		misses:  make(map[string]time.Time),
	}
}

// get 取出未过期的预览信息。
func (c *previewCache) get(hash string) (*whatslink.Link, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[hash]
	if !ok {
		return nil, false
	}
	if time.Since(entry.created) > previewCacheTTL {
		delete(c.entries, hash)
		c.removeOrder(hash)
		return nil, false
	}
	return entry.link, true
}

// put 写入预览信息，超过上限时淘汰最旧的一份。
func (c *previewCache) put(hash string, link *whatslink.Link) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.entries[hash]; !ok {
		c.order = append(c.order, hash)
	}
	c.entries[hash] = &previewEntry{link: link, created: time.Now()}
	delete(c.misses, hash)
	for len(c.order) > previewCacheMax {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.entries, oldest)
	}
}

// missed 判断该哈希是否在近期查询失败过。
func (c *previewCache) missed(hash string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	at, ok := c.misses[hash]
	if !ok {
		return false
	}
	if time.Since(at) > previewMissTTL {
		delete(c.misses, hash)
		return false
	}
	return true
}

// markMiss 记录一次查询失败。
func (c *previewCache) markMiss(hash string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.misses) >= previewMissMax {
		for h, at := range c.misses {
			if time.Since(at) > previewMissTTL {
				delete(c.misses, h)
			}
		}
		if len(c.misses) >= previewMissMax {
			c.misses = make(map[string]time.Time)
		}
	}
	c.misses[hash] = time.Now()
}

// clear 清空预览信息与失败记录，返回各自的条数。
func (c *previewCache) clear() (entries int, misses int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entries, misses = len(c.entries), len(c.misses)
	c.entries = make(map[string]*previewEntry)
	c.order = nil
	c.misses = make(map[string]time.Time)
	return entries, misses
}

// removeOrder 从顺序表里移除某个键。
func (c *previewCache) removeOrder(hash string) {
	for i, k := range c.order {
		if k == hash {
			c.order = append(c.order[:i], c.order[i+1:]...)
			return
		}
	}
}

// previewImageCache 以总字节数为上限缓存转发过的预览图，按最近使用淘汰。
type previewImageCache struct {
	mu         sync.Mutex
	entries    map[string]*previewImageEntry
	order      []string
	totalBytes int
	maxBytes   int
	ttl        time.Duration
}

// previewImageEntry 是一张缓存的预览图。
type previewImageEntry struct {
	data        []byte
	contentType string
	created     time.Time
}

// newPreviewImageCache 创建预览图缓存。
func newPreviewImageCache() *previewImageCache {
	return &previewImageCache{
		entries:  make(map[string]*previewImageEntry),
		maxBytes: previewImageMaxBytes,
		ttl:      previewImageTTL,
	}
}

// get 取出未过期的预览图，命中后移到队尾表示最近使用。
func (c *previewImageCache) get(id string) (*previewImageEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[id]
	if !ok {
		return nil, false
	}
	if time.Since(entry.created) > c.ttl {
		c.totalBytes -= len(entry.data)
		delete(c.entries, id)
		c.removeOrder(id)
		return nil, false
	}
	c.moveToEnd(id)
	return entry, true
}

// put 写入预览图，超出内存上限时从最久未使用的一张开始淘汰。
func (c *previewImageCache) put(id string, entry *previewImageEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.entries[id]; ok {
		c.totalBytes -= len(old.data)
		c.moveToEnd(id)
	} else {
		c.order = append(c.order, id)
	}
	c.entries[id] = entry
	c.totalBytes += len(entry.data)
	for c.totalBytes > c.maxBytes && len(c.order) > 0 {
		oldest := c.order[0]
		c.order = c.order[1:]
		if old, ok := c.entries[oldest]; ok {
			c.totalBytes -= len(old.data)
			delete(c.entries, oldest)
		}
	}
}

// clear 清空全部预览图并返回张数。
func (c *previewImageCache) clear() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(c.entries)
	c.entries = make(map[string]*previewImageEntry)
	c.order = nil
	c.totalBytes = 0
	return n
}

// removeOrder 从顺序表里移除某个键。
func (c *previewImageCache) removeOrder(id string) {
	for i, k := range c.order {
		if k == id {
			c.order = append(c.order[:i], c.order[i+1:]...)
			return
		}
	}
}

// moveToEnd 把键移到顺序表队尾。
func (c *previewImageCache) moveToEnd(id string) {
	for i, k := range c.order {
		if k == id {
			c.order = append(append(c.order[:i], c.order[i+1:]...), id)
			return
		}
	}
}

// clearPreviewInto 清空预览信息与预览图缓存，把条数写进 cleared。
func (s *Server) clearPreviewInto(cleared map[string]int) {
	entries, misses := s.previews.clear()
	cleared["preview"], cleared["preview_misses"] = entries, misses
	cleared["preview_images"] = s.previewImages.clear()
}

// handlePreview 按 info hash 查询 whatslink.info 的链接信息与预览图。
// 命中缓存直接返回；查询失败与未知资源都记一次负缓存，refresh=1 或清空缓存可绕过。
func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request) {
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
		if link, ok := s.previews.get(hash); ok {
			writeJSON(w, http.StatusOK, buildPreviewResponse(hash, link))
			return
		}
		if s.previews.missed(hash) {
			writeJSON(w, http.StatusNotFound, map[string]string{
				"error": "刚才没拿到该磁力的预览，稍后再试或清空缓存重试",
			})
			return
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), previewTimeout)
	defer cancel()
	link, err := s.fetchPreview(ctx, hash)
	if err != nil {
		s.previews.markMiss(hash)
		if errors.Is(err, whatslink.ErrUnknown) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "whatslink.info 暂无该磁力的预览信息"})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "获取预览信息失败"})
		return
	}
	s.previews.put(hash, link)
	writeJSON(w, http.StatusOK, buildPreviewResponse(hash, link))
}

// fetchPreview 在限速闸门之后查询 whatslink.info。
func (s *Server) fetchPreview(ctx context.Context, hash string) (*whatslink.Link, error) {
	if err := s.waitPreviewTurn(ctx); err != nil {
		return nil, err
	}
	client, err := s.upstreamClient(previewTimeout, 1)
	if err != nil {
		return nil, err
	}
	data, err := client.Get(ctx, whatslink.QueryURL(s.previewAPIBase, hash))
	if err != nil {
		return nil, err
	}
	data, err = gunzipLimited(data, previewAPILimit)
	if err != nil {
		return nil, err
	}
	link, err := whatslink.Parse(data)
	if err != nil {
		return nil, err
	}
	if !link.Known() {
		return nil, whatslink.ErrUnknown
	}
	return link, nil
}

// waitPreviewTurn 按 previewGap 串行放行对 whatslink.info 的查询。
// 先登记自己的时间槽再去等待，并发的请求因此会依次错开而不是同时打出去。
func (s *Server) waitPreviewTurn(ctx context.Context) error {
	s.previewGate.Lock()
	at := s.previewNext
	now := time.Now()
	if at.Before(now) {
		at = now
	}
	s.previewNext = at.Add(s.previewGap)
	s.previewGate.Unlock()

	if d := time.Until(at); d > 0 {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
	return nil
}

// buildPreviewResponse 把 whatslink 的响应转换成界面用的结构。
// 截图地址只保留 whatslink 自家的图片 ID，浏览器改从本地代理取图：
// 出网走服务端的代理设置，也不把用户 IP 暴露给图片主机。
func buildPreviewResponse(hash string, link *whatslink.Link) previewResponse {
	shots := make([]previewShot, 0, len(link.Screenshots))
	for _, sc := range link.Screenshots {
		id, ok := whatslink.ScreenshotID(sc.Screenshot)
		if !ok {
			continue
		}
		shots = append(shots, previewShot{Time: sc.Time, URL: "/api/preview/image?id=" + url.QueryEscape(id)})
	}
	return previewResponse{
		InfoHash:    hash,
		Type:        link.Type,
		FileType:    link.FileType,
		Name:        link.Name,
		Size:        link.Size,
		Count:       link.Count,
		Source:      "whatslink",
		Screenshots: shots,
	}
}

// handlePreviewImage 代理转发 whatslink 的预览图并缓存在内存里。
// 只接受十六进制图片 ID，图片固定从 s.previewImageBase 取，
// 不能拿它当任意 URL 的代理。
func (s *Server) handlePreviewImage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "只支持 GET"})
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if !whatslink.ValidImageID(id) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "预览图 ID 不正确"})
		return
	}
	if img, ok := s.previewImages.get(id); ok {
		writePreviewImage(w, img)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), previewImageTimeout)
	defer cancel()
	client, err := s.upstreamClient(previewImageTimeout, 1)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "预览图获取失败"})
		return
	}
	// 图片主机是 CDN，不必像查询接口那样按配额节制
	client.SetMinGap(0)
	data, err := client.Get(ctx, s.previewImageBase+id)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "预览图获取失败"})
		return
	}
	data, err = gunzipLimited(data, previewImageLimit)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "预览图数据无效"})
		return
	}
	if len(data) == 0 || len(data) > previewImageLimit {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "预览图数据无效"})
		return
	}
	contentType := http.DetectContentType(data)
	if !strings.HasPrefix(contentType, "image/") {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "预览图数据无效"})
		return
	}
	img := &previewImageEntry{data: data, contentType: contentType, created: time.Now()}
	s.previewImages.put(id, img)
	writePreviewImage(w, img)
}

// writePreviewImage 输出一张预览图，并让浏览器按图片有效期缓存。
func writePreviewImage(w http.ResponseWriter, img *previewImageEntry) {
	w.Header().Set("Content-Type", img.contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(img.data)))
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(img.data)
}
