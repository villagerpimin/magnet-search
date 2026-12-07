package engine

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"

	"github.com/pigzhu/magnet-search/internal/magnet"
	"github.com/pigzhu/magnet-search/internal/model"
)

// Tpb 适配 The Pirate Bay 的镜像站结果页。
//
// apibay 是官方 JSON 接口，但在部分网络下会被拦截或限流；镜像站的 HTML 表格是同一份索引，
// 这里作为独立通道补充，磁力链接里直接带 info hash 与 tracker。
type Tpb struct {
	Client  ClientProvider
	BaseURL string
}

// NewTpb 构造 tpb 适配器。
func NewTpb(c ClientProvider) *Tpb {
	return &Tpb{Client: c, BaseURL: "https://thepiratebay10.xyz"}
}

// Name 返回引擎标识。
func (a *Tpb) Name() string { return "tpb" }

// Description 返回引擎描述。
func (a *Tpb) Description() string {
	return "The Pirate Bay 镜像页（HTML，与 apibay 同索引）"
}

// Search 执行搜索，主镜像失败时换下一个。
func (a *Tpb) Search(ctx context.Context, opts Options) ([]model.Result, error) {
	query := strings.TrimSpace(opts.Query)
	if query == "" {
		return nil, nil
	}
	var lastErr error
	for _, base := range a.bases() {
		results, err := a.searchPages(ctx, base, opts)
		if err != nil {
			lastErr = fmt.Errorf("%s: %w", base, err)
			continue
		}
		return limitResults(results, opts.Limit), nil
	}
	return nil, fmt.Errorf("tpb 请求失败: %w", lastErr)
}

// RegisterTpb 把 tpb 注册到引擎表。
func RegisterTpb(reg *Registry) {
	reg.Add(Spec{
		Name:        "tpb",
		Description: "The Pirate Bay 镜像页（HTML，与 apibay 同索引）",
		Region:      RegionOverseas,
		New:         func(c ClientProvider) Engine { return NewTpb(c) },
	})
}

// tpbPageSize 是镜像站搜索结果每页的条数。
const tpbPageSize = 30

// tpbMaxPages 是最多翻取的页数。
const tpbMaxPages = 4

// bases 返回依次尝试的镜像地址。
func (a *Tpb) bases() []string {
	primary := strings.TrimRight(strings.TrimSpace(a.BaseURL), "/")
	if primary == "" {
		primary = "https://thepiratebay10.xyz"
	}
	return []string{primary, "https://thepiratebay10.org"}
}

// searchURL 拼装查询地址。
//
// 路径形如 /search/{关键词}/{页码}/{分类}/{排序}：页码从 1 开始，
// 分类段必须是具体分类码（0 会返回 404，1 在这套镜像上等同全部分类）。
func (a *Tpb) searchURL(base string, query string, page int) string {
	return fmt.Sprintf("%s/search/%s/%d/1/0",
		strings.TrimRight(base, "/"),
		url.PathEscape(query),
		page,
	)
}

// searchPages 按页抓取，直到取够 Limit 条或站点没有下一页。
func (a *Tpb) searchPages(ctx context.Context, base string, opts Options) ([]model.Result, error) {
	var results []model.Result
	for page := 1; page <= tpbMaxPages; page++ {
		body, err := fetchWithRetry(ctx, a.Client, a.searchURL(base, opts.Query, page))
		if err != nil {
			if page == 1 {
				return nil, err
			}
			break
		}
		pageResults, err := a.parse(body)
		if err != nil {
			if page == 1 {
				return nil, err
			}
			break
		}
		for i := range pageResults {
			pageResults[i].Rank = len(results) + i
		}
		results = append(results, pageResults...)
		if len(pageResults) < tpbPageSize || (opts.Limit > 0 && len(results) >= opts.Limit) {
			break
		}
	}
	return results, nil
}

// parse 解析结果页。
func (a *Tpb) parse(body []byte) ([]model.Result, error) {
	raw, err := decodeBody(body)
	if err != nil {
		return nil, err
	}
	doc, err := ParseDoc(raw)
	if err != nil {
		return nil, fmt.Errorf("tpb 页面解析失败: %w", err)
	}
	table := FindFirst(doc, func(n *html.Node) bool {
		return n.Data == "table" && Attr(n, "id") == "searchResult"
	})
	if table == nil {
		return nil, nil
	}
	now := time.Now()
	var results []model.Result
	for _, row := range FindByTag(table, "tr") {
		res, ok := tpbRow(row, now)
		if !ok {
			continue
		}
		res.Rank = len(results)
		results = append(results, res)
	}
	return results, nil
}

// tpbRow 解析一行结果。
// 单元格顺序：分类、标题、上传时间、磁力链接、大小、做种数、下载数、上传者。
func tpbRow(row *html.Node, now time.Time) (model.Result, bool) {
	cells := tableCells(row)
	if len(cells) < 7 {
		return model.Result{}, false
	}
	titleLink := FindFirst(cells[1], func(n *html.Node) bool {
		return n.Data == "a" && strings.Contains(Attr(n, "href"), "/torrent/")
	})
	if titleLink == nil {
		return model.Result{}, false
	}
	title := strings.TrimSpace(Text(titleLink))
	if title == "" {
		return model.Result{}, false
	}
	var magnetURI string
	for _, a := range FindByTag(cells[3], "a") {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(Attr(a, "href"))), "magnet:") {
			magnetURI = strings.TrimSpace(Attr(a, "href"))
			break
		}
	}
	hash, ok := magnet.InfoHashFromMagnet(magnetURI)
	if !ok {
		return model.Result{}, false
	}
	res := model.Result{
		Title:     title,
		InfoHash:  hash,
		MagnetURI: magnetURI,
		SizeBytes: magnet.ParseSize(Text(cells[4])),
		Seeders:   tpbCount(Text(cells[5])),
		Leechers:  tpbCount(Text(cells[6])),
		Category:  strings.TrimSpace(Text(cells[0])),
		ListedAt:  now,
		Source:    "tpb",
		URL:       resolveURL("https://thepiratebay10.xyz", Attr(titleLink, "href")),
	}
	if ts, err := time.Parse("01-02 2006", strings.Join(strings.Fields(Text(cells[2])), " ")); err == nil {
		res.PublishDate = ts.UTC()
	}
	return res, true
}

// tableCells 取出一行里的直接 td 子节点。
func tableCells(row *html.Node) []*html.Node {
	var out []*html.Node
	for c := row.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode && c.Data == "td" {
			out = append(out, c)
		}
	}
	return out
}

// tpbCount 解析做种数或下载数，站点没给数值时返回 model.Unknown。
func tpbCount(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return model.Unknown
	}
	return n
}
