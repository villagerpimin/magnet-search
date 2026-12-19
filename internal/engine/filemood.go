package engine

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"

	"github.com/pigzhu/magnet-search/internal/magnet"
	"github.com/pigzhu/magnet-search/internal/model"
)

// Filemood 适配 filemood.com 的文件索引搜索。
//
// 结果页每条记录直接带 info hash（藏在详情链接末尾 "<名称>-<hash>.html" 里）
// 与"做种/下载"数，不需要再进详情页；磁力链接按 info hash 与标题就地构造。
type Filemood struct {
	Client  ClientProvider
	BaseURL string
}

// NewFilemood 构造 filemood 适配器。
func NewFilemood(c ClientProvider) *Filemood {
	return &Filemood{Client: c, BaseURL: "https://filemood.com"}
}

// Name 返回引擎标识。
func (a *Filemood) Name() string { return "filemood" }

// Description 返回引擎描述。
func (a *Filemood) Description() string {
	return "FileMood 磁力搜索（结果直接带 info hash 与做种/下载数）"
}

// RegisterFilemood 把 filemood 注册到引擎表。
func RegisterFilemood(reg *Registry) {
	reg.Add(Spec{
		Name:        "filemood",
		Description: "FileMood 磁力搜索（结果直接带 info hash 与做种/下载数）",
		Region:      RegionOverseas,
		New:         func(c ClientProvider) Engine { return NewFilemood(c) },
	})
}

const (
	// filemoodPageSize 是搜索结果每页条数
	filemoodPageSize = 20
	// filemoodMaxPages 是最多翻取的页数，避免为了凑结果无限翻页
	filemoodMaxPages = 3
)

// errFilemoodChallenge 表示 filemood 返回了风控拦截页（"One moment..." 验证页）。
// 它通常是瞬时的并发限制，稍等后重试一次多半就恢复。
var errFilemoodChallenge = errors.New("filemood 返回了风控拦截页")

// filemoodChallengeDelay 是风控拦截后重试前的等待时长。
var filemoodChallengeDelay = 1500 * time.Millisecond

// Search 执行搜索，按需翻页直到满足 Limit。
// 第一页失败才算引擎失败；后续页失败或没有更多结果时保留已经拿到的结果。
func (a *Filemood) Search(ctx context.Context, opts Options) ([]model.Result, error) {
	results := make([]model.Result, 0, filemoodPageSize)
	for page := 0; page < filemoodPageCount(opts.Limit); page++ {
		pageResults, err := a.fetchPage(ctx, opts, page)
		if err != nil {
			if page == 0 {
				return nil, err
			}
			break
		}
		for i := range pageResults {
			pageResults[i].Rank = len(results) + i
		}
		results = append(results, pageResults...)
		if len(pageResults) == 0 || (opts.Limit > 0 && len(results) >= opts.Limit) {
			break
		}
	}
	return limitResults(results, opts.Limit), nil
}

// fetchPage 抓取并解析一页结果；遇到风控拦截页时等待后重试一次。
func (a *Filemood) fetchPage(ctx context.Context, opts Options, page int) ([]model.Result, error) {
	url := a.searchURL(opts, page)
	body, err := fetchWithRetry(ctx, a.Client, url)
	if err != nil {
		return nil, fmt.Errorf("filemood 请求失败: %w", err)
	}
	results, err := a.parse(body)
	if err == nil || !errors.Is(err, errFilemoodChallenge) {
		return results, err
	}
	if waitErr := sleepWithContext(ctx, filemoodChallengeDelay); waitErr != nil {
		return nil, err
	}
	body, err = fetchWithRetry(ctx, a.Client, url)
	if err != nil {
		return nil, fmt.Errorf("filemood 请求失败: %w", err)
	}
	return a.parse(body)
}

// sleepWithContext 等待指定时长；ctx 提前结束时返回 ctx 的错误。
func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// filemoodPageCount 根据 Limit 决定要翻多少页。
func filemoodPageCount(limit int) int {
	if limit <= 0 {
		return filemoodMaxPages
	}
	pages := (limit + filemoodPageSize - 1) / filemoodPageSize
	if pages > filemoodMaxPages {
		pages = filemoodMaxPages
	}
	return pages
}

// searchURL 拼装搜索地址。翻页用偏移参数 f（单位为条数，从 0 开始），首页不带。
func (a *Filemood) searchURL(opts Options, page int) string {
	params := url.Values{}
	params.Set("q", opts.Query)
	if page > 0 {
		params.Set("f", strconv.Itoa(page*filemoodPageSize))
	}
	return strings.TrimRight(a.BaseURL, "/") + "/result?" + params.Encode()
}

// filemoodHashRe 匹配详情链接末尾的 40 位十六进制 info hash。
var filemoodHashRe = regexp.MustCompile(`-([0-9a-fA-F]{40})\.html$`)

// parse 解析搜索结果页。
func (a *Filemood) parse(body []byte) ([]model.Result, error) {
	raw, err := decodeBody(body)
	if err != nil {
		return nil, err
	}
	doc, err := ParseDoc(raw)
	if err != nil {
		return nil, fmt.Errorf("filemood 页面解析失败: %w", err)
	}
	rows := FindAll(doc, func(n *html.Node) bool {
		return n.Data == "td" && HasClass(n, "dn-title")
	})
	if len(rows) == 0 {
		// 没有结果表：确认是不是"查无结果"页，否则多半被风控拦截或页面改版，
		// 必须报错，避免把拦截页静默当成 0 条结果。
		text := Text(doc)
		if strings.Contains(text, "No files found") || strings.Contains(text, "Showing results 0 to 0") {
			return nil, nil
		}
		if strings.Contains(text, "One moment") || strings.Contains(text, "Too many concurrent requests") ||
			strings.Contains(text, "Verification failed") {
			return nil, errFilemoodChallenge
		}
		return nil, fmt.Errorf("filemood 页面没有解析到结果（可能被风控拦截或页面结构变了）")
	}
	now := time.Now()
	results := make([]model.Result, 0, len(rows))
	for _, row := range rows {
		res, ok := a.parseRow(row, now)
		if !ok {
			continue
		}
		res.Rank = len(results)
		results = append(results, res)
	}
	return results, nil
}

// parseRow 解析一行结果。row 是标题单元格 td.dn-title，
// 做种数与大小在同一个 tr 的其它单元格里。
func (a *Filemood) parseRow(row *html.Node, now time.Time) (model.Result, bool) {
	link := FindFirst(row, func(n *html.Node) bool { return n.Data == "a" && Attr(n, "href") != "" })
	if link == nil {
		return model.Result{}, false
	}
	href := strings.TrimSpace(Attr(link, "href"))
	m := filemoodHashRe.FindStringSubmatch(href)
	if len(m) != 2 {
		return model.Result{}, false
	}
	hash, ok := magnet.NormalizeInfoHash(m[1])
	if !ok || magnet.IsNullInfoHash(hash) {
		return model.Result{}, false
	}
	// 链接文字是原始文件名（含高亮用的 span），比 title 属性里去掉标点的展示名更接近真实标题
	title := Text(link)
	if title == "" {
		title = strings.TrimSpace(Attr(link, "title"))
	}
	if title == "" {
		return model.Result{}, false
	}
	seeders, leechers := model.Unknown, model.Unknown
	sizeText := ""
	if tr := row.Parent; tr != nil {
		for _, cell := range FindAll(tr, func(n *html.Node) bool { return n.Data == "td" }) {
			switch {
			case HasClass(cell, "dn-status"):
				seeders, leechers = parseFilemoodStatus(Text(cell))
			case HasClass(cell, "dn-size"):
				sizeText = Text(cell)
			}
		}
	}
	return model.Result{
		Title:     title,
		InfoHash:  hash,
		MagnetURI: magnet.Build(hash, title, nil),
		SizeBytes: magnet.ParseSize(sizeText),
		Seeders:   seeders,
		Leechers:  leechers,
		ListedAt:  now,
		Source:    a.Name(),
		URL:       resolveURL(a.BaseURL, href),
	}, true
}

// parseFilemoodStatus 解析"做种/下载"文本（形如 2033/79）；格式不对时两项都保持 Unknown。
func parseFilemoodStatus(s string) (seeders, leechers int) {
	parts := strings.Split(strings.TrimSpace(s), "/")
	if len(parts) != 2 {
		return model.Unknown, model.Unknown
	}
	sd, errS := strconv.Atoi(strings.TrimSpace(parts[0]))
	ld, errL := strconv.Atoi(strings.TrimSpace(parts[1]))
	if errS != nil || errL != nil || sd < 0 || ld < 0 {
		return model.Unknown, model.Unknown
	}
	return sd, ld
}
