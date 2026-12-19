package engine

import (
	"context"
	"fmt"
	stdhtml "html"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html"

	"github.com/pigzhu/magnet-search/internal/magnet"
	"github.com/pigzhu/magnet-search/internal/model"
)

// CiliSousuo 适配 cilisousuo.co（磁力搜索）的中文磁力站。
//
// 搜索页只给标题、大小与详情页链接，真正的磁力链接在 /magnet/<短 ID> 详情页里，
// 所以每次检索要在列表之后并发抓取前几条详情页才能拿到 info hash。
// 详情页数量按条数上限封顶，拆词变体不查，避免一次检索打出几十个请求。
type CiliSousuo struct {
	Client  ClientProvider
	BaseURL string
}

// NewCiliSousuo 构造 cilisousuo 适配器。
func NewCiliSousuo(c ClientProvider) *CiliSousuo {
	return &CiliSousuo{Client: c, BaseURL: "https://cilisousuo.co"}
}

// Name 返回引擎标识。
func (a *CiliSousuo) Name() string { return "cilisousuo" }

// Description 返回引擎描述。
func (a *CiliSousuo) Description() string {
	return "磁力搜索 cilisousuo 中文磁力站（详情页取磁力）"
}

// RegisterCiliSousuo 把 cilisousuo 注册到引擎表。
func RegisterCiliSousuo(reg *Registry) {
	reg.Add(Spec{
		Name:        "cilisousuo",
		Description: "磁力搜索 cilisousuo 中文磁力站（详情页取磁力）",
		Region:      RegionOverseas,
		ProbeQuery:  "ubuntu 24.04",
		New:         func(c ClientProvider) Engine { return NewCiliSousuo(c) },
	})
}

const (
	// ciliSousuoMaxDetails 是每次检索最多抓多少条详情页
	ciliSousuoMaxDetails = 30
	// ciliSousuoDetailWorkers 是详情页并发抓取数。
	// 取 8 与共享客户端的每 host 空闲连接上限一致，连接可以复用，不会反复重连。
	ciliSousuoDetailWorkers = 8
)

// ciliSousuoMirrors 是主域名不可用时的备用域名（站点首页列出的备用域名）。
var ciliSousuoMirrors = []string{"https://cilisousuo.net", "https://cilisousuo.cc"}

// bases 返回依次尝试的站点地址，主地址在前、备用域名在后。
func (a *CiliSousuo) bases() []string {
	primary := strings.TrimRight(strings.TrimSpace(a.BaseURL), "/")
	if primary == "" {
		primary = "https://cilisousuo.co"
	}
	out := []string{primary}
	for _, m := range ciliSousuoMirrors {
		if m != primary {
			out = append(out, m)
		}
	}
	return out
}

// ciliSousuoEntry 是搜索列表里的一条记录，磁力要到详情页再取。
type ciliSousuoEntry struct {
	Title     string
	SizeBytes int64
	DetailURL string
}

// Search 执行搜索：先取列表，再并发抓详情页拿磁力。
func (a *CiliSousuo) Search(ctx context.Context, opts Options) ([]model.Result, error) {
	// 拆词变体不查：站点自己有索引，碎片词只会带回无关结果，
	// 还要为每个变体多打几十个详情页请求。
	if opts.Variant {
		return nil, nil
	}
	var lastErr error
	for _, base := range a.bases() {
		results, err := a.searchBase(ctx, base, opts)
		if err != nil {
			lastErr = fmt.Errorf("%s: %w", base, err)
			if ctx.Err() != nil {
				break
			}
			continue
		}
		return results, nil
	}
	return nil, fmt.Errorf("cilisousuo 请求失败: %w", lastErr)
}

// searchBase 在指定域名上完成一次检索。
func (a *CiliSousuo) searchBase(ctx context.Context, base string, opts Options) ([]model.Result, error) {
	body, err := fetchWithRetry(ctx, a.Client, a.searchURL(base, opts))
	if err != nil {
		return nil, fmt.Errorf("列表页请求失败: %w", err)
	}
	entries, err := a.parseList(body, base)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, nil
	}
	limit := opts.Limit
	if limit <= 0 || limit > ciliSousuoMaxDetails {
		limit = ciliSousuoMaxDetails
	}
	if len(entries) > limit {
		entries = entries[:limit]
	}

	// 每条详情页都要单独请求一次，放宽同 host 间隔，让并发真正跑起来
	if setter, ok := a.Client.(interface{ SetMinGap(time.Duration) }); ok {
		setter.SetMinGap(20 * time.Millisecond)
	}
	now := time.Now()
	outcomes := make([]model.Result, len(entries))
	okFlags := make([]bool, len(entries))
	sem := make(chan struct{}, ciliSousuoDetailWorkers)
	var wg sync.WaitGroup
	for i := range entries {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			detail, err := fetchWithRetry(ctx, a.Client, entries[i].DetailURL)
			if err != nil {
				return
			}
			uri, hash, ok := a.parseDetail(detail)
			if !ok {
				return
			}
			outcomes[i] = model.Result{
				Title:     entries[i].Title,
				InfoHash:  hash,
				MagnetURI: uri,
				SizeBytes: entries[i].SizeBytes,
				Seeders:   model.Unknown,
				Leechers:  model.Unknown,
				ListedAt:  now,
				Source:    a.Name(),
				URL:       entries[i].DetailURL,
			}
			okFlags[i] = true
		}(i)
	}
	wg.Wait()

	results := make([]model.Result, 0, len(entries))
	for i := range outcomes {
		if !okFlags[i] {
			continue
		}
		res := outcomes[i]
		res.Rank = len(results)
		results = append(results, res)
	}
	if len(results) == 0 {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("详情页没有解析到磁力")
	}
	return results, nil
}

// searchURL 拼装列表查询地址。
func (a *CiliSousuo) searchURL(base string, opts Options) string {
	return strings.TrimRight(base, "/") + "/search?q=" + url.QueryEscape(opts.Query)
}

// parseList 解析搜索结果列表。
func (a *CiliSousuo) parseList(body []byte, base string) ([]ciliSousuoEntry, error) {
	raw, err := decodeBody(body)
	if err != nil {
		return nil, err
	}
	doc, err := ParseDoc(raw)
	if err != nil {
		return nil, fmt.Errorf("cilisousuo 页面解析失败: %w", err)
	}
	items := FindAll(doc, func(n *html.Node) bool {
		return n.Data == "li" && HasClass(n, "item")
	})
	entries := make([]ciliSousuoEntry, 0, len(items))
	for _, item := range items {
		link := FindFirst(item, func(n *html.Node) bool {
			return n.Data == "a" && HasClass(n, "link") && strings.Contains(Attr(n, "href"), "/magnet/")
		})
		if link == nil {
			continue
		}
		// result-title 是种子名（与详情页标题一致），filename 只是命中的单个文件名
		title := ClassText(item, "result-title")
		if title == "" {
			title = ClassText(item, "filename")
		}
		if title == "" {
			continue
		}
		entries = append(entries, ciliSousuoEntry{
			Title:     title,
			SizeBytes: magnet.ParseSize(ClassText(item, "size")),
			DetailURL: resolveURL(base, Attr(link, "href")),
		})
	}
	return entries, nil
}

// parseDetail 从详情页取磁力链接与 info hash。
// 页面把磁力写进 #input-magnet 的 value，而且是二次 HTML 转义（&amp;amp;），
// 解析器还原一层后还要再还原一次才能得到合法的查询参数。
func (a *CiliSousuo) parseDetail(body []byte) (uri, hash string, ok bool) {
	raw, err := decodeBody(body)
	if err != nil {
		return "", "", false
	}
	doc, err := ParseDoc(raw)
	if err != nil {
		return "", "", false
	}
	input := FindFirst(doc, func(n *html.Node) bool {
		return n.Data == "input" && Attr(n, "id") == "input-magnet"
	})
	if input == nil {
		return "", "", false
	}
	uri = strings.TrimSpace(stdhtml.UnescapeString(Attr(input, "value")))
	h, ok := magnet.InfoHashFromMagnet(uri)
	if !ok || magnet.IsNullInfoHash(h) {
		return "", "", false
	}
	return uri, h, true
}
