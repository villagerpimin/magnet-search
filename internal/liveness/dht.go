package liveness

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pigzhu/magnet-search/internal/liveness/bencode"
)

// DHT 迭代查询的参数。
const (
	// dhtWaveSize 是一轮并发查询的节点数
	dhtWaveSize = 8
	// dhtMaxQueries 是单次查询最多问多少个节点
	dhtMaxQueries = 32
	// dhtMaxQueue 是待查节点队列的上限，避免把整个路由表灌进内存
	dhtMaxQueue = 96
	// dhtNodeEntryV4 是 IPv4 紧凑节点信息的长度：20 字节 id + 4 字节 IP + 2 字节端口
	dhtNodeEntryV4 = 26
	// dhtNodeEntryV6 是 IPv6 紧凑节点信息的长度（BEP 32）：20 字节 id + 16 字节 IP + 2 字节端口
	dhtNodeEntryV6 = 38
	// dhtPeerEntryV6 是 IPv6 紧凑 peer 的长度：16 字节 IP + 2 字节端口
	dhtPeerEntryV6 = 18
)

// dhtProber 通过 BEP 5 的 get_peers 查询 DHT 中某个 info hash 的对等端。
//
// 只问引导节点是不够的：引导节点通常只回自己的路由表（nodes / nodes6 字段），
// 手里并没有具体的 peer。因此这里做迭代查询：先问引导节点拿到邻居，
// 再拿邻居去问 peer 列表，直到拿到 peer、问够节点数或超时。
//
// IPv4 与 IPv6 是两套并行的网络：BEP 32 用 nodes6 与 18 字节的紧凑 peer 表达 IPv6，
// 查询走哪个协议族由目标地址决定，因此同一个探测器可以同时用两族（或只用其中一族）。
type dhtProber struct {
	nodes   []string
	timeout time.Duration
	// families 允许使用的协议族，零值表示两族都用
	families Family
	// allowPrivate 允许回环与内网地址，仅供测试注入本地 mock 节点
	allowPrivate bool
}

// newDHTProber 构造 DHT 探测器，默认两族都尝试。
func newDHTProber(nodes []string, timeout time.Duration) *dhtProber {
	return &dhtProber{nodes: nodes, timeout: timeout, families: BothFamilies()}
}

// allows 判断某个地址是否可以作为查询目标。
func (d *dhtProber) allows(ip net.IP) bool {
	if d.allowPrivate {
		return ip != nil
	}
	return d.families.WithDefaults().Allows(ip)
}

// dhtNode 是路由表里的一个节点。
type dhtNode struct {
	// addr host:port，IPv6 形如 [2001:db8::1]:6881
	addr string
}

// Lookup 迭代查询 DHT，返回观测到的对等端地址（去重后按地址排序）。
// 至少有一个节点应答就算成功；全部节点无响应才返回错误。
func (d *dhtProber) Lookup(ctx context.Context, infoHash string) ([]string, error) {
	raw, err := decodeInfoHash(infoHash)
	if err != nil {
		return nil, err
	}
	if len(d.nodes) == 0 {
		return nil, errors.New("未配置 DHT 引导节点")
	}
	timeout := d.timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	// 迭代查询的整体预算：约等于三轮单节点超时，最多 15 秒
	budget := 3 * timeout
	if budget > 15*time.Second {
		budget = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	// 引导节点可能是域名，解析成具体地址后按协议族过滤；
	// 也要兼容直接写 [2001:db8::1]:6881 这类 IPv6 字面量。
	bootstrap := d.resolveNodes(ctx)
	if len(bootstrap) == 0 {
		return nil, fmt.Errorf("DHT 引导节点没有可用的 %s 地址", d.families.WithDefaults().String())
	}
	queue := make([]dhtNode, 0, dhtMaxQueue)
	seen := make(map[string]bool, len(bootstrap))
	for _, addr := range bootstrap {
		if addr = strings.TrimSpace(addr); addr != "" && !seen[addr] {
			seen[addr] = true
			queue = append(queue, dhtNode{addr: addr})
		}
	}
	peers := make(map[string]bool)
	answered := false
	queried := 0

	for len(queue) > 0 && queried < dhtMaxQueries && ctx.Err() == nil {
		wave := queue
		if len(wave) > dhtWaveSize {
			wave = wave[:dhtWaveSize]
		}
		queue = queue[len(wave):]

		type waveResult struct {
			peers []string
			nodes []dhtNode
			err   error
		}
		results := make([]waveResult, len(wave))
		var wg sync.WaitGroup
		for i, node := range wave {
			wg.Add(1)
			go func(i int, addr string) {
				defer wg.Done()
				res := d.queryNode(ctx, addr, raw)
				results[i] = waveResult{peers: res.peers, nodes: res.nodes, err: res.err}
			}(i, node.addr)
			queried++
		}
		wg.Wait()

		for _, res := range results {
			if res.err != nil {
				continue
			}
			answered = true
			for _, p := range res.peers {
				peers[p] = true
			}
			for _, n := range res.nodes {
				if seen[n.addr] || len(queue) >= dhtMaxQueue {
					continue
				}
				seen[n.addr] = true
				queue = append(queue, n)
			}
		}
	}

	if !answered {
		return nil, fmt.Errorf("DHT 节点均无响应（已询问 %d 个节点）", queried)
	}
	out := make([]string, 0, len(peers))
	for p := range peers {
		out = append(out, p)
	}
	sort.Strings(out)
	return out, nil
}

// resolveNodes 把引导节点列表展开成可用的 host:port 地址。
// 域名会解析出全部 A/AAAA 记录，按协议族过滤；IPv6 地址优先排在前面。
func (d *dhtProber) resolveNodes(ctx context.Context) []string {
	fam := d.families.WithDefaults()
	var v6, v4 []string
	seen := make(map[string]bool)
	add := func(addr string, ip net.IP) {
		if addr == "" || seen[addr] {
			return
		}
		// 引导节点来自配置，可信；这里只按协议族过滤，
		// 公网/内网判断只用于报文里带回来的节点，防止被打进本机或局域网。
		if ip != nil && !fam.allowsFamily(ip) {
			return
		}
		seen[addr] = true
		if ip != nil && ip.To4() == nil {
			v6 = append(v6, addr)
			return
		}
		v4 = append(v4, addr)
	}

	for _, entry := range d.nodes {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		host, port, err := net.SplitHostPort(entry)
		if err != nil {
			// 没有端口的写法按 6881 处理
			host, port = entry, "6881"
		}
		host = strings.Trim(host, "[]")
		if ip := net.ParseIP(host); ip != nil {
			add(net.JoinHostPort(ip.String(), port), ip)
			continue
		}
		// 域名：解析全部地址，两族都要（除非策略禁用了其中一族）
		resolveCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		ips, err := net.DefaultResolver.LookupIPAddr(resolveCtx, host)
		cancel()
		if err != nil {
			continue
		}
		for _, item := range ips {
			ip := item.IP
			if ip.To4() != nil && !fam.IPv4 {
				continue
			}
			if ip.To4() == nil && !fam.IPv6 {
				continue
			}
			add(net.JoinHostPort(ip.String(), port), ip)
		}
	}
	return append(v6, v4...)
}

// Peers 返回 DHT 观测到的对等端数量。
// 节点应答了但没有 peer 时返回 0（明确观测到"没人"），与不可用严格区分。
func (d *dhtProber) Peers(ctx context.Context, infoHash string) (int, error) {
	peers, err := d.Lookup(ctx, infoHash)
	if err != nil {
		return 0, err
	}
	return len(peers), nil
}

// LookupPeers 迭代查询 DHT 并返回观测到的对等端地址，供元数据抓取复用同一套查询逻辑。
// families 为零值时两族都尝试。
func LookupPeers(ctx context.Context, nodes []string, timeout time.Duration, families Family, infoHash string) ([]string, error) {
	prober := newDHTProber(nodes, timeout)
	prober.families = families.WithDefaults()
	return prober.Lookup(ctx, infoHash)
}

// dhtResponse 是一次 get_peers 的解析结果。
type dhtResponse struct {
	// peers 紧凑格式的 peer 地址
	peers []string
	// nodes 邻接节点
	nodes []dhtNode
	// err 本次查询失败的原因
	err error
}

// queryNode 向单个 DHT 节点发送 get_peers 查询并解析响应。
func (d *dhtProber) queryNode(ctx context.Context, addr string, raw []byte) dhtResponse {
	tx, err := randomBytes(2)
	if err != nil {
		return dhtResponse{err: err}
	}
	nodeID, err := randomBytes(20)
	if err != nil {
		return dhtResponse{err: err}
	}
	query := bencode.NewDict(map[string]bencode.Value{
		"t": bencode.NewBytes(tx),
		"y": bencode.NewString("q"),
		"q": bencode.NewString("get_peers"),
		"a": bencode.NewDict(map[string]bencode.Value{
			"id":        bencode.NewBytes(nodeID),
			"info_hash": bencode.NewBytes(raw),
		}),
	})
	payload, err := bencode.Encode(query)
	if err != nil {
		return dhtResponse{err: fmt.Errorf("编码 get_peers 查询失败: %w", err)}
	}

	timeout := d.timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	// 目标地址的协议族决定拨号网络：v6 字面量必须走 udp6，否则会被解析成 IPv4
	network := "udp"
	if host, _, err := net.SplitHostPort(addr); err == nil {
		if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
			network = d.families.WithDefaults().network("udp", ip)
		}
	}
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, network, addr)
	if err != nil {
		return dhtResponse{err: fmt.Errorf("连接 DHT 节点 %s 失败: %w", addr, err)}
	}
	defer func() { _ = conn.Close() }()
	stop := closeOnCancel(ctx, conn)
	defer stop()

	deadline := time.Now().Add(timeout)
	if cd, ok := ctx.Deadline(); ok && cd.Before(deadline) {
		deadline = cd
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return dhtResponse{err: fmt.Errorf("设置 DHT 超时失败: %w", err)}
	}
	if _, err := conn.Write(payload); err != nil {
		return dhtResponse{err: fmt.Errorf("发送 get_peers 查询失败: %w", err)}
	}
	buf := make([]byte, 8192)
	n, err := conn.Read(buf)
	if err != nil {
		var netErr net.Error
		if ctx.Err() != nil || (errors.As(err, &netErr) && netErr.Timeout()) {
			return dhtResponse{err: fmt.Errorf("DHT 节点 %s 响应超时", addr)}
		}
		return dhtResponse{err: fmt.Errorf("读取 DHT 响应失败: %w", err)}
	}
	res, err := parseDHTResponse(buf[:n], tx, d.allows)
	if err != nil {
		return dhtResponse{err: err}
	}
	return res
}

// parseDHTResponse 解析 get_peers 的响应。
// values 是 peer 列表（IPv4 每项 6 字节、IPv6 每项 18 字节），
// nodes 是 IPv4 邻接节点，nodes6 是 IPv6 邻接节点。
func parseDHTResponse(payload []byte, tx []byte, allow func(net.IP) bool) (dhtResponse, error) {
	var out dhtResponse
	root, err := bencode.Decode(payload)
	if err != nil {
		return out, fmt.Errorf("DHT 响应不是合法 bencode: %w", err)
	}
	if got, ok := bencode.Bytes(root, "t"); ok && !bytes.Equal(got, tx) {
		return out, fmt.Errorf("DHT 响应 transaction id 不匹配: 期望 %x 收到 %x", tx, got)
	}
	kind, _ := bencode.String(root, "y")
	switch kind {
	case "r":
		r, ok := bencode.Dict(root, "r")
		if !ok {
			return out, fmt.Errorf("DHT 响应缺少 r 字段")
		}
		if values, ok := bencode.List(r, "values"); ok {
			out.peers = compactPeerAddrs(values, allow)
		}
		if nodes, ok := bencode.Bytes(r, "nodes"); ok {
			out.nodes = compactNodes(nodes, dhtNodeEntryV4, allow)
		}
		if nodes6, ok := bencode.Bytes(r, "nodes6"); ok {
			out.nodes = append(out.nodes, compactNodes(nodes6, dhtNodeEntryV6, allow)...)
		}
		return out, nil
	case "e":
		if list, ok := bencode.List(root, "e"); ok && len(list) == 2 {
			if msg, ok := list[1].Bytes(); ok {
				return out, fmt.Errorf("DHT 返回错误: %s", msg)
			}
		}
		return out, fmt.Errorf("DHT 返回错误")
	default:
		return out, fmt.Errorf("未知的 DHT 响应类型 %q", kind)
	}
}

// compactPeerAddrs 把紧凑格式的 peer 列表转成 host:port。
// IPv4 每项 6 字节，IPv6 每项 18 字节，按长度区分。
func compactPeerAddrs(values []bencode.Value, allow func(net.IP) bool) []string {
	var out []string
	for _, v := range values {
		b, ok := v.Bytes()
		if !ok {
			continue
		}
		var ip net.IP
		switch len(b) {
		case 6:
			ip = net.IPv4(b[0], b[1], b[2], b[3]).To4()
		case dhtPeerEntryV6:
			ip = append(net.IP(nil), b[:16]...)
		default:
			continue
		}
		port := int(b[len(b)-2])<<8 | int(b[len(b)-1])
		if port == 0 || !allow(ip) {
			continue
		}
		out = append(out, net.JoinHostPort(ip.String(), fmt.Sprintf("%d", port)))
	}
	return out
}

// compactNodes 解析紧凑节点串，entrySize 为 26 时是 IPv4 节点、38 时是 IPv6 节点。
func compactNodes(raw []byte, entrySize int, allow func(net.IP) bool) []dhtNode {
	var out []dhtNode
	for pos := 0; pos+entrySize <= len(raw); pos += entrySize {
		var ip net.IP
		if entrySize == dhtNodeEntryV6 {
			ip = append(net.IP(nil), raw[pos+20:pos+36]...)
		} else {
			ip = net.IPv4(raw[pos+20], raw[pos+21], raw[pos+22], raw[pos+23]).To4()
		}
		tail := raw[pos+entrySize-2 : pos+entrySize]
		port := int(tail[0])<<8 | int(tail[1])
		if port == 0 || !allow(ip) {
			continue
		}
		out = append(out, dhtNode{addr: net.JoinHostPort(ip.String(), fmt.Sprintf("%d", port))})
	}
	return out
}

// isPublicPeerIP 保留给旧调用方：等价于两族策略下的公网判断。
func isPublicPeerIP(ip net.IP) bool {
	return BothFamilies().Allows(ip)
}
