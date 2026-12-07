package metadata

import (
	"bytes"
	"context"
	"crypto/sha1"
	"net"
	"testing"
	"time"

	"github.com/pigzhu/magnet-search/internal/liveness/bencode"
)

// testInfoDict 是一份合法的 info 字典，测试用它当作要抓取的元数据。
var testInfoDict = []byte("d6:lengthi12345e4:name9:test.file12:piece lengthi16384e6:pieces20:12345678901234567890e")

// startMockPeer 启动一个实现 BEP 9 的 peer，按请求返回 infoDict 的分块。
func startMockPeer(t *testing.T, infoDict []byte) string {
	t.Helper()
	return startMockPeerOn(t, "tcp4", "127.0.0.1:0", infoDict)
}

// startMockPeerOn 在指定网络与地址上启动 mock peer，供 IPv6 测试复用。
func startMockPeerOn(t *testing.T, network, address string, infoDict []byte) string {
	t.Helper()
	ln, err := net.Listen(network, address)
	if err != nil {
		if network == "tcp6" {
			t.Skipf("本机没有可用的 IPv6 回环: %v", err)
		}
		t.Fatalf("启动 mock peer 失败: %v", err)
	}
	if err != nil {
		t.Fatalf("启动 mock peer 失败: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	hash := sha1.Sum(infoDict)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

		// 读客户端握手
		hello := make([]byte, handshakeLen)
		if _, err := readFull(conn, hello); err != nil {
			return
		}
		// 回握手：同样声明支持扩展协议
		resp := make([]byte, handshakeLen)
		resp[0] = 19
		copy(resp[1:20], "BitTorrent protocol")
		resp[25] |= 0x10
		copy(resp[28:48], hash[:])
		copy(resp[48:68], []byte("-MOCK00-123456789012"))
		if _, err := conn.Write(resp); err != nil {
			return
		}

		// 等客户端的扩展握手，然后回自己的：ut_metadata 用扩展号 3
		for {
			msgID, payload, err := readMessage(conn)
			if err != nil {
				return
			}
			if msgID == extensionID && len(payload) > 0 && payload[0] == 0 {
				break
			}
		}
		own, err := bencode.Encode(bencode.NewDict(map[string]bencode.Value{
			"m": bencode.NewDict(map[string]bencode.Value{
				"ut_metadata": bencode.NewInt(3),
			}),
			"metadata_size": bencode.NewInt(int64(len(infoDict))),
		}))
		if err != nil {
			return
		}
		if err := writeExtended(conn, 0, own); err != nil {
			return
		}

		// 按请求分块返回
		for {
			msgID, payload, err := readMessage(conn)
			if err != nil {
				return
			}
			if msgID != extensionID || len(payload) < 2 || payload[0] != 3 {
				continue
			}
			req, err := bencode.Decode(payload[1:])
			if err != nil {
				return
			}
			index, _ := bencode.Int(req, "piece")
			start := int(index) * blockSize
			end := start + blockSize
			if start >= len(infoDict) {
				return
			}
			if end > len(infoDict) {
				end = len(infoDict)
			}
			header, err := bencode.Encode(bencode.NewDict(map[string]bencode.Value{
				"msg_type":   bencode.NewInt(1),
				"piece":      bencode.NewInt(index),
				"total_size": bencode.NewInt(int64(len(infoDict))),
			}))
			if err != nil {
				return
			}
			body := append(header, infoDict[start:end]...)
			if err := writeExtended(conn, ownMetadataID, body); err != nil {
				return
			}
		}
	}()
	return ln.Addr().String()
}

// readFull 读满 buf，供测试里读固定长度的握手。
func readFull(conn net.Conn, buf []byte) (int, error) {
	read := 0
	for read < len(buf) {
		n, err := conn.Read(buf[read:])
		if n > 0 {
			read += n
		}
		if err != nil {
			return read, err
		}
	}
	return read, nil
}

// TestFetchFromPeer 校验完整的 ut_metadata 抓取流程与哈希校验。
func TestFetchFromPeer(t *testing.T) {
	addr := startMockPeer(t, testInfoDict)
	sum := sha1.Sum(testInfoDict)

	raw, err := fetchFromPeer(context.Background(), addr, sum[:], 3*time.Second)
	if err != nil {
		t.Fatalf("抓取元数据失败: %v", err)
	}
	if !bytes.Equal(raw, testInfoDict) {
		t.Fatalf("元数据不一致:\n收到 %q\n期望 %q", raw, testInfoDict)
	}
}

// TestFetchFromPeerOverIPv6 校验通过 IPv6 地址也能完成同样的抓取。
func TestFetchFromPeerOverIPv6(t *testing.T) {
	addr := startMockPeerOn(t, "tcp6", "[::1]:0", testInfoDict)
	sum := sha1.Sum(testInfoDict)
	raw, err := fetchFromPeer(context.Background(), addr, sum[:], 3*time.Second)
	if err != nil {
		t.Fatalf("IPv6 抓取元数据失败: %v", err)
	}
	if !bytes.Equal(raw, testInfoDict) {
		t.Fatalf("元数据不一致: %q", raw)
	}
}

// TestFetchFromPeerRejectsWrongHash 校验哈希对不上时不会把结果当成正确元数据。
func TestFetchFromPeerRejectsWrongHash(t *testing.T) {
	addr := startMockPeer(t, testInfoDict)
	wrong := sha1.Sum([]byte("other"))
	// mock 按自己的哈希回握手，客户端握手阶段就会判定 info hash 不匹配
	_, err := fetchFromPeer(context.Background(), addr, wrong[:], 2*time.Second)
	if err == nil {
		t.Fatal("info hash 不匹配时应当报错")
	}
}

// TestFetchRejectsInvalidHash 校验非法 info hash 直接报错。
func TestFetchRejectsInvalidHash(t *testing.T) {
	if _, err := Fetch(context.Background(), Config{}, "不是哈希"); err == nil {
		t.Fatal("非法 info hash 应当报错")
	}
}

// TestWriteExtendedPrefix 校验扩展报文的长度前缀编码。
func TestWriteExtendedPrefix(t *testing.T) {
	left, right := net.Pipe()
	defer func() { _ = left.Close() }()
	defer func() { _ = right.Close() }()

	want := []byte("payload")
	go func() {
		_ = writeExtended(left, 7, want)
	}()
	msgID, payload, err := readMessage(right)
	if err != nil {
		t.Fatalf("读取扩展消息失败: %v", err)
	}
	if msgID != extensionID {
		t.Errorf("消息号 = %d，期望 %d", msgID, extensionID)
	}
	if len(payload) == 0 || payload[0] != 7 {
		t.Fatalf("扩展号不正确: %v", payload)
	}
	if !bytes.Equal(payload[1:], want) {
		t.Errorf("载荷 = %q，期望 %q", payload[1:], want)
	}
}
