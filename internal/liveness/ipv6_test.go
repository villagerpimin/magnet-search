package liveness

import (
	"context"
	"encoding/binary"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/pigzhu/magnet-search/internal/liveness/bencode"
)

// startDHT6Mock 启动一个监听 IPv6 回环的模拟 DHT 节点。
// respond 收到查询报文后返回要回送的响应体，返回 nil 表示不回应。
func startDHT6Mock(t *testing.T, respond func(query []byte) []byte) string {
	t.Helper()
	conn, err := net.ListenPacket("udp6", "[::1]:0")
	if err != nil {
		t.Skipf("本机没有可用的 IPv6 回环: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	go func() {
		buf := make([]byte, 4096)
		n, addr, err := conn.ReadFrom(buf)
		if err != nil {
			return
		}
		payload := respond(buf[:n])
		if payload == nil {
			return
		}
		_, _ = conn.WriteTo(payload, addr)
	}()

	return conn.LocalAddr().String()
}

// compactPeer6 生成紧凑格式的 IPv6 peer：16 字节 IP + 2 字节端口。
func compactPeer6(ip net.IP, port uint16) []byte {
	out := make([]byte, dhtPeerEntryV6)
	copy(out[:16], ip.To16())
	binary.BigEndian.PutUint16(out[16:], port)
	return out
}

// compactNode6 生成一条 IPv6 紧凑节点信息：20 字节 id + 16 字节 IP + 2 字节端口。
func compactNode6(ip net.IP, port uint16) []byte {
	out := make([]byte, dhtNodeEntryV6)
	copy(out[20:36], ip.To16())
	binary.BigEndian.PutUint16(out[36:], port)
	return out
}

// TestDHTOverIPv6 校验 IPv6 通道：18 字节紧凑 peer 与 nodes6 都能解析，
// 迭代查询会沿 nodes6 指向的节点继续问。
func TestDHTOverIPv6(t *testing.T) {
	neighbor := startDHT6Mock(t, func(query []byte) []byte {
		return dhtReply(t, query, bencode.NewDict(map[string]bencode.Value{
			"id":    bencode.NewBytes(make([]byte, 20)),
			"token": bencode.NewBytes(make([]byte, 8)),
			"values": bencode.NewList([]bencode.Value{
				bencode.NewBytes(compactPeer6(net.ParseIP("2001:db8::1"), 6881)),
				bencode.NewBytes(compactPeer6(net.ParseIP("2001:db8::2"), 6882)),
			}),
		}))
	})
	host, port, err := net.SplitHostPort(neighbor)
	if err != nil {
		t.Fatalf("拆分 mock 地址失败: %v", err)
	}
	portNum, err := strconv.Atoi(port)
	if err != nil {
		t.Fatalf("解析 mock 端口失败: %v", err)
	}

	bootstrap := startDHT6Mock(t, func(query []byte) []byte {
		return dhtReply(t, query, bencode.NewDict(map[string]bencode.Value{
			"id":     bencode.NewBytes(make([]byte, 20)),
			"token":  bencode.NewBytes(make([]byte, 8)),
			"nodes6": bencode.NewBytes(compactNode6(net.ParseIP(host), uint16(portNum))),
		}))
	})

	prober := newDHTProber([]string{bootstrap}, 2*time.Second)
	prober.families = IPv6Only()
	prober.allowPrivate = true
	peers, err := prober.Peers(context.Background(), testInfoHash)
	if err != nil {
		t.Fatalf("IPv6 迭代查询失败: %v", err)
	}
	if peers != 2 {
		t.Fatalf("对等端数量 = %d，期望 2", peers)
	}
}

// TestDHTOverIPv6RejectsPrivatePeers 校验 ULA 与链路本地 peer 会被丢弃。
func TestDHTOverIPv6RejectsPrivatePeers(t *testing.T) {
	addr := startDHT6Mock(t, func(query []byte) []byte {
		return dhtReply(t, query, bencode.NewDict(map[string]bencode.Value{
			"id":    bencode.NewBytes(make([]byte, 20)),
			"token": bencode.NewBytes(make([]byte, 8)),
			"values": bencode.NewList([]bencode.Value{
				bencode.NewBytes(compactPeer6(net.ParseIP("fd00::1"), 6881)),
				bencode.NewBytes(compactPeer6(net.ParseIP("fe80::1"), 6882)),
			}),
		}))
	})
	prober := newDHTProber([]string{addr}, 2*time.Second)
	prober.families = IPv6Only()
	peers, err := prober.Peers(context.Background(), testInfoHash)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if peers != 0 {
		t.Fatalf("ULA 与链路本地 peer 应被过滤，实际计数 %d", peers)
	}
}

// TestDHTFamilyFilter 校验只允许 IPv6 时不会去问 IPv4 节点。
func TestDHTFamilyFilter(t *testing.T) {
	v4 := startDHTMock(t, func(query []byte) []byte {
		return dhtReply(t, query, bencode.NewDict(map[string]bencode.Value{
			"id":     bencode.NewBytes(make([]byte, 20)),
			"token":  bencode.NewBytes(make([]byte, 8)),
			"values": bencode.NewList([]bencode.Value{bencode.NewBytes(compactPeer(1, 6881))}),
		}))
	})
	prober := newDHTProber([]string{v4}, 500*time.Millisecond)
	prober.families = IPv6Only()
	if _, err := prober.Lookup(context.Background(), testInfoHash); err == nil {
		t.Fatal("只允许 IPv6 时不应把 IPv4 引导节点纳入查询")
	}
}

// TestUDPTrackerOverIPv6 校验 udp://[::1]:port 形式的 tracker 可以被探测。
func TestUDPTrackerOverIPv6(t *testing.T) {
	conn, err := net.ListenPacket("udp6", "[::1]:0")
	if err != nil {
		t.Skipf("本机没有可用的 IPv6 回环: %v", err)
	}
	defer func() { _ = conn.Close() }()
	go func() {
		buf := make([]byte, 2048)
		n, addr, err := conn.ReadFrom(buf)
		if err != nil || n < 16 {
			return
		}
		handshake := make([]byte, 16)
		binary.BigEndian.PutUint32(handshake[0:4], udpActionConnect)
		copy(handshake[4:8], buf[4:8])
		binary.BigEndian.PutUint64(handshake[8:16], 0x0102030405060708)
		if _, err := conn.WriteTo(handshake, addr); err != nil {
			return
		}
		n, addr, err = conn.ReadFrom(buf)
		if err != nil || n < 16 {
			return
		}
		reply := make([]byte, 20)
		binary.BigEndian.PutUint32(reply[0:4], udpActionScrapeResponse)
		copy(reply[4:8], buf[4:8])
		binary.BigEndian.PutUint32(reply[12:16], 7)  // leechers
		binary.BigEndian.PutUint32(reply[16:20], 13) // seeders
		_, _ = conn.WriteTo(reply, addr)
	}()

	tracker, err := newUDPTracker("udp://"+conn.LocalAddr().String()+"/announce", 2*time.Second)
	if err != nil {
		t.Fatalf("构造 IPv6 tracker 失败: %v", err)
	}
	tracker.families = IPv6Only()
	seeders, leechers, err := tracker.Scrape(context.Background(), testInfoHash)
	if err != nil {
		t.Fatalf("IPv6 UDP tracker 探测失败: %v", err)
	}
	if seeders != 13 || leechers != 7 {
		t.Fatalf("做种/下载 = %d/%d，期望 13/7", seeders, leechers)
	}
}
