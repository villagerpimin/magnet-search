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

// AnimeTosho 适配 animetosho.org 的搜索结果页。
//
// 站点本身就是动漫种子索引，结果行同时给出磁力链接、精确字节数与
// 站点自己统计的做种/下载数，中文标题（含字幕组）也原样保留。
type AnimeTosho struct {
	Client  ClientProvider
	BaseURL string
}

// NewAnimeTosho 构造 animetosho 适配器。
func NewAnimeTosho(c ClientProvider) *AnimeTosho {
	return &AnimeTosho{Client: c, BaseURL: "https://animetosho.org"}
}

// Name 返回引擎标识。
func (a *AnimeTosho) Name() string { return "animetosho" }

// Description 返回引擎描述。
func (a *AnimeTosho) Description() string {
	return "Anime Tosho 动漫种子搜索（精确大小与做种数）"
}

// Search 执行搜索。
func (a *AnimeTosho) Search(ctx context.Context, opts Options) ([]model.Result, error) {
	query := strings.TrimSpace(opts.Query)
	if query == "" {
		return nil, nil
	}
	body, err := fetchWithRetry(ctx, a.Client, a.searchURL(opts.Query, 0))
	if err != nil {
		return nil, fmt.Errorf("animetosho 请求失败: %w", err)
	}
	results, err := a.parse(body)
	if err != nil {
		return nil, err
	}
	return limitResults(results, opts.Limit), nil
}

// RegisterAnimeTosho 把 animetosho 注册到引擎表。
func RegisterAnimeTosho(reg *Registry) {
	reg.Add(Spec{
		Name:        "animetosho",
		Description: "Anime Tosho 动漫种子搜索（精确大小与做种数）",
		Region:      RegionOverseas,
		ProbeQuery:  "one piece",
		New:         func(c ClientProvider) Engine { return NewAnimeTosho(c) },
	})
}

// searchURL 拼装查询地址。页码从 0 开始。
func (a *AnimeTosho) searchURL(query string, page int) string {
	return fmt.Sprintf("%s/search/json?q=%s&page=%d",
		strings.TrimRight(a.BaseURL, "/"),
		url.QueryEscape(query),
		page,
	)
}

// parse 解析搜索结果页。
func (a *AnimeTosho) parse(body []byte) ([]model.Result, error) {
	raw, err := decodeBody(body)
	if err != nil {
		return nil, err
	}
	doc, err := ParseDoc(raw)
	if err != nil {
		return nil, fmt.Errorf("animetosho 页面解析失败: %w", err)
	}
	now := time.Now()
	var results []model.Result
	for _, entry := range FindByClass(doc, "home_list_entry") {
		res, ok := animetoshoEntry(entry, now)
		if !ok {
			continue
		}
		res.Rank = len(results)
		results = append(results, res)
	}
	return results, nil
}

// animetoshoEntry 解析一条结果。
func animetoshoEntry(entry *html.Node, now time.Time) (model.Result, bool) {
	linkBox := FindFirst(entry, func(n *html.Node) bool { return HasClass(n, "link") })
	if linkBox == nil {
		return model.Result{}, false
	}
	anchor := FindFirst(linkBox, func(n *html.Node) bool { return n.Data == "a" })
	if anchor == nil {
		return model.Result{}, false
	}
	title := strings.TrimSpace(Text(anchor))
	if title == "" {
		return model.Result{}, false
	}
	var magnetURI string
	for _, a := range FindByTag(entry, "a") {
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
		ListedAt:  now,
		Source:    "animetosho",
		URL:       strings.TrimSpace(Attr(anchor, "href")),
	}
	if sizeBox := FindFirst(entry, func(n *html.Node) bool { return HasClass(n, "size") }); sizeBox != nil {
		if n, ok := parseSizeTitle(Attr(sizeBox, "title")); ok {
			res.SizeBytes = n
		} else {
			res.SizeBytes = magnet.ParseSize(Text(sizeBox))
		}
	}
	res.Seeders, res.Leechers = animetoshoPeers(entry)
	if dateBox := FindFirst(entry, func(n *html.Node) bool { return HasClass(n, "date") }); dateBox != nil {
		if ts, ok := animetoshoDate(Attr(dateBox, "title")); ok {
			res.PublishDate = ts
		}
	}
	return res, true
}

// parseSizeTitle 从 title 属性里取精确字节数，形如 "Total file size: 2,012,372,487 bytes"。
func parseSizeTitle(title string) (int64, bool) {
	idx := strings.Index(title, ":")
	if idx < 0 {
		return 0, false
	}
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, title[idx+1:])
	if digits == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// animetoshoPeers 读取站点统计的做种数与下载数，形如 "Seeders: 2 / Leechers: 10"。
// 解析不到时返回 model.Unknown，不能当成 0 处理。
func animetoshoPeers(entry *html.Node) (int, int) {
	seeders, leechers := model.Unknown, model.Unknown
	for _, span := range FindByTag(entry, "span") {
		title := strings.TrimSpace(Attr(span, "title"))
		if !strings.Contains(strings.ToLower(title), "seeders") {
			continue
		}
		fields := strings.FieldsFunc(title, func(r rune) bool {
			return r == ':' || r == '/' || r == ' ' || r == ','
		})
		for i := 0; i+1 < len(fields); i++ {
			switch strings.ToLower(fields[i]) {
			case "seeders":
				if n, err := strconv.Atoi(fields[i+1]); err == nil {
					seeders = n
				}
			case "leechers":
				if n, err := strconv.Atoi(fields[i+1]); err == nil {
					leechers = n
				}
			}
		}
		break
	}
	return seeders, leechers
}

// animetoshoDate 解析 "Date/time submitted: 06/05/2026 11:02" 形式的日期。
// 站点按 日/月/年 书写，不带时区，这里统一按 UTC 解释。
func animetoshoDate(title string) (time.Time, bool) {
	idx := strings.Index(title, ":")
	if idx < 0 {
		return time.Time{}, false
	}
	s := strings.TrimSpace(title[idx+1:])
	for _, layout := range []string{"02/01/2006 15:04", "02/01/2006"} {
		if ts, err := time.Parse(layout, s); err == nil {
			return ts.UTC(), true
		}
	}
	return time.Time{}, false
}
