package engine

import (
	"context"
	"errors"
	"net/url"
	"sync"
	"testing"

	"github.com/pigzhu/magnet-search/internal/magnet"
)

// TestFilemoodParse 用真实抓取的搜索页样本校验解析结果。
func TestFilemoodParse(t *testing.T) {
	results, err := NewFilemood(nil).parse(loadFixture(t, "filemood_results.html"))
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(results) != 20 {
		t.Fatalf("期望 20 条结果，实际 %d 条", len(results))
	}
	cases := []struct {
		idx      int
		title    string
		hash     string
		url      string
		size     int64
		seeders  int
		leechers int
	}{
		{
			idx:      0,
			title:    "ubuntu-26.04.1-desktop-amd64.iso",
			hash:     "5b1e0d988fc7a0c9e99bd852071681a59974b39f",
			url:      "https://filemood.com/ubuntu-26.04.1-desktop-amd64.iso-5b1e0d988fc7a0c9e99bd852071681a59974b39f.html",
			size:     magnet.ParseSize("6.5 GB"),
			seeders:  2033,
			leechers: 79,
		},
		{
			idx:      4,
			title:    "ubuntu-24.04.4-desktop-amd64.iso",
			hash:     "01c137287d6f0ed05a56742dae794f632c79ff3d",
			url:      "https://filemood.com/ubuntu-24.04.4-desktop-amd64.iso-01c137287d6f0ed05a56742dae794f632c79ff3d.html",
			size:     magnet.ParseSize("6.7 GB"),
			seeders:  1069,
			leechers: 79,
		},
	}
	for _, tc := range cases {
		got := results[tc.idx]
		if got.Title != tc.title {
			t.Errorf("第 %d 条标题 = %q，期望 %q", tc.idx, got.Title, tc.title)
		}
		if got.InfoHash != tc.hash {
			t.Errorf("第 %d 条 info hash = %q，期望 %q", tc.idx, got.InfoHash, tc.hash)
		}
		if got.URL != tc.url {
			t.Errorf("第 %d 条详情页 = %q，期望 %q", tc.idx, got.URL, tc.url)
		}
		if got.SizeBytes != tc.size {
			t.Errorf("第 %d 条大小 = %d，期望 %d", tc.idx, got.SizeBytes, tc.size)
		}
		if got.Seeders != tc.seeders || got.Leechers != tc.leechers {
			t.Errorf("第 %d 条做种/下载 = %d/%d，期望 %d/%d", tc.idx, got.Seeders, got.Leechers, tc.seeders, tc.leechers)
		}
		if got.MagnetURI != magnet.Build(tc.hash, tc.title, nil) {
			t.Errorf("第 %d 条磁力 = %q，期望按 info hash 构造的链接", tc.idx, got.MagnetURI)
		}
		if got.Source != "filemood" {
			t.Errorf("第 %d 条来源 = %q，期望 filemood", tc.idx, got.Source)
		}
		if got.Rank != tc.idx {
			t.Errorf("第 %d 条排序位次 = %d，期望 %d", tc.idx, got.Rank, tc.idx)
		}
		if got.ListedAt.IsZero() {
			t.Errorf("第 %d 条 ListedAt 不能为零值", tc.idx)
		}
	}
}

// TestFilemoodParseEmpty 校验查无结果页返回空列表而不是错误。
func TestFilemoodParseEmpty(t *testing.T) {
	results, err := NewFilemood(nil).parse(loadFixture(t, "filemood_empty.html"))
	if err != nil {
		t.Fatalf("空结果页不应报错: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("期望 0 条结果，实际 %d 条", len(results))
	}
}

// TestFilemoodParseChallenge 校验风控拦截页（没有结果表也没有空结果提示）返回可识别的错误，而不是静默当成 0 条。
func TestFilemoodParseChallenge(t *testing.T) {
	body := []byte(`<html><head><title>One moment...</title></head><body><h1>One moment...</h1><p>Too many concurrent requests.</p></body></html>`)
	if _, err := NewFilemood(nil).parse(body); !errors.Is(err, errFilemoodChallenge) {
		t.Errorf("风控页应返回 errFilemoodChallenge，实际 %v", err)
	}
}

// filemoodSeqClient 按调用次数依次返回预设响应，用于测试风控重试。
type filemoodSeqClient struct {
	mu     sync.Mutex
	bodies [][]byte
	calls  int
}

// Get 返回下一条预设响应；最后一条会被重复使用。
func (c *filemoodSeqClient) Get(_ context.Context, _ string) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if len(c.bodies) == 0 {
		return nil, errors.New("没有更多预设响应")
	}
	body := c.bodies[0]
	if len(c.bodies) > 1 {
		c.bodies = c.bodies[1:]
	}
	return body, nil
}

// GetString 返回预设响应的字符串形式。
func (c *filemoodSeqClient) GetString(ctx context.Context, rawURL string) (string, error) {
	body, err := c.Get(ctx, rawURL)
	return string(body), err
}

// TestFilemoodSearchRetriesChallenge 校验首页遇到风控拦截页时会等待后重试一次。
func TestFilemoodSearchRetriesChallenge(t *testing.T) {
	old := filemoodChallengeDelay
	filemoodChallengeDelay = 0
	t.Cleanup(func() { filemoodChallengeDelay = old })

	challenge := []byte(`<html><head><title>One moment...</title></head><body>Too many concurrent requests.</body></html>`)
	c := &filemoodSeqClient{bodies: [][]byte{challenge, loadFixture(t, "filemood_results.html")}}
	results, err := NewFilemood(c).Search(context.Background(), Options{Query: "ubuntu", Limit: 5})
	if err != nil {
		t.Fatalf("风控页后应重试成功: %v", err)
	}
	if len(results) != 5 {
		t.Errorf("期望 5 条结果，实际 %d 条", len(results))
	}
	if c.calls != 2 {
		t.Errorf("请求次数 = %d，期望 2（一次被拦截，一次重试成功）", c.calls)
	}
}

// TestFilemoodSearchURL 校验查询串与翻页偏移参数。
func TestFilemoodSearchURL(t *testing.T) {
	a := NewFilemood(nil)
	cases := []struct {
		name  string
		query string
		page  int
		want  string
	}{
		{
			name:  "首页",
			query: "ubuntu 24.04",
			page:  0,
			want:  "https://filemood.com/result?q=ubuntu+24.04",
		},
		{
			name:  "第二页",
			query: "ubuntu 24.04",
			page:  1,
			want:  "https://filemood.com/result?f=20&q=ubuntu+24.04",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := a.searchURL(Options{Query: tc.query}, tc.page)
			if got != tc.want {
				t.Errorf("查询地址 = %q，期望 %q", got, tc.want)
			}
			if _, err := url.Parse(got); err != nil {
				t.Errorf("查询地址不是合法 URL: %v", err)
			}
		})
	}
}

// TestFilemoodPageCount 校验按每页条数计算翻页数并封顶。
func TestFilemoodPageCount(t *testing.T) {
	cases := []struct {
		limit int
		want  int
	}{
		{0, filemoodMaxPages},
		{5, 1},
		{20, 1},
		{21, 2},
		{50, 3},
		{200, filemoodMaxPages},
	}
	for _, tc := range cases {
		if got := filemoodPageCount(tc.limit); got != tc.want {
			t.Errorf("filemoodPageCount(%d) = %d，期望 %d", tc.limit, got, tc.want)
		}
	}
}

// filemoodTestClient 按 URL 返回预设页面，并记录请求过的地址。
type filemoodTestClient struct {
	pages map[string][]byte
	calls []string
}

// Get 返回预设响应；未预设的地址返回错误。
func (c *filemoodTestClient) Get(_ context.Context, rawURL string) ([]byte, error) {
	c.calls = append(c.calls, rawURL)
	if body, ok := c.pages[rawURL]; ok {
		return body, nil
	}
	return nil, errors.New("模拟请求失败")
}

// GetString 返回预设响应的字符串形式。
func (c *filemoodTestClient) GetString(ctx context.Context, rawURL string) (string, error) {
	body, err := c.Get(ctx, rawURL)
	return string(body), err
}

// TestFilemoodSearchPagination 校验按 Limit 翻页、跨页递增 Rank，以及后续页失败时保留已取结果。
func TestFilemoodSearchPagination(t *testing.T) {
	a := NewFilemood(nil)
	fixture := loadFixture(t, "filemood_results.html")
	c := &filemoodTestClient{pages: map[string][]byte{
		a.searchURL(Options{Query: "ubuntu"}, 0): fixture,
		a.searchURL(Options{Query: "ubuntu"}, 1): fixture,
	}}

	results, err := NewFilemood(c).Search(context.Background(), Options{Query: "ubuntu", Limit: 25})
	if err != nil {
		t.Fatalf("检索失败: %v", err)
	}
	if len(results) != 25 {
		t.Fatalf("期望 25 条结果，实际 %d 条", len(results))
	}
	if results[20].Rank != 20 {
		t.Errorf("第二页首条 Rank = %d，期望 20", results[20].Rank)
	}
	if len(c.calls) != 2 {
		t.Errorf("请求次数 = %d，期望 2（翻两页）", len(c.calls))
	}

	// 第二页失败时保留第一页结果，不拖垮整次检索
	c2 := &filemoodTestClient{pages: map[string][]byte{
		a.searchURL(Options{Query: "ubuntu"}, 0): fixture,
	}}
	results, err = NewFilemood(c2).Search(context.Background(), Options{Query: "ubuntu", Limit: 50})
	if err != nil {
		t.Fatalf("第二页失败不应让整次检索报错: %v", err)
	}
	if len(results) != 20 {
		t.Errorf("应保留第一页 20 条结果，实际 %d 条", len(results))
	}

	// 第一页失败才报错
	c3 := &filemoodTestClient{pages: map[string][]byte{}}
	if _, err := NewFilemood(c3).Search(context.Background(), Options{Query: "ubuntu", Limit: 20}); err == nil {
		t.Error("第一页失败应返回错误")
	}
}

// TestFilemoodRegister 校验注册信息。
func TestFilemoodRegister(t *testing.T) {
	reg := NewRegistry()
	RegisterFilemood(reg)
	specs, err := reg.Select([]string{"filemood"})
	if err != nil || len(specs) != 1 {
		t.Fatalf("注册表里找不到 filemood: %v", err)
	}
	spec := specs[0]
	if spec.Region != RegionOverseas {
		t.Errorf("区域 = %q，期望 overseas", spec.Region)
	}
	if spec.Description != "FileMood 磁力搜索（结果直接带 info hash 与做种/下载数）" {
		t.Errorf("描述 = %q", spec.Description)
	}
	if e := spec.New(nil); e.Name() != "filemood" {
		t.Errorf("引擎名 = %q，期望 filemood", e.Name())
	}
}
