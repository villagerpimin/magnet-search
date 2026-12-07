package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/pigzhu/magnet-search/internal/magnet"
	"github.com/pigzhu/magnet-search/internal/model"
)

// Eztv 适配 eztv 的 JSON 接口（eztvx.to / eztv.re）。
//
// 接口只给"最新发布的剧集"，没有关键词参数，因此这里先按发布顺序拉若干页，
// 再按标题做本地过滤。它覆盖的是新剧集，不是全站搜索，所以只在用户查询能
// 在标题里对上词时才产出结果，不做模糊兜底。
type Eztv struct {
	Client  ClientProvider
	BaseURL string
}

// NewEztv 构造 eztv 适配器。
func NewEztv(c ClientProvider) *Eztv {
	return &Eztv{Client: c, BaseURL: "https://eztvx.to"}
}

// Name 返回引擎标识。
func (a *Eztv) Name() string { return "eztv" }

// Description 返回引擎描述。
func (a *Eztv) Description() string { return "EZTV 最新剧集（JSON 接口，标题本地过滤）" }

// Search 拉取最新剧集并按查询词过滤。
func (a *Eztv) Search(ctx context.Context, opts Options) ([]model.Result, error) {
	// 拆词检索把同一份列表翻好几遍没有必要，只处理完整查询。
	if opts.Variant {
		return nil, nil
	}
	tokens := eztvTokens(opts.Query)
	if len(tokens) == 0 {
		return nil, nil
	}
	var lastErr error
	for _, base := range a.bases() {
		results, err := a.searchPages(ctx, base, tokens, opts.Limit)
		if err != nil {
			lastErr = fmt.Errorf("%s: %w", base, err)
			continue
		}
		return results, nil
	}
	return nil, fmt.Errorf("eztv 请求失败: %w", lastErr)
}

// RegisterEztv 把 eztv 注册到引擎表。
func RegisterEztv(reg *Registry) {
	reg.Add(Spec{
		Name:        "eztv",
		Description: "EZTV 最新剧集（JSON 接口，标题本地过滤）",
		Region:      RegionOverseas,
		ProbeQuery:  "1080p",
		New:         func(c ClientProvider) Engine { return NewEztv(c) },
	})
}

const (
	// eztvPageSize 是接口单页返回条数上限。
	eztvPageSize = 100
	// eztvMaxPages 是本地过滤时最多翻几页。
	eztvMaxPages = 3
)

// bases 返回依次尝试的站点地址。
//
// 接口挂在主站与镜像域名上，路径一致；任何一个能返回 JSON 就够。
func (a *Eztv) bases() []string {
	primary := strings.TrimRight(strings.TrimSpace(a.BaseURL), "/")
	if primary == "" {
		primary = "https://eztvx.to"
	}
	return []string{primary, "https://eztv.re"}
}

// searchURL 拼装接口地址。
func (a *Eztv) searchURL(base string, page int) string {
	return fmt.Sprintf("%s/api/get-torrents?limit=%d&page=%d",
		strings.TrimRight(base, "/"), eztvPageSize, page)
}

// eztvResponse 是接口返回的顶层结构。
type eztvResponse struct {
	// Torrents 本页剧集列表
	Torrents []eztvTorrent `json:"torrents"`
}

// eztvTorrent 是一集剧集。
type eztvTorrent struct {
	// Hash info hash
	Hash string `json:"hash"`
	// MagnetURL 磁力链接
	MagnetURL string `json:"magnet_url"`
	// Title 标题
	Title string `json:"title"`
	// Filename 文件名
	Filename string `json:"filename"`
	// Seeds 做种数
	Seeds int `json:"seeds"`
	// Peers 下载数
	Peers int `json:"peers"`
	// SizeBytes 字节数，接口以字符串返回
	SizeBytes string `json:"size_bytes"`
	// DateReleasedUnix 发布时间戳
	DateReleasedUnix int64 `json:"date_released_unix"`
}

// searchPages 逐页拉取并过滤，够数就停。
func (a *Eztv) searchPages(ctx context.Context, base string, tokens []string, limit int) ([]model.Result, error) {
	var results []model.Result
	for page := 1; page <= eztvMaxPages; page++ {
		body, err := fetchWithRetry(ctx, a.Client, a.searchURL(base, page))
		if err != nil {
			if page == 1 {
				return nil, err
			}
			break
		}
		pageResults, err := a.parse(body, tokens)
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
		if len(pageResults) == 0 || (limit > 0 && len(results) >= limit) {
			break
		}
	}
	return limitResults(results, limit), nil
}

// parse 解析一页并做标题过滤。
func (a *Eztv) parse(body []byte, tokens []string) ([]model.Result, error) {
	raw, err := decodeBody(body)
	if err != nil {
		return nil, err
	}
	var resp eztvResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("eztv 响应解析失败: %w", err)
	}
	now := time.Now()
	var results []model.Result
	for _, item := range resp.Torrents {
		res, ok := eztvResult(item, tokens, now)
		if !ok {
			continue
		}
		results = append(results, res)
	}
	return results, nil
}

// eztvResult 归一化一条剧集；标题不含全部查询词时丢弃。
func eztvResult(item eztvTorrent, tokens []string, now time.Time) (model.Result, bool) {
	title := strings.TrimSpace(item.Title)
	if title == "" {
		title = strings.TrimSpace(item.Filename)
	}
	if title == "" || !eztvMatch(title, tokens) {
		return model.Result{}, false
	}
	hash, ok := magnet.NormalizeInfoHash(item.Hash)
	if !ok {
		hash, ok = magnet.InfoHashFromMagnet(item.MagnetURL)
	}
	if !ok {
		return model.Result{}, false
	}
	res := model.Result{
		Title:     title,
		InfoHash:  hash,
		MagnetURI: strings.TrimSpace(item.MagnetURL),
		Seeders:   item.Seeds,
		Leechers:  item.Peers,
		ListedAt:  now,
		Source:    "eztv",
		Category:  "video",
	}
	if n, err := strconv.ParseInt(strings.TrimSpace(item.SizeBytes), 10, 64); err == nil && n > 0 {
		res.SizeBytes = n
	}
	if item.DateReleasedUnix > 0 {
		res.PublishDate = time.Unix(item.DateReleasedUnix, 0).UTC()
	}
	return res, true
}

// eztvTokens 把查询拆成用于匹配的小写词，丢弃单字符片段。
func eztvTokens(query string) []string {
	var out []string
	for _, f := range strings.Fields(strings.ToLower(query)) {
		if len([]rune(f)) >= 2 {
			out = append(out, f)
		}
	}
	return out
}

// eztvMatch 判断标题是否包含全部查询词。
//
// 标题里的分隔符是点号或空格，查询词本身不会跨分隔符，所以直接做子串匹配即可；
// 全部命中才算命中，避免 "the" 这类短词把整页都拉进来。
func eztvMatch(title string, tokens []string) bool {
	lower := strings.ToLower(title)
	for _, t := range tokens {
		if !strings.Contains(lower, t) {
			return false
		}
	}
	return len(tokens) > 0
}
