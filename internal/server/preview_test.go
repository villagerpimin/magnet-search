package server

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pigzhu/magnet-search/internal/app"
	"github.com/pigzhu/magnet-search/internal/store"
	"github.com/pigzhu/magnet-search/internal/whatslink"
)

// previewTestHash 是测试里固定的 info hash。
const previewTestHash = "01b845bdd7d5b50326745ca9c5013cbd69ed122c"

// previewShotID 是测试里固定的一张预览图 ID。
const previewShotID = "13e708d6f0868af9bd8d96f4516d14c2"

// newPreviewTestServer 启动一个假上游，并返回把预览接口指向上游的服务实例。
func newPreviewTestServer(t *testing.T, upstream http.Handler) (*Server, *httptest.Server) {
	t.Helper()
	up := httptest.NewServer(upstream)
	t.Cleanup(up.Close)
	srv := New(app.Options{}, nil, store.AppSettings{})
	srv.previewAPIBase = up.URL + "/api/v1/link"
	srv.previewImageBase = up.URL + "/image/"
	srv.previewGap = 0
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

// getBody 发 GET 请求并返回状态码与响应体。
func getBody(t *testing.T, rawURL string) (int, []byte) {
	t.Helper()
	resp, err := http.Get(rawURL)
	if err != nil {
		t.Fatalf("请求 %s 失败: %v", rawURL, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读取 %s 响应失败: %v", rawURL, err)
	}
	return resp.StatusCode, body
}

// TestPreviewAPIRejectsBadHash 校验 hash 缺失或非法时直接返回 400，不请求上游。
func TestPreviewAPIRejectsBadHash(t *testing.T) {
	_, ts := newPreviewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("非法 hash 不应请求上游: %s", r.URL)
		w.WriteHeader(http.StatusInternalServerError)
	}))

	paths := []string{
		"/api/preview",
		"/api/preview?hash=bad",
		"/api/preview?hash=" + strings.Repeat("0", 40),
	}
	for _, path := range paths {
		status, body := getBody(t, ts.URL+path)
		if status != http.StatusBadRequest {
			t.Errorf("%s 状态码 = %d，期望 400", path, status)
		}
		if !json.Valid(body) {
			t.Errorf("%s 响应不是合法 JSON: %s", path, body)
		}
	}
}

// TestPreviewAPIReturnsProxiedScreenshots 校验：
// 查询上游时带的是完整磁力链接；截图地址改写成走本地代理的路径；
// 非 whatslink 主机的截图被丢弃；同一 hash 第二次请求命中缓存。
func TestPreviewAPIReturnsProxiedScreenshots(t *testing.T) {
	var calls int32
	_, ts := newPreviewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if got, want := r.URL.Query().Get("url"), "magnet:?xt=urn:btih:"+previewTestHash; got != want {
			t.Errorf("上游收到 url = %q，期望 %q", got, want)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"error":"","type":"FOLDER","file_type":"folder","name":"ssis-001","size":6626003677,"count":4,"screenshots":[`+
			`{"time":0,"screenshot":"https://whatslink.link/image/`+previewShotID+`"},`+
			`{"time":125,"screenshot":"https://whatslink.info/image/819b4c291ba41858ffeb413f18110dcc"},`+
			`{"time":0,"screenshot":"https://evil.example/image/244a59f551f77efe37faaddac63fe7c5"}]}`)
	}))

	status, body := getBody(t, ts.URL+"/api/preview?hash="+previewTestHash)
	if status != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200，响应 %s", status, body)
	}
	var out struct {
		InfoHash    string `json:"info_hash"`
		Type        string `json:"type"`
		FileType    string `json:"file_type"`
		Name        string `json:"name"`
		Size        int64  `json:"size"`
		Count       int    `json:"count"`
		Source      string `json:"source"`
		Screenshots []struct {
			Time int64  `json:"time"`
			URL  string `json:"url"`
		} `json:"screenshots"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("解析响应失败: %v (%s)", err, body)
	}
	if out.InfoHash != previewTestHash {
		t.Errorf("info_hash = %q，期望 %q", out.InfoHash, previewTestHash)
	}
	if out.Type != "FOLDER" || out.FileType != "folder" || out.Name != "ssis-001" || out.Size != 6626003677 || out.Count != 4 {
		t.Errorf("资源信息不符合预期: %+v", out)
	}
	if out.Source != "whatslink" {
		t.Errorf("source = %q，期望 whatslink", out.Source)
	}
	if len(out.Screenshots) != 2 {
		t.Fatalf("截图数量 = %d，期望 2（外部主机的截图应被丢弃）", len(out.Screenshots))
	}
	if want := "/api/preview/image?id=" + previewShotID; out.Screenshots[0].URL != want {
		t.Errorf("第一张截图 url = %q，期望 %q", out.Screenshots[0].URL, want)
	}
	if out.Screenshots[1].Time != 125 || out.Screenshots[1].URL != "/api/preview/image?id=819b4c291ba41858ffeb413f18110dcc" {
		t.Errorf("第二张截图 = %+v", out.Screenshots[1])
	}

	status, _ = getBody(t, ts.URL+"/api/preview?hash="+previewTestHash)
	if status != http.StatusOK {
		t.Errorf("第二次请求状态码 = %d，期望 200", status)
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Errorf("上游调用次数 = %d，期望 1（第二次应命中缓存）", n)
	}
}

// TestPreviewAPICachesUnknown 校验未知资源返回 404 并记住失败，
// 短时间内重复请求不再打上游；refresh=1 可以绕过负缓存重试。
func TestPreviewAPICachesUnknown(t *testing.T) {
	var calls int32
	_, ts := newPreviewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"error":"","type":"UNKNOWN","file_type":"","name":"`+previewTestHash+`","size":0,"count":1,"screenshots":null}`)
	}))

	for i := 0; i < 2; i++ {
		status, body := getBody(t, ts.URL+"/api/preview?hash="+previewTestHash)
		if status != http.StatusNotFound {
			t.Fatalf("第 %d 次状态码 = %d，期望 404，响应 %s", i+1, status, body)
		}
		var out map[string]string
		if err := json.Unmarshal(body, &out); err != nil || out["error"] == "" {
			t.Errorf("第 %d 次响应缺少 error 说明: %s", i+1, body)
		}
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Errorf("上游调用次数 = %d，期望 1（未知资源应记入负缓存）", n)
	}

	status, _ := getBody(t, ts.URL+"/api/preview?hash="+previewTestHash+"&refresh=1")
	if status != http.StatusNotFound {
		t.Errorf("refresh 请求状态码 = %d，期望 404", status)
	}
	if n := atomic.LoadInt32(&calls); n != 2 {
		t.Errorf("refresh 后上游调用次数 = %d，期望 2", n)
	}
}

// TestPreviewAPIRefreshBypassesCache 校验 refresh=1 会忽略已有缓存重新查询。
func TestPreviewAPIRefreshBypassesCache(t *testing.T) {
	var calls int32
	_, ts := newPreviewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		name := "第一次"
		if n > 1 {
			name = "第二次"
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"error":"","type":"FILE","file_type":"video","name":"`+name+`","size":10,"count":1,"screenshots":[]}`)
	}))

	decodeName := func(body []byte) string {
		var out struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("解析响应失败: %v (%s)", err, body)
		}
		return out.Name
	}

	_, body := getBody(t, ts.URL+"/api/preview?hash="+previewTestHash)
	if got := decodeName(body); got != "第一次" {
		t.Fatalf("首次请求 name = %q，期望 第一次", got)
	}
	_, body = getBody(t, ts.URL+"/api/preview?hash="+previewTestHash)
	if got := decodeName(body); got != "第一次" {
		t.Errorf("命中缓存 name = %q，期望 第一次", got)
	}
	_, body = getBody(t, ts.URL+"/api/preview?hash="+previewTestHash+"&refresh=1")
	if got := decodeName(body); got != "第二次" {
		t.Errorf("refresh 后 name = %q，期望 第二次", got)
	}
	if n := atomic.LoadInt32(&calls); n != 2 {
		t.Errorf("上游调用次数 = %d，期望 2", n)
	}
}

// TestPreviewImageAPIProxiesAndCaches 校验预览图经服务端转发：
// 只接受合法 ID、图片成功时带图片类型返回并缓存、非图片内容被拒绝。
func TestPreviewImageAPIProxiesAndCaches(t *testing.T) {
	jpeg := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00}
	const id = previewShotID
	const badBodyID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var calls int32
	_, ts := newPreviewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/image/" + id:
			atomic.AddInt32(&calls, 1)
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(jpeg)
		case "/image/" + badBodyID:
			io.WriteString(w, "<html>not an image</html>")
		default:
			t.Errorf("未预期的上游路径: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	resp, err := http.Get(ts.URL + "/api/preview/image?id=" + id)
	if err != nil {
		t.Fatalf("请求图片接口失败: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("图片状态码 = %d，期望 200，响应 %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "image/jpeg" {
		t.Errorf("Content-Type = %q，期望 image/jpeg", ct)
	}
	if !bytes.Equal(body, jpeg) {
		t.Errorf("图片内容不一致: %x", body)
	}
	if resp.Header.Get("Cache-Control") == "" {
		t.Error("图片响应应带 Cache-Control，便于浏览器缓存")
	}

	// 第二次请求命中服务端缓存
	resp, err = http.Get(ts.URL + "/api/preview/image?id=" + id)
	if err != nil {
		t.Fatalf("第二次请求图片接口失败: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("第二次图片状态码 = %d，期望 200", resp.StatusCode)
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Errorf("上游取图次数 = %d，期望 1", n)
	}

	// 上游返回的不是图片：拒绝并返回 502
	status, _ := getBody(t, ts.URL+"/api/preview/image?id="+badBodyID)
	if status != http.StatusBadGateway {
		t.Errorf("非图片内容状态码 = %d，期望 502", status)
	}

	// 非法 ID 一律 400，且不会打到上游
	for _, bad := range []string{"", "abc", "../../etc/passwd", strings.Repeat("g", 32), id + "?x=1"} {
		u := ts.URL + "/api/preview/image?id=" + url.QueryEscape(bad)
		status, _ := getBody(t, u)
		if status != http.StatusBadRequest {
			t.Errorf("非法 ID %q 状态码 = %d，期望 400", bad, status)
		}
	}
}

// TestPreviewAPIDecodesGzip 校验上游按 Accept-Encoding: gzip 返回压缩 JSON 时能正常解析：
// 共享客户端手动设了 Accept-Encoding，Go 的 Transport 不会自动解压。
func TestPreviewAPIDecodesGzip(t *testing.T) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = io.WriteString(zw, `{"error":"","type":"FILE","file_type":"video","name":"压缩传输","size":10,"count":1,"screenshots":[]}`)
	if err := zw.Close(); err != nil {
		t.Fatalf("构造 gzip 响应失败: %v", err)
	}
	_, ts := newPreviewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(buf.Bytes())
	}))

	status, body := getBody(t, ts.URL+"/api/preview?hash="+previewTestHash)
	if status != http.StatusOK {
		t.Fatalf("gzip 响应状态码 = %d，期望 200，响应 %s", status, body)
	}
	var out struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("解析响应失败: %v (%s)", err, body)
	}
	if out.Name != "压缩传输" {
		t.Errorf("name = %q，期望 压缩传输", out.Name)
	}
}

// TestPreviewImageAPIDecodesGzip 校验预览图响应被 gzip 压缩时能还原成原始图片字节。
func TestPreviewImageAPIDecodesGzip(t *testing.T) {
	jpeg := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write(jpeg)
	if err := zw.Close(); err != nil {
		t.Fatalf("构造 gzip 响应失败: %v", err)
	}
	_, ts := newPreviewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(buf.Bytes())
	}))

	resp, err := http.Get(ts.URL + "/api/preview/image?id=" + previewShotID)
	if err != nil {
		t.Fatalf("请求图片接口失败: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("gzip 图片状态码 = %d，期望 200，响应 %s", resp.StatusCode, body)
	}
	if !bytes.Equal(body, jpeg) {
		t.Errorf("解压后的图片内容不一致: %x", body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "image/jpeg" {
		t.Errorf("Content-Type = %q，期望 image/jpeg", ct)
	}
}

// TestCacheClearAPIIncludesPreview 校验清空全部缓存时预览信息、负缓存与预览图缓存一起被清掉。
func TestCacheClearAPIIncludesPreview(t *testing.T) {
	srv, ts := newPreviewTestServer(t, http.NotFoundHandler())
	srv.previews.put(previewTestHash, &whatslink.Link{Type: "FOLDER", Name: "x"})
	srv.previews.markMiss("bb")
	srv.previewImages.put(previewShotID, &previewImageEntry{data: []byte("x"), contentType: "image/jpeg", created: time.Now()})

	body := doJSONPost(t, ts.URL+"/api/cache/clear", `{"scope":"all"}`)
	var out struct {
		Cleared map[string]int `json:"cleared"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("解析清空响应失败: %v (%s)", err, body)
	}
	if out.Cleared["preview"] != 1 || out.Cleared["preview_misses"] != 1 || out.Cleared["preview_images"] != 1 {
		t.Errorf("清空条数 = %v，期望 preview=1 preview_misses=1 preview_images=1", out.Cleared)
	}
	if _, ok := srv.previews.get(previewTestHash); ok {
		t.Error("清空后预览缓存不应命中")
	}
	if _, ok := srv.previewImages.get(previewShotID); ok {
		t.Error("清空后预览图缓存不应命中")
	}
}
