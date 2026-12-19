// Package server 提供磁力聚合器的本地 Web 界面与 JSON 接口。
package server

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pigzhu/magnet-search/internal/app"
	"github.com/pigzhu/magnet-search/internal/engine"
	"github.com/pigzhu/magnet-search/internal/liveness"
	"github.com/pigzhu/magnet-search/internal/store"
	"github.com/pigzhu/magnet-search/internal/whatslink"
)

//go:embed web
var webFS embed.FS

// 分页与结果池的参数。
const (
	// maxPerPage 单页最多显示多少条
	maxPerPage = 100
	// resultPoolSize 是每次检索取回并缓存的结果池大小。
	// 它与每页条数解耦：翻页、切换每页条数都复用同一份检索结果，
	// 不会因为改每页条数而重新跑一遍网络检索，也能让翻页看到更多结果。
	resultPoolSize = 300
)

// Server 是 Web 服务。
type Server struct {
	// defaults 是请求未显式指定时使用的默认参数
	defaults app.Options
	// engineSpecs 供界面展示的引擎清单
	engineSpecs []engine.Spec
	// cache 缓存整份排序结果，翻页时直接切片
	cache *searchCache
	// torrents 缓存按 info hash 拉取到的文件列表
	torrents *torrentCache
	// previews 缓存 whatslink.info 的磁力预览信息与短期失败
	previews *previewCache
	// previewImages 缓存经服务端转发的预览图
	previewImages *previewImageCache
	// previewAPIBase 是 whatslink.info 查询接口地址，测试时可指到假上游
	previewAPIBase string
	// previewImageBase 是预览图地址前缀，测试时可指到假上游
	previewImageBase string
	// previewGap 两次 whatslink.info 查询的最小间隔
	previewGap time.Duration
	// previewGate 保护 previewNext
	previewGate sync.Mutex
	// previewNext 是下一次允许请求 whatslink.info 的时间
	previewNext time.Time
	// settings 界面上可调整的检索设置
	settings Settings
	// settingsMu 保护 settings
	settingsMu sync.RWMutex
	// familiesMu 保护 families
	familiesMu sync.RWMutex
	// families 最近一次存活探测确认可用的 IP 协议族。
	// 文件列表的 DHT 抓取复用它：IPv4 出口不通时就不会把预算耗在 v4 peer 上。
	families liveness.Family
	// store 检索记录与账号的存储，nil 表示未启用数据库
	store *store.Store
	// authSecret 会话签名密钥
	authSecret []byte
}

// Settings 是界面上可调整的设置；目前只有代理，数据库与登录开关只读。
type Settings struct {
	// Proxy 代理地址，空表示不使用代理
	Proxy string `json:"proxy"`
	// ProxyScope 代理作用范围：region 只代理境外引擎，all 代理全部引擎
	ProxyScope string `json:"proxy_scope"`
	// ProxyUsername 代理认证用户名，空表示不认证
	ProxyUsername string `json:"proxy_username"`
	// ProxyPassword 代理认证密码
	ProxyPassword string `json:"proxy_password"`
	// DBEnabled 数据库是否启用；关闭时不记录检索、也不需要登录。
	// 只来自启动配置或数据库，不通过 Web 接口读写。
	DBEnabled bool `json:"-"`
	// RequireLogin 是否要求登录后才能检索。
	// 只来自启动配置或数据库，不通过 Web 接口读写。
	RequireLogin bool `json:"-"`
	// AllowRegister 是否允许自助注册账号。
	// 只来自启动配置或数据库，不通过 Web 接口读写。
	AllowRegister bool `json:"-"`
}

// settingsRequest 是保存设置的请求体。
// 数据库与登录/注册开关不在请求体里：它们只来自启动配置或数据库。
type settingsRequest struct {
	Proxy         string  `json:"proxy"`
	ProxyScope    string  `json:"proxy_scope"`
	ProxyUsername *string `json:"proxy_username"`
	ProxyPassword *string `json:"proxy_password"`
}

// New 创建 Web 服务。
// st 为 nil 时不启用数据库，登录与注册相关开关一律关闭；
// 否则以 dbSettings 作为库里读取到的初始安全开关。
func New(defaults app.Options, st *store.Store, dbSettings store.AppSettings) *Server {
	reg := engine.NewRegistry()
	engine.RegisterAll(reg)
	settings := Settings{
		// 命令行传入的代理作为初始设置，界面打开时直接可见
		Proxy:         strings.Join(defaults.Proxy, ","),
		ProxyScope:    app.ProxyScopeRegion,
		ProxyUsername: defaults.ProxyUsername,
		ProxyPassword: defaults.ProxyPassword,
		DBEnabled:     st != nil,
	}
	if st != nil {
		settings.RequireLogin = dbSettings.RequireLogin
		settings.AllowRegister = dbSettings.AllowRegister
	}
	return &Server{
		defaults:         defaults,
		engineSpecs:      reg.Specs(),
		cache:            newSearchCache(),
		torrents:         newTorrentCache(),
		previews:         newPreviewCache(),
		previewImages:    newPreviewImageCache(),
		previewAPIBase:   whatslink.Endpoint,
		previewImageBase: whatslink.ImageBase,
		previewGap:       previewDefaultGap,
		settings:         settings,
		store:            st,
		authSecret:       newAuthSecret(),
	}
}

// rememberFamilies 记录本次探测确认可用的协议族，零值（未知）不覆盖已有结论。
func (s *Server) rememberFamilies(f liveness.Family) {
	if f.IsZero() {
		return
	}
	s.familiesMu.Lock()
	s.families = f
	s.familiesMu.Unlock()
}

// currentFamilies 返回当前可用的协议族，未知时按两族都尝试。
// 配置里强制了协议族（ip_family）时以配置为准。
func (s *Server) currentFamilies() liveness.Family {
	if forced := s.defaults.ForcedFamilies(); !forced.IsZero() {
		return forced
	}
	s.familiesMu.RLock()
	defer s.familiesMu.RUnlock()
	if s.families.IsZero() {
		return liveness.BothFamilies()
	}
	return s.families
}

// Handler 返回 HTTP 处理器。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	assets, err := fs.Sub(webFS, "web")
	if err != nil {
		panic(fmt.Sprintf("内嵌静态资源不可用: %v", err))
	}
	mux.Handle("/", http.FileServer(http.FS(assets)))

	mux.HandleFunc("/api/engines", s.handleEngines)
	mux.HandleFunc("/api/settings", s.handleSettings)
	mux.HandleFunc("/api/auth", s.handleAuth)
	mux.HandleFunc("/api/login", s.handleLogin)
	mux.HandleFunc("/api/register", s.handleRegister)
	mux.HandleFunc("/api/logout", s.handleLogout)
	mux.HandleFunc("/api/account", s.handleAccount)
	mux.HandleFunc("/api/search", s.requireAuth(s.handleSearch))
	mux.HandleFunc("/api/search/stream", s.requireAuth(s.handleSearchStream))
	mux.HandleFunc("/api/check", s.requireAuth(s.handleCheck))
	mux.HandleFunc("/api/check/stream", s.requireAuth(s.handleCheckStream))
	mux.HandleFunc("/api/history", s.requireAuth(s.handleHistory))
	mux.HandleFunc("/api/history/clear", s.requireAuth(s.handleHistoryClear))
	mux.HandleFunc("/api/favorites", s.requireAuth(s.handleFavorites))
	mux.HandleFunc("/api/favorites/", s.requireAuth(s.handleFavoriteItem))
	mux.HandleFunc("/api/files", s.requireAuth(s.handleFiles))
	mux.HandleFunc("/api/preview", s.requireAuth(s.handlePreview))
	mux.HandleFunc("/api/preview/image", s.requireAuth(s.handlePreviewImage))
	mux.HandleFunc("/api/cache/clear", s.requireAuth(s.handleCacheClear))

	return mux
}

// ListenAndServe 启动服务直到 ctx 结束。
func (s *Server) ListenAndServe(ctx context.Context, addr string) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	case err := <-errCh:
		return err
	}
}

// engineInfo 是引擎的展示信息。
type engineInfo struct {
	// Name 引擎名
	Name string `json:"name"`
	// Region 网络区域
	Region string `json:"region"`
	// Description 一句话描述
	Description string `json:"description"`
}

// handleEngines 返回引擎清单。
func (s *Server) handleEngines(w http.ResponseWriter, r *http.Request) {
	list := make([]engineInfo, 0, len(s.engineSpecs))
	for _, spec := range s.engineSpecs {
		list = append(list, engineInfo{
			Name:        spec.Name,
			Region:      string(spec.Region),
			Description: spec.Description,
		})
	}
	writeJSON(w, http.StatusOK, list)
}

// handleSettings 读取或更新界面上的检索设置。
func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.settingsMu.RLock()
		cur := s.settings
		s.settingsMu.RUnlock()
		writeJSON(w, http.StatusOK, cur)
	case http.MethodPost:
		var in settingsRequest
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "设置格式不正确: " + err.Error()})
			return
		}
		s.settingsMu.RLock()
		next := s.settings
		s.settingsMu.RUnlock()

		next.Proxy = strings.TrimSpace(in.Proxy)
		next.ProxyScope = app.ProxyScopeRegion
		if in.ProxyScope == app.ProxyScopeAll {
			next.ProxyScope = app.ProxyScopeAll
		}
		// 代理认证：字段缺失时保留原值；用户名去掉首尾空白，密码原样保留。
		if in.ProxyUsername != nil {
			next.ProxyUsername = strings.TrimSpace(*in.ProxyUsername)
		}
		if in.ProxyPassword != nil {
			next.ProxyPassword = *in.ProxyPassword
		}
		// 认证用户名与密码必须同时填写或同时留空。
		if (next.ProxyUsername == "") != (next.ProxyPassword == "") {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "代理认证用户名与密码需要同时填写"})
			return
		}
		// 数据库、登录与注册开关只读：来自启动配置或数据库，界面不再修改。
		s.settingsMu.Lock()
		s.settings = next
		s.settingsMu.Unlock()
		// 设置变了，之前的检索缓存不再适用
		s.cache.clear()
		writeJSON(w, http.StatusOK, next)
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "只支持 GET 与 POST"})
	}
}

// cacheClearRequest 是清空缓存的请求体。
// scope 支持 search（检索结果）、files（磁力文件列表）、preview（预览信息与预览图）与 all（默认）。
type cacheClearRequest struct {
	Scope string `json:"scope"`
}

// handleCacheClear 清空服务端缓存，并返回各类缓存被清掉的条数。
// 用途是网络恢复后立即重试：残缺的检索结果与"暂无文件数据"的负缓存都能手动丢弃，
// 不必等 TTL 到期。
func (s *Server) handleCacheClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "只支持 POST"})
		return
	}
	scope := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("scope")))
	if r.Body != nil {
		var in cacheClearRequest
		if err := json.NewDecoder(r.Body).Decode(&in); err == nil {
			if v := strings.ToLower(strings.TrimSpace(in.Scope)); v != "" {
				scope = v
			}
		}
	}
	cleared := make(map[string]int, 3)
	switch scope {
	case "search":
		cleared["search"] = s.cache.clear()
	case "files":
		files, misses := s.torrents.clear()
		cleared["files"], cleared["file_misses"] = files, misses
	case "preview":
		s.clearPreviewInto(cleared)
	case "all", "":
		cleared["search"] = s.cache.clear()
		files, misses := s.torrents.clear()
		cleared["files"], cleared["file_misses"] = files, misses
		s.clearPreviewInto(cleared)
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "scope 只支持 search / files / preview / all"})
		return
	}
	searchTotal, searchPartial := s.cache.size()
	writeJSON(w, http.StatusOK, map[string]any{
		"cleared":        cleared,
		"scope":          scope,
		"search_cached":  searchTotal,
		"search_partial": searchPartial,
	})
}

// engineHealth 是单个引擎的自检结果。
type engineHealth struct {
	engineInfo
	// OK 引擎是否可用
	OK bool `json:"ok"`
	// Count 冒烟查询返回的条数
	Count int `json:"count"`
	// ElapsedMS 耗时（毫秒）
	ElapsedMS int64 `json:"elapsed_ms"`
	// Error 失败原因
	Error string `json:"error,omitempty"`
}

// handleCheck 并发测试各引擎在当前网络下的可用性。
// 各引擎同时开始，谁先返回先记谁，总耗时取决于最慢的那个而不是累加。
func (s *Server) handleCheck(w http.ResponseWriter, r *http.Request) {
	opts := s.defaults
	if v := r.URL.Query().Get("proxy"); v != "" {
		opts.Proxy = splitList(v)
	}
	s.settingsMu.RLock()
	saved := s.settings
	s.settingsMu.RUnlock()
	if len(opts.Proxy) == 0 && saved.Proxy != "" {
		opts.Proxy = splitList(saved.Proxy)
	}
	opts.ProxyUsername = saved.ProxyUsername
	opts.ProxyPassword = saved.ProxyPassword

	reg := engine.NewRegistry()
	engine.RegisterAll(reg)
	specs, err := reg.Select(opts.Engines)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()

	var (
		mu       sync.Mutex
		statuses = make([]engineStatus, 0, len(specs))
	)
	built := make(map[string]engine.Engine, len(specs))
	for _, spec := range specs {
		e, err := app.BuildEngine(spec, opts)
		if err != nil {
			// 构造失败也要回一条状态，否则前端看到的引擎数会对不上 total
			statuses = append(statuses, engineStatus{
				Name:        spec.Name,
				Region:      string(spec.Region),
				Description: spec.Description,
				Error:       err.Error(),
			})
			continue
		}
		built[spec.Name] = e
	}
	probeEngines(ctx, specs, built, func(status engineStatus) {
		mu.Lock()
		statuses = append(statuses, status)
		mu.Unlock()
	})

	sort.Slice(statuses, func(i, j int) bool { return statuses[i].Name < statuses[j].Name })
	okCount := 0
	for _, st := range statuses {
		if st.OK {
			okCount++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"engines": statuses, "ok": okCount, "total": len(specs)})
}

// searchResult 是一条搜索结果。
type searchResult struct {
	// Title 标题
	Title string `json:"title"`
	// InfoHash 40 位十六进制哈希
	InfoHash string `json:"info_hash"`
	// Magnet 磁力链接
	Magnet string `json:"magnet"`
	// Size 易读大小
	Size string `json:"size"`
	// SizeBytes 字节数
	SizeBytes int64 `json:"size_bytes"`
	// Seeders 引擎宣称的做种数
	Seeders int `json:"seeders"`
	// Leechers 引擎宣称的下载数
	Leechers int `json:"leechers"`
	// PublishDate 发布时间
	PublishDate string `json:"publish_date,omitempty"`
	// Sources 命中该资源的引擎
	Sources []string `json:"sources"`
	// Verdict 存活判定
	Verdict string `json:"verdict"`
	// Confidence 判定置信度
	Confidence float64 `json:"confidence"`
	// Relevance 相关度
	Relevance float64 `json:"relevance"`
	// Score 最终排序分
	Score float64 `json:"score"`
	// Peers 可信对等端数
	Peers int `json:"peers"`
	// Trackers 磁力链接中的 tracker
	Trackers []string `json:"trackers"`
	// DetailURL 详情页
	DetailURL string `json:"detail_url,omitempty"`
	// Parts 分数分项，供界面可视化
	Parts map[string]float64 `json:"parts"`
	// Rare 是否属于冷门资源
	Rare bool `json:"rare"`
}

// searchResponse 是搜索接口的响应。
type searchResponse struct {
	// Query 实际使用的关键词
	Query string `json:"query"`
	// Count 返回条数
	Count int `json:"count"`
	// Dropped 被过滤掉的条数
	Dropped int `json:"dropped"`
	// ElapsedMS 总耗时
	ElapsedMS int64 `json:"elapsed_ms"`
	// ProbeAvailable 是否启用了网络探测
	ProbeAvailable bool `json:"probe_available"`
	// ProbeReason 探测不可用时的说明
	ProbeReason string `json:"probe_reason,omitempty"`
	// PerEngine 各引擎贡献条数
	PerEngine map[string]int `json:"per_engine"`
	// Failures 引擎失败信息
	Failures []map[string]string `json:"failures,omitempty"`
	// Results 当前页的结果列表
	Results []searchResult `json:"results"`
	// Total 本次检索命中的结果总数
	Total int `json:"total"`
	// Page 当前页码，从 1 开始
	Page int `json:"page"`
	// PerPage 每页条数
	PerPage int `json:"per_page"`
	// TotalPages 总页数
	TotalPages int `json:"total_pages"`
	// PoolSize 本次检索实际取回的结果池大小
	PoolSize int `json:"pool_size"`
	// Cached 本次响应是否直接来自检索缓存
	Cached bool `json:"cached"`
	// Partial 这份结果是否有引擎失败导致的缺口
	Partial bool `json:"partial"`
	// Families 本次探测确认可用的 IP 协议族（如 "IPv6"），未知时为空
	Families string `json:"families,omitempty"`
}

// searchOptions 解析检索请求的参数，返回流水线参数与分页信息。
func (s *Server) searchOptions(r *http.Request) (app.Options, int, int, error) {
	q := r.URL.Query()
	opts := s.defaults
	opts.Query = strings.TrimSpace(q.Get("q"))
	if opts.Query == "" {
		return opts, 0, 0, errors.New("缺少搜索关键词")
	}
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			opts.Limit = n
		}
	}
	if v := q.Get("engines"); v != "" {
		opts.Engines = splitList(v)
	}
	if v := q.Get("dead_filter"); v != "" {
		opts.DeadFilter = v
	}
	if v := q.Get("min_peers"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			opts.MinPeers = n
		}
	}
	if v := q.Get("min_confidence"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			opts.MinConfidence = f
		}
	}
	if v := q.Get("rare_quota"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			opts.RareQuota = n
		}
	}
	if v := q.Get("per_cluster"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			opts.PerCluster = n
		}
	}
	if v := q.Get("cluster_key"); v != "" {
		opts.ClusterKey = v
	}
	if v := q.Get("category"); v != "" {
		opts.Category = v
	}
	// 请求里没显式给代理时，用界面上保存的设置
	s.settingsMu.RLock()
	saved := s.settings
	s.settingsMu.RUnlock()
	if v := q.Get("proxy"); v != "" {
		opts.Proxy = splitList(v)
	} else if saved.Proxy != "" {
		opts.Proxy = splitList(saved.Proxy)
	}
	if v := q.Get("proxy_scope"); v != "" {
		opts.ProxyScope = v
	} else if saved.ProxyScope != "" {
		opts.ProxyScope = saved.ProxyScope
	}
	// 代理认证凭据来自保存的设置；saved 在 New 里已用默认值初始化。
	opts.ProxyUsername = saved.ProxyUsername
	opts.ProxyPassword = saved.ProxyPassword
	if v := q.Get("probe"); v != "" {
		opts.Probe = v == "1" || v == "true"
	}

	perPage := 20
	if v := q.Get("per_page"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			perPage = n
		}
	}
	if perPage < 1 {
		perPage = 1
	}
	if perPage > maxPerPage {
		perPage = maxPerPage
	}
	page := 1
	if v := q.Get("page"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			page = n
		}
	}

	// 结果池固定，翻页与切换每页条数都复用同一份检索结果。
	opts.Limit = resultPoolSize
	opts.PerEngineLimit = resultPoolSize
	return opts, perPage, page, nil
}

// handleSearch 执行一次完整的检索并返回最终结果。
func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	opts, perPage, page, err := s.searchOptions(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 180*time.Second)
	defer cancel()

	key := searchCacheKey(opts)
	var out *app.Outcome
	fromCache := false
	// refresh=1 显式要求绕过缓存重搜：网络抖动留下的残缺结果不必等缓存过期
	if !refreshRequested(r) {
		if stored, _, ok := s.cache.get(key); ok {
			out, fromCache = stored, true
		}
	}
	if out == nil {
		result, searchErr := app.Search(ctx, opts)
		if searchErr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": searchErr.Error()})
			return
		}
		out = result
		s.rememberFamilies(result.Families)
		// 客户端中途断开时检索结果可能不完整，不能写进缓存
		if r.Context().Err() == nil {
			s.cache.put(key, out)
		}
	}

	writeJSON(w, http.StatusOK, buildSearchResponse(out, perPage, page, time.Now(), fromCache))

	// 只有真正跑了检索才记录，翻页命中缓存不重复计入检索日志；
	// 但第一页重复搜索时应刷新搜索历史，让它回到最近使用的位置。
	if !fromCache {
		s.logSearch(r, opts, len(out.Results), out.Elapsed)
	} else if page == 1 {
		s.recordHistory(r, opts.Query)
	}
}

// buildSearchResponse 把完整的排序结果切成一页并组装成接口响应。
func buildSearchResponse(out *app.Outcome, perPage, page int, now time.Time, fromCache bool) searchResponse {
	total := len(out.Results)
	start, end, page, totalPages := paginate(total, perPage, page)
	pageItems := out.Results[start:end]

	resp := searchResponse{
		Query:          out.Query,
		Count:          len(pageItems),
		Dropped:        out.Dropped,
		ElapsedMS:      out.Elapsed.Milliseconds(),
		ProbeAvailable: out.ProbeAvailable,
		ProbeReason:    out.ProbeReason,
		PerEngine:      out.PerEngine,
		Results:        make([]searchResult, 0, len(pageItems)),
		Total:          total,
		Page:           page,
		PerPage:        perPage,
		TotalPages:     totalPages,
		PoolSize:       resultPoolSize,
		Cached:         fromCache,
		Partial:        len(out.Failures) > 0,
	}
	if out.Families.IPv4 || out.Families.IPv6 {
		resp.Families = out.Families.String()
	}
	for _, f := range out.Failures {
		resp.Failures = append(resp.Failures, map[string]string{"engine": f.Engine, "error": f.Err.Error()})
	}
	for _, c := range pageItems {
		resp.Results = append(resp.Results, newSearchResult(c, now))
	}
	return resp
}

// paginate 计算分页切片区间，并把越界的页码收敛到最后一页。
func paginate(total, perPage, page int) (start, end, curPage, totalPages int) {
	if perPage < 1 {
		perPage = 1
	}
	totalPages = (total + perPage - 1) / perPage
	if totalPages < 1 {
		totalPages = 1
	}
	if page < 1 {
		page = 1
	}
	if page > totalPages {
		page = totalPages
	}
	start = (page - 1) * perPage
	if start > total {
		start = total
	}
	end = start + perPage
	if end > total {
		end = total
	}
	return start, end, page, totalPages
}

// searchCacheKey 依据影响结果的参数生成缓存键。
// 翻页与切换每页条数不改变键，因此翻页会命中同一份缓存。
func searchCacheKey(opts app.Options) string {
	return strings.Join([]string{
		opts.Query,
		strconv.Itoa(opts.Limit),
		strings.Join(opts.Engines, ","),
		opts.DeadFilter,
		opts.Category,
		opts.ClusterKey,
		strconv.Itoa(opts.MinPeers),
		strconv.FormatFloat(opts.MinConfidence, 'f', 3, 64),
		strconv.Itoa(opts.RareQuota),
		strconv.Itoa(opts.RareMaxPeers),
		strconv.Itoa(opts.PerCluster),
		strconv.FormatBool(opts.Probe),
		strconv.FormatBool(opts.SplitQuery),
		strconv.Itoa(opts.MaxQueryTerms),
		strings.Join(opts.Proxy, ","),
		opts.ProxyScope,
	}, "|")
}

// logSearch 把一次检索写入数据库，数据库未启用时静默跳过。
// 同一账号的检索会同时写入搜索历史，未登录时归属到 user_id = 0。
func (s *Server) logSearch(r *http.Request, opts app.Options, resultCount int, elapsed time.Duration) {
	if !s.dbEnabled() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	userID := s.currentUserID(r)
	_ = s.store.LogSearch(ctx, store.SearchLog{
		UserID:      userID,
		Query:       opts.Query,
		IP:          clientIP(r),
		UserAgent:   r.UserAgent(),
		Engines:     strings.Join(opts.Engines, ","),
		ResultCount: resultCount,
		ElapsedMS:   int(elapsed.Milliseconds()),
	})
	_ = s.store.AddHistory(ctx, userID, opts.Query)
}

// recordHistory 只刷新搜索历史，不写检索日志。
// 用于命中结果缓存的第一页重复搜索：历史要置顶，但日志不重复计数。
func (s *Server) recordHistory(r *http.Request, query string) {
	if !s.dbEnabled() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = s.store.AddHistory(ctx, s.currentUserID(r), query)
}

// writeJSON 写出 JSON 响应。
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
