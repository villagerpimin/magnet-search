// Package metadata 通过 BEP 9（ut_metadata）从 DHT 找到的对等端抓取种子元数据。
//
// 磁力链接里只有 info hash，没有文件名与文件列表。公共 .torrent 缓存站只覆盖一部分
// 资源，因此这里直接连上正在做种的 peer，用扩展协议把 info 字典拉回来：
// 拿到之后既能展示文件列表，也能按文件类型分组统计。
package metadata

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/pigzhu/magnet-search/internal/liveness"
	"github.com/pigzhu/magnet-search/internal/liveness/bencode"
)

// 扩展协议相关常量。
const (
	// blockSize 是 ut_metadata 单块的大小，BEP 9 规定为 16 KiB
	blockSize = 16 << 10
	// maxMetadataSize 是允许的最大元数据长度，正常种子远小于它
	maxMetadataSize = 8 << 20
	// maxMessageSize 是单条 peer 报文的长度上限，防止对端拿超大长度拖垮内存
	maxMessageSize = 4 << 20
	// extensionID 是 BEP 10 扩展消息的消息号
	extensionID = 20
	// ownMetadataID 是本地给 ut_metadata 分配的扩展号，对端往我们这边发时用它
	ownMetadataID = 1
	// handshakeLen 是 BitTorrent 握手的固定长度
	handshakeLen = 68
)

// 默认参数。
const (
	// defaultOverallTimeout 是整次抓取的总预算
	defaultOverallTimeout = 25 * time.Second
	// defaultPeerTimeout 是对单个 peer 的预算
	defaultPeerTimeout = 6 * time.Second
	// defaultMaxPeers 是一次抓取最多尝试多少个 peer
	defaultMaxPeers = 16
	// defaultConcurrency 是同时在连的 peer 数
	defaultConcurrency = 4
)

// Config 是元数据抓取的配置。
type Config struct {
	// Nodes DHT 引导节点，格式 host:port
	Nodes []string
	// OverallTimeout 整次抓取的总预算，0 表示使用默认值
	OverallTimeout time.Duration
	// PeerTimeout 单个 peer 的预算，0 表示使用默认值
	PeerTimeout time.Duration
	// MaxPeers 最多尝试多少个 peer，0 表示使用默认值
	MaxPeers int
	// Families 允许使用的 IP 协议族，零值表示两族都尝试。
	// IPv4 出口被拦截时只查 IPv6，避免在必然超时的 v4 地址上浪费预算。
	Families liveness.Family
}

// Fetch 抓取 info hash 对应的 info 字典原始字节。
// 找到的每个 peer 都会校验 SHA1，只有与 info hash 一致的结果才会返回。
func Fetch(ctx context.Context, cfg Config, infoHash string) ([]byte, error) {
	hash, ok := normalize(infoHash)
	if !ok {
		return nil, fmt.Errorf("info hash 非法: %s", infoHash)
	}
	if len(cfg.Nodes) == 0 {
		cfg.Nodes = liveness.DefaultDHTNodes
	}
	overall := cfg.OverallTimeout
	if overall <= 0 {
		overall = defaultOverallTimeout
	}
	peerTimeout := cfg.PeerTimeout
	if peerTimeout <= 0 {
		peerTimeout = defaultPeerTimeout
	}
	maxPeers := cfg.MaxPeers
	if maxPeers <= 0 {
		maxPeers = defaultMaxPeers
	}

	lookupCtx, cancel := context.WithTimeout(ctx, overall/2)
	peers, err := liveness.LookupPeers(lookupCtx, cfg.Nodes, peerTimeout, cfg.Families, infoHash)
	cancel()
	if err != nil {
		return nil, err
	}
	if len(peers) == 0 {
		return nil, errors.New("DHT 中没有找到正在做种的 peer")
	}
	if len(peers) > maxPeers {
		peers = peers[:maxPeers]
	}

	ctx, cancel = context.WithTimeout(ctx, overall)
	defer cancel()

	// 多个 peer 并发尝试，谁先拿到合法元数据就用谁的结果
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	results := make(chan []byte, len(peers))
	sem := make(chan struct{}, defaultConcurrency)
	var wg sync.WaitGroup
	for _, addr := range peers {
		wg.Add(1)
		go func(addr string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			raw, err := fetchFromPeer(ctx, addr, hash, peerTimeout)
			if err != nil {
				return
			}
			select {
			case results <- raw:
			case <-ctx.Done():
			}
		}(addr)
	}
	go func() {
		wg.Wait()
		close(results)
	}()

	select {
	case raw, ok := <-results:
		if ok && len(raw) > 0 {
			return raw, nil
		}
		return nil, errors.New("所有 peer 都未能提供元数据")
	case <-ctx.Done():
		return nil, fmt.Errorf("抓取元数据超时: %w", ctx.Err())
	}
}

// fetchFromPeer 连上一个 peer 并用 ut_metadata 拉回完整的 info 字典。
func fetchFromPeer(ctx context.Context, addr string, hash []byte, timeout time.Duration) ([]byte, error) {
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("连接 peer %s 失败: %w", addr, err)
	}
	defer func() { _ = conn.Close() }()

	deadline := time.Now().Add(timeout)
	if cd, ok := ctx.Deadline(); ok && cd.Before(deadline) {
		deadline = cd
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, fmt.Errorf("设置超时失败: %w", err)
	}
	// ctx 取消时不要把整个抓取卡在读写上
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stop:
		}
	}()

	if err := doHandshake(conn, hash); err != nil {
		return nil, err
	}
	if err := sendExtensionHandshake(conn); err != nil {
		return nil, err
	}

	// 等对端的扩展握手，拿到它的 ut_metadata 扩展号与元数据长度
	theirID, size, err := readExtensionHandshake(conn)
	if err != nil {
		return nil, err
	}
	if size <= 0 || size > maxMetadataSize {
		return nil, fmt.Errorf("peer 报告的元数据长度不合法: %d", size)
	}

	data := make([]byte, 0, size)
	pieces := (size + blockSize - 1) / blockSize
	for i := 0; i < pieces; i++ {
		piece, err := requestPiece(conn, theirID, i)
		if err != nil {
			return nil, err
		}
		data = append(data, piece...)
		if len(data) >= size {
			break
		}
	}
	if len(data) < size {
		return nil, fmt.Errorf("元数据不完整: 收到 %d / %d 字节", len(data), size)
	}
	data = data[:size]

	sum := sha1.Sum(data)
	if !bytes.Equal(sum[:], hash) {
		return nil, errors.New("元数据哈希校验失败")
	}
	return data, nil
}

// doHandshake 完成 BitTorrent 握手，并要求对端支持扩展协议。
func doHandshake(conn net.Conn, hash []byte) error {
	buf := make([]byte, handshakeLen)
	buf[0] = 19
	copy(buf[1:20], "BitTorrent protocol")
	// reserved[5] 的 0x10 位表示支持 BEP 10 扩展协议
	buf[25] |= 0x10
	copy(buf[28:48], hash)
	peerID := make([]byte, 20)
	if _, err := rand.Read(peerID); err != nil {
		return fmt.Errorf("生成 peer id 失败: %w", err)
	}
	copy(peerID, "-MS0001-")
	copy(buf[48:68], peerID)
	if _, err := conn.Write(buf); err != nil {
		return fmt.Errorf("发送握手失败: %w", err)
	}

	resp := make([]byte, handshakeLen)
	if _, err := io.ReadFull(conn, resp); err != nil {
		return fmt.Errorf("读取握手失败: %w", err)
	}
	if resp[0] != 19 || !bytes.Equal(resp[1:20], []byte("BitTorrent protocol")) {
		return errors.New("对端不是 BitTorrent peer")
	}
	if !bytes.Equal(resp[28:48], hash) {
		return errors.New("对端返回的 info hash 不匹配")
	}
	if resp[25]&0x10 == 0 {
		return errors.New("对端不支持扩展协议")
	}
	return nil
}

// sendExtensionHandshake 发出本地的扩展握手，声明支持 ut_metadata。
func sendExtensionHandshake(conn net.Conn) error {
	payload, err := bencode.Encode(bencode.NewDict(map[string]bencode.Value{
		"m": bencode.NewDict(map[string]bencode.Value{
			"ut_metadata": bencode.NewInt(ownMetadataID),
		}),
	}))
	if err != nil {
		return fmt.Errorf("编码扩展握手失败: %w", err)
	}
	return writeExtended(conn, 0, payload)
}

// readExtensionHandshake 读取对端扩展握手，返回它的 ut_metadata 扩展号与元数据长度。
func readExtensionHandshake(conn net.Conn) (byte, int, error) {
	for i := 0; i < 8; i++ {
		msgID, payload, err := readMessage(conn)
		if err != nil {
			return 0, 0, err
		}
		if msgID != extensionID || len(payload) == 0 {
			continue
		}
		extID := payload[0]
		body := payload[1:]
		if extID != 0 {
			// 对端在我们发完握手前就先回了数据，先丢掉
			continue
		}
		dict, err := bencode.Decode(body)
		if err != nil {
			return 0, 0, fmt.Errorf("扩展握手格式非法: %w", err)
		}
		m, ok := bencode.Dict(dict, "m")
		if !ok {
			return 0, 0, errors.New("对端扩展握手缺少 m 字段")
		}
		id, ok := bencode.Int(m, "ut_metadata")
		if !ok || id <= 0 || id > 255 {
			return 0, 0, errors.New("对端不支持 ut_metadata")
		}
		size, ok := bencode.Int(dict, "metadata_size")
		if !ok {
			return 0, 0, errors.New("对端未报告 metadata_size")
		}
		if size <= 0 || size > maxMetadataSize {
			return 0, 0, fmt.Errorf("peer 报告的元数据长度不合法: %d", size)
		}
		return byte(id), int(size), nil
	}
	return 0, 0, errors.New("对端没有回应扩展握手")
}

// requestPiece 请求第 i 块元数据并返回其内容。
func requestPiece(conn net.Conn, theirID byte, index int) ([]byte, error) {
	payload, err := bencode.Encode(bencode.NewDict(map[string]bencode.Value{
		"msg_type": bencode.NewInt(0),
		"piece":    bencode.NewInt(int64(index)),
	}))
	if err != nil {
		return nil, fmt.Errorf("编码元数据请求失败: %w", err)
	}
	if err := writeExtended(conn, theirID, payload); err != nil {
		return nil, err
	}
	for i := 0; i < 16; i++ {
		msgID, data, err := readMessage(conn)
		if err != nil {
			return nil, err
		}
		if msgID != extensionID || len(data) == 0 {
			continue
		}
		// 对端发来的扩展消息用的是我们声明的扩展号
		if data[0] != ownMetadataID {
			continue
		}
		header, consumed, err := bencode.DecodePrefix(data[1:])
		if err != nil {
			return nil, fmt.Errorf("元数据报文头非法: %w", err)
		}
		msgType, _ := bencode.Int(header, "msg_type")
		switch msgType {
		case 1:
			piece, _ := bencode.Int(header, "piece")
			if int(piece) != index {
				continue
			}
			return data[1+consumed:], nil
		case 2:
			return nil, errors.New("对端拒绝提供元数据")
		default:
			continue
		}
	}
	return nil, errors.New("等不到元数据分块")
}

// writeExtended 发送一条扩展协议消息。
func writeExtended(conn net.Conn, extID byte, payload []byte) error {
	buf := make([]byte, 6+len(payload))
	length := uint32(2 + len(payload))
	buf[0] = byte(length >> 24)
	buf[1] = byte(length >> 16)
	buf[2] = byte(length >> 8)
	buf[3] = byte(length)
	buf[4] = extensionID
	buf[5] = extID
	copy(buf[6:], payload)
	if _, err := conn.Write(buf); err != nil {
		return fmt.Errorf("发送扩展消息失败: %w", err)
	}
	return nil
}

// readMessage 读取一条 peer 报文，返回消息号与载荷（不含 4 字节长度前缀与消息号）。
func readMessage(conn net.Conn) (byte, []byte, error) {
	var head [4]byte
	if _, err := io.ReadFull(conn, head[:]); err != nil {
		return 0, nil, fmt.Errorf("读取报文长度失败: %w", err)
	}
	length := int(head[0])<<24 | int(head[1])<<16 | int(head[2])<<8 | int(head[3])
	if length == 0 {
		return 0, nil, nil // keep-alive
	}
	if length < 0 || length > maxMessageSize {
		return 0, nil, fmt.Errorf("报文长度不合法: %d", length)
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(conn, buf); err != nil {
		return 0, nil, fmt.Errorf("读取报文失败: %w", err)
	}
	return buf[0], buf[1:], nil
}

// normalize 把 info hash 归一化成 20 字节原始哈希。
func normalize(infoHash string) ([]byte, bool) {
	raw, err := hex.DecodeString(infoHash)
	if err != nil || len(raw) != 20 {
		return nil, false
	}
	return raw, true
}
