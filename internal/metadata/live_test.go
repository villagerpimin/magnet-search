package metadata

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"os"
	"testing"
	"time"
)

// TestLiveFetch 在真实网络上验证 DHT 查找 + ut_metadata 抓取。
// 默认跳过，设置 MS_LIVE=1 才跑；哈希可以换成任何一个当前有做种的资源。
func TestLiveFetch(t *testing.T) {
	if os.Getenv("MS_LIVE") != "1" {
		t.Skip("设置 MS_LIVE=1 才访问真实 DHT 与 peer")
	}
	hash := "5d1126c950275039b9a045ef90bec663d39c3af5"
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	raw, err := Fetch(ctx, Config{}, hash)
	if err != nil {
		t.Fatalf("抓取失败: %v", err)
	}
	sum := sha1.Sum(raw)
	if got := hex.EncodeToString(sum[:]); got != hash {
		t.Fatalf("哈希不匹配: %s", got)
	}
	if len(raw) < 100 {
		t.Fatalf("元数据过短: %d 字节", len(raw))
	}
	t.Logf("抓到 %d 字节元数据", len(raw))
}
