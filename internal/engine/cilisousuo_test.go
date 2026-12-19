package engine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/pigzhu/magnet-search/internal/magnet"
	"github.com/pigzhu/magnet-search/internal/model"
)

// TestCiliSousuoParseList 用真实抓取的搜索页样本校验列表解析。
func TestCiliSousuoParseList(t *testing.T) {
	entries, err := NewCiliSousuo(nil).parseList(loadFixture(t, "cilisousuo_results.html"), "https://cilisousuo.co")
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(entries) != 30 {
		t.Fatalf("期望 30 条结果，实际 %d 条", len(entries))
	}
	first := entries[0]
	if first.Title != "ubuntu-18.04-desktop-amd64.iso" {
		t.Errorf("首条标题 = %q", first.Title)
	}
	if first.SizeBytes != magnet.ParseSize("1.79GB") {
		t.Errorf("首条大小 = %d，期望 %d", first.SizeBytes, magnet.ParseSize("1.79GB"))
	}
	if first.DetailURL != "https://cilisousuo.co/magnet/cFVm" {
		t.Errorf("首条详情页 = %q", first.DetailURL)
	}
	last := entries[29]
	if last.Title != "The Complete Networking Fundamentals Course. Your CCNA start" {
		t.Errorf("末条标题 = %q", last.Title)
	}
	if last.SizeBytes != magnet.ParseSize("71.9GB") {
		t.Errorf("末条大小 = %d，期望 %d", last.SizeBytes, magnet.ParseSize("71.9GB"))
	}
	if last.DetailURL != "https://cilisousuo.co/magnet/kmHv" {
		t.Errorf("末条详情页 = %q", last.DetailURL)
	}
}

// TestCiliSousuoParseDetail 校验详情页磁力解析：双重 HTML 转义要还原成合法磁力，tracker 完整保留。
func TestCiliSousuoParseDetail(t *testing.T) {
	uri, hash, ok := NewCiliSousuo(nil).parseDetail(loadFixture(t, "cilisousuo_detail.html"))
	if !ok {
		t.Fatal("详情页应解析成功")
	}
	if hash != "4632c36f3156494d536b9aee44be162e0e6dbc57" {
		t.Errorf("info hash = %q", hash)
	}
	if !strings.HasPrefix(uri, "magnet:?xt=urn:btih:"+hash) {
		t.Errorf("磁力链接 = %q", uri)
	}
	if strings.Contains(uri, "&amp;") {
		t.Errorf("磁力链接里还留着 HTML 实体: %q", uri)
	}
	trackers := magnet.Trackers(uri)
	if len(trackers) != 9 {
		t.Errorf("tracker 数量 = %d，期望 9", len(trackers))
	}
	if !strings.Contains(uri, "&dn=SIRO-2353&") {
		t.Errorf("磁力链接应保留 dn 参数: %q", uri)
	}
}

// TestCiliSousuoParseDetailInvalid 校验没有磁力输入框的页面判为解析失败。
func TestCiliSousuoParseDetailInvalid(t *testing.T) {
	if _, _, ok := NewCiliSousuo(nil).parseDetail([]byte(`<html><body>no magnet here</body></html>`)); ok {
		t.Error("没有磁力输入框时不应判定成功")
	}
}

// TestCiliSousuoSearchURL 校验检索地址拼接。
func TestCiliSousuoSearchURL(t *testing.T) {
	a := NewCiliSousuo(nil)
	if got, want := a.searchURL("https://cilisousuo.co", Options{Query: "ubuntu 24.04"}), "https://cilisousuo.co/search?q=ubuntu+24.04"; got != want {
		t.Errorf("查询地址 = %q，期望 %q", got, want)
	}
}

// TestCiliSousuoBases 校验主域名与备用域名的顺序与去重。
func TestCiliSousuoBases(t *testing.T) {
	got := NewCiliSousuo(nil).bases()
	want := []string{"https://cilisousuo.co", "https://cilisousuo.net", "https://cilisousuo.cc"}
	if len(got) != len(want) {
		t.Fatalf("备用域名 = %v，期望 %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("第 %d 个地址 = %q，期望 %q", i, got[i], want[i])
		}
	}

	custom := NewCiliSousuo(nil)
	custom.BaseURL = "https://cilisousuo.cc"
	got = custom.bases()
	if len(got) != 2 || got[0] != "https://cilisousuo.cc" || got[1] != "https://cilisousuo.net" {
		t.Errorf("自定义主地址时 = %v，期望 [.cc .net]", got)
	}
	seen := map[string]bool{}
	for _, base := range got {
		if seen[base] {
			t.Errorf("备选地址重复: %v", got)
		}
		seen[base] = true
	}
}

// ciliTestClient 是可控的假客户端：搜索页返回列表样本，详情页返回详情样本。
type ciliTestClient struct {
	mu          sync.Mutex
	listBody    []byte
	detailBody  []byte
	detailErr   error
	calls       []string
	detailCalls int
}

// Get 按路径返回列表或详情样本。
func (c *ciliTestClient) Get(_ context.Context, rawURL string) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, rawURL)
	switch {
	case strings.Contains(rawURL, "/search?"):
		if c.listBody == nil {
			return nil, errors.New("模拟列表请求失败")
		}
		return c.listBody, nil
	case strings.Contains(rawURL, "/magnet/"):
		c.detailCalls++
		if c.detailErr != nil {
			return nil, c.detailErr
		}
		if c.detailBody == nil {
			return nil, errors.New("模拟详情请求失败")
		}
		return c.detailBody, nil
	default:
		return nil, errors.New("未预期的地址: " + rawURL)
	}
}

// GetString 返回样本的字符串形式。
func (c *ciliTestClient) GetString(ctx context.Context, rawURL string) (string, error) {
	body, err := c.Get(ctx, rawURL)
	return string(body), err
}

// TestCiliSousuoSearchWithDetails 校验按 Limit 只取前几条详情页，并正确拼装结果字段。
func TestCiliSousuoSearchWithDetails(t *testing.T) {
	c := &ciliTestClient{
		listBody:   loadFixture(t, "cilisousuo_results.html"),
		detailBody: loadFixture(t, "cilisousuo_detail.html"),
	}
	a := NewCiliSousuo(c)
	results, err := a.Search(context.Background(), Options{Query: "ubuntu 24.04", Limit: 3})
	if err != nil {
		t.Fatalf("检索失败: %v", err)
	}
	if len(results) != 3 {
		t.Fatalf("期望 3 条结果，实际 %d 条", len(results))
	}
	if c.detailCalls != 3 {
		t.Errorf("详情页请求次数 = %d，期望 3（不应多于 Limit）", c.detailCalls)
	}
	if len(c.calls) != 4 {
		t.Errorf("总请求次数 = %d，期望 4（1 列表 + 3 详情）", len(c.calls))
	}
	if !strings.HasPrefix(c.calls[0], "https://cilisousuo.co/search?q=ubuntu+24.04") {
		t.Errorf("首个请求应是列表页: %q", c.calls[0])
	}
	first := results[0]
	if first.Title != "ubuntu-18.04-desktop-amd64.iso" {
		t.Errorf("首条标题 = %q", first.Title)
	}
	if first.InfoHash != "4632c36f3156494d536b9aee44be162e0e6dbc57" {
		t.Errorf("首条 info hash = %q", first.InfoHash)
	}
	if !strings.HasPrefix(first.MagnetURI, "magnet:?xt=urn:btih:"+first.InfoHash) {
		t.Errorf("首条磁力 = %q", first.MagnetURI)
	}
	if first.URL != "https://cilisousuo.co/magnet/cFVm" {
		t.Errorf("首条详情页 = %q", first.URL)
	}
	if first.SizeBytes != magnet.ParseSize("1.79GB") {
		t.Errorf("首条大小 = %d", first.SizeBytes)
	}
	if first.Source != "cilisousuo" {
		t.Errorf("首条来源 = %q", first.Source)
	}
	if first.Rank != 0 || results[2].Rank != 2 {
		t.Errorf("Rank 应连续递增: %d ... %d", first.Rank, results[2].Rank)
	}
	if first.Seeders != model.Unknown || first.Leechers != model.Unknown {
		t.Errorf("列表页没有人数信息，应保持 Unknown，实际 %d/%d", first.Seeders, first.Leechers)
	}
	if results[1].URL != "https://cilisousuo.co/magnet/dOso" {
		t.Errorf("第二条详情页 = %q", results[1].URL)
	}
}

// TestCiliSousuoSkipsVariant 校验拆词变体不触发检索：每次检索要取 30 个详情页，代价太高。
func TestCiliSousuoSkipsVariant(t *testing.T) {
	c := &ciliTestClient{}
	results, err := NewCiliSousuo(c).Search(context.Background(), Options{Query: "ubuntu", Variant: true, Limit: 5})
	if err != nil {
		t.Fatalf("拆词变体不应报错: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("拆词变体应返回空结果，实际 %d 条", len(results))
	}
	if len(c.calls) != 0 {
		t.Errorf("拆词变体不应发请求，实际 %d 次", len(c.calls))
	}
}

// TestCiliSousuoAllDetailFailures 校验列表有结果但详情全失败时返回错误，而不是把失败当成空结果。
func TestCiliSousuoAllDetailFailures(t *testing.T) {
	c := &ciliTestClient{
		listBody:  loadFixture(t, "cilisousuo_results.html"),
		detailErr: errors.New("模拟详情失败"),
	}
	_, err := NewCiliSousuo(c).Search(context.Background(), Options{Query: "ubuntu", Limit: 2})
	if err == nil {
		t.Fatal("详情全部失败时应返回错误")
	}
	// 第一个域名失败后应尝试备用域名，每个域名各取 2 个详情页
	if c.detailCalls != 6 {
		t.Errorf("详情请求次数 = %d，期望 6（3 个域名各 2 次）", c.detailCalls)
	}
}

// TestCiliSousuoEmptyList 校验没有结果时直接返回空列表，不请求详情页。
func TestCiliSousuoEmptyList(t *testing.T) {
	c := &ciliTestClient{listBody: []byte(`<html><body><div class="main"><ul class="list"></ul></div></body></html>`)}
	results, err := NewCiliSousuo(c).Search(context.Background(), Options{Query: "zzz", Limit: 10})
	if err != nil {
		t.Fatalf("空结果不应报错: %v", err)
	}
	if len(results) != 0 || c.detailCalls != 0 {
		t.Errorf("空结果应返回 0 条且不请求详情页，实际 %d 条 / %d 次", len(results), c.detailCalls)
	}
}

// TestCiliSousuoFallsBackToMirror 校验主域名列表请求失败时换备用域名。
func TestCiliSousuoFallsBackToMirror(t *testing.T) {
	c := &ciliTestClient{detailBody: loadFixture(t, "cilisousuo_detail.html")}
	// 主域名返回错误，备用域名返回样本列表
	fb := &ciliFallbackClient{c: c, body: loadFixture(t, "cilisousuo_results.html"), failPrefix: "https://cilisousuo.co/"}
	a := NewCiliSousuo(fb)
	results, err := a.Search(context.Background(), Options{Query: "ubuntu", Limit: 1})
	if err != nil {
		t.Fatalf("主域名失败时应用备用域名: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("期望 1 条结果，实际 %d 条", len(results))
	}
	if results[0].URL != "https://cilisousuo.net/magnet/cFVm" {
		t.Errorf("结果详情页应指向返回列表的备用域名，实际 %q", results[0].URL)
	}
}

// ciliFallbackClient 对指定前缀的地址报错，其余交给底层客户端；用于模拟主域名不可达。
type ciliFallbackClient struct {
	c          *ciliTestClient
	body       []byte
	failPrefix string
	mu         sync.Mutex
	calls      []string
}

// Get 前缀命中时返回错误，列表地址返回样本，详情走底层客户端。
func (f *ciliFallbackClient) Get(ctx context.Context, rawURL string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, rawURL)
	f.mu.Unlock()
	if strings.HasPrefix(rawURL, f.failPrefix) {
		return nil, errors.New("模拟主域名不可达")
	}
	if strings.Contains(rawURL, "/search?") {
		return f.body, nil
	}
	return f.c.Get(ctx, rawURL)
}

// GetString 返回字符串形式。
func (f *ciliFallbackClient) GetString(ctx context.Context, rawURL string) (string, error) {
	body, err := f.Get(ctx, rawURL)
	return string(body), err
}

// TestCiliSousuoRegister 校验注册信息。
func TestCiliSousuoRegister(t *testing.T) {
	reg := NewRegistry()
	RegisterCiliSousuo(reg)
	specs, err := reg.Select([]string{"cilisousuo"})
	if err != nil || len(specs) != 1 {
		t.Fatalf("注册表里找不到 cilisousuo: %v", err)
	}
	spec := specs[0]
	if spec.Region != RegionOverseas {
		t.Errorf("区域 = %q，期望 overseas", spec.Region)
	}
	if spec.Description != "磁力搜索 cilisousuo 中文磁力站（详情页取磁力）" {
		t.Errorf("描述 = %q", spec.Description)
	}
	if spec.ProbeQuery != "ubuntu 24.04" {
		t.Errorf("自检词 = %q，期望用结果少的查询减少自检时的详情请求", spec.ProbeQuery)
	}
	if e := spec.New(nil); e.Name() != "cilisousuo" {
		t.Errorf("引擎名 = %q，期望 cilisousuo", e.Name())
	}
}
