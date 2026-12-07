package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/pigzhu/magnet-search/internal/aggregate"
	"github.com/pigzhu/magnet-search/internal/app"
	"github.com/pigzhu/magnet-search/internal/engine"
	"github.com/pigzhu/magnet-search/internal/liveness"
	"github.com/pigzhu/magnet-search/internal/model"
	"github.com/pigzhu/magnet-search/internal/store"
	"github.com/pigzhu/magnet-search/internal/torrent"
)

// TestSearchCacheUnifiedTTL 校验完整结果与残缺结果使用同一个有效期，
// 残缺只作为一个标记保留（供界面提示），不会缩短缓存时间。
func TestSearchCacheUnifiedTTL(t *testing.T) {
	c := newSearchCache()
	complete := &app.Outcome{Query: "完整", Results: []aggregate.Candidate{{Result: modelResult("t")}}}
	c.put("complete", complete)
	partial := &app.Outcome{
		Query:    "残缺",
		Failures: []engine.Failure{{Engine: "bt4g", Err: errTest}},
	}
	c.put("partial", partial)

	if _, isPartial, ok := c.get("complete"); !ok || isPartial {
		t.Fatalf("完整结果应命中且非残缺，实际 ok=%v partial=%v", ok, isPartial)
	}
	if _, isPartial, ok := c.get("partial"); !ok || !isPartial {
		t.Fatalf("有引擎失败的结果应标记为残缺，实际 ok=%v partial=%v", ok, isPartial)
	}

	total, partialCount := c.size()
	if total != 2 || partialCount != 1 {
		t.Errorf("缓存统计 = %d 条（其中残缺 %d），期望 2 / 1", total, partialCount)
	}

	// 统一 TTL：刚到 30 分钟的结果仍然命中，超过之后两条一起失效
	c.mu.Lock()
	c.entries["complete"].created = time.Now().Add(-cacheTTL + time.Minute)
	c.entries["partial"].created = time.Now().Add(-cacheTTL + time.Minute)
	c.mu.Unlock()
	if _, _, ok := c.get("partial"); !ok {
		t.Error("未到期前残缺结果也应命中缓存")
	}
	c.mu.Lock()
	c.entries["complete"].created = time.Now().Add(-cacheTTL - time.Minute)
	c.entries["partial"].created = time.Now().Add(-cacheTTL - time.Minute)
	c.mu.Unlock()
	if _, _, ok := c.get("complete"); ok {
		t.Error("超过统一 TTL 的完整结果应失效")
	}
	if _, _, ok := c.get("partial"); ok {
		t.Error("超过统一 TTL 的残缺结果应失效")
	}
}

// TestSearchCacheExpires 校验超过自身 TTL 的条目会被丢弃。
func TestSearchCacheExpires(t *testing.T) {
	c := newSearchCache()
	c.put("k", &app.Outcome{Query: "q"})
	// 直接把写入时间推到过期，避免测试里真的等半小时
	c.mu.Lock()
	c.entries["k"].created = time.Now().Add(-cacheTTL - time.Minute)
	c.mu.Unlock()
	if _, _, ok := c.get("k"); ok {
		t.Fatal("过期条目不应命中")
	}
	if total, _ := c.size(); total != 0 {
		t.Errorf("过期条目应被删除，剩余 %d 条", total)
	}
}

// TestSearchCacheClear 校验清空返回被清条目数。
func TestSearchCacheClear(t *testing.T) {
	c := newSearchCache()
	c.put("a", &app.Outcome{Query: "a"})
	c.put("b", &app.Outcome{Query: "b"})
	if n := c.clear(); n != 2 {
		t.Errorf("清空条目数 = %d，期望 2", n)
	}
	if total, _ := c.size(); total != 0 {
		t.Errorf("清空后仍有 %d 条", total)
	}
}

// TestCacheClearAPI 校验清空接口：只接受 POST，返回各缓存被清条数。
func TestCacheClearAPI(t *testing.T) {
	srv := New(app.Options{}, nil, store.AppSettings{})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 先塞一条检索缓存与一条文件缓存，确认接口真的清掉了东西
	srv.cache.put("q", &app.Outcome{Query: "q"})
	srv.torrents.put("aa", emptyMetainfo("aa"))
	if total, _ := srv.cache.size(); total != 1 {
		t.Fatalf("准备阶段缓存条数 = %d，期望 1", total)
	}

	resp, err := http.Get(ts.URL + "/api/cache/clear")
	if err != nil {
		t.Fatalf("请求清空接口失败: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET 状态码 = %d，期望 405", resp.StatusCode)
	}

	body := doJSONPost(t, ts.URL+"/api/cache/clear", `{"scope":"all"}`)
	var out struct {
		Cleared map[string]int `json:"cleared"`
		Scope   string         `json:"scope"`
		Cached  int            `json:"search_cached"`
		Partial int            `json:"search_partial"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("解析响应失败: %v (%s)", err, body)
	}
	if out.Scope != "all" {
		t.Errorf("scope = %q，期望 all", out.Scope)
	}
	if out.Cleared["search"] != 1 || out.Cleared["files"] != 1 {
		t.Errorf("清空条数 = %v，期望 search=1 files=1", out.Cleared)
	}
	if total, _ := srv.cache.size(); total != 0 {
		t.Errorf("清空后检索缓存仍有 %d 条", total)
	}
	if _, ok := srv.torrents.get("aa"); ok {
		t.Error("清空后文件缓存不应命中")
	}
}

// TestCacheClearAPIScope 校验非法 scope 会被拒绝。
func TestCacheClearAPIScope(t *testing.T) {
	ts := httptest.NewServer(New(app.Options{}, nil, store.AppSettings{}).Handler())
	defer ts.Close()
	body := doJSONPost(t, ts.URL+"/api/cache/clear", `{"scope":"everything"}`)
	if !json.Valid(body) {
		t.Fatalf("响应不是合法 JSON: %s", body)
	}
	if status := postStatus(t, ts.URL+"/api/cache/clear", `{"scope":"everything"}`); status != http.StatusBadRequest {
		t.Errorf("非法 scope 状态码 = %d，期望 400", status)
	}
}

// TestRefreshRequested 校验绕过缓存的参数解析。
func TestRefreshRequested(t *testing.T) {
	cases := []struct {
		query string
		want  bool
	}{
		{"q=x", false},
		{"q=x&refresh=1", true},
		{"q=x&refresh=true", true},
		{"q=x&nocache=1", true},
		{"q=x&refresh=0", false},
		{"q=x&refresh=", false},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, "/api/search?"+tc.query, nil)
		if got := refreshRequested(req); got != tc.want {
			t.Errorf("refreshRequested(%q) = %v，期望 %v", tc.query, got, tc.want)
		}
	}
	if refreshRequested(nil) {
		t.Error("nil 请求不应判定为要求刷新")
	}
}

// TestFilesResponseHasGroups 校验文件列表响应带分类汇总。
func TestFilesResponseHasGroups(t *testing.T) {
	meta := emptyMetainfo("bb")
	meta.Groups = nil
	resp := filesResponse{Metainfo: meta, Source: "dht"}
	data, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("反序列化失败: %v", err)
	}
	if decoded["source"] != "dht" {
		t.Errorf("source = %v，期望 dht", decoded["source"])
	}
	if _, ok := decoded["groups"]; !ok {
		t.Errorf("响应缺少 groups 字段: %s", data)
	}
	if _, ok := decoded["files"]; !ok {
		t.Errorf("响应缺少 files 字段: %s", data)
	}
}

// errTest 是测试用的固定错误。
var errTest = testError("模拟引擎失败")

// testError 是可当 error 用的字符串类型。
type testError string

// Error 实现 error 接口。
func (e testError) Error() string { return string(e) }

// modelResult 构造一条最小的搜索结果。
func modelResult(title string) model.Result {
	return model.Result{Title: title, InfoHash: "e1fc140a6391357fa1cf08ddb70274f9c05eb88b"}
}

// emptyMetainfo 构造一份空文件列表的种子元数据。
func emptyMetainfo(hash string) *torrent.Metainfo {
	return &torrent.Metainfo{InfoHash: hash, Name: "t", Files: []torrent.File{}, Groups: []torrent.Group{}}
}

// doJSONPost 发一个 JSON POST 并返回响应体。
func doJSONPost(t *testing.T, url string, body string) []byte {
	t.Helper()
	resp, err := http.Post(url, "application/json", bytes.NewBufferString(body))
	if err != nil {
		t.Fatalf("POST %s 失败: %v", url, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读取响应失败: %v", err)
	}
	return data
}

// postStatus 发一个 JSON POST 并只返回状态码。
func postStatus(t *testing.T, url string, body string) int {
	t.Helper()
	resp, err := http.Post(url, "application/json", bytes.NewBufferString(body))
	if err != nil {
		t.Fatalf("POST %s 失败: %v", url, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// TestBuildSearchResponseFamilies 校验响应里的协议族标记：未知时留空，已探测时给出可读描述。
func TestBuildSearchResponseFamilies(t *testing.T) {
	out := &app.Outcome{
		Query:    "q",
		Families: liveness.IPv6Only(),
		Results:  []aggregate.Candidate{{Result: modelResult("t")}},
	}
	resp := buildSearchResponse(out, 10, 1, time.Now(), false)
	if resp.Families != "IPv6" {
		t.Errorf("families = %q，期望 IPv6", resp.Families)
	}

	unknown := buildSearchResponse(&app.Outcome{Query: "q"}, 10, 1, time.Now(), false)
	if unknown.Families != "" {
		t.Errorf("未探测时 families 应为空，实际 %q", unknown.Families)
	}
}
