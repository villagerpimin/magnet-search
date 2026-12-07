package app

import (
	"testing"

	"github.com/pigzhu/magnet-search/internal/aggregate"
	"github.com/pigzhu/magnet-search/internal/engine"
	"github.com/pigzhu/magnet-search/internal/model"
)

// TestProxyChainScope 校验代理链的顺序随作用范围变化。
func TestProxyChainScope(t *testing.T) {
	proxy := []string{"http://127.0.0.1:7890"}
	overseas := engine.Spec{Name: "bt4g", Region: engine.RegionOverseas}
	any := engine.Spec{Name: "apibay", Region: engine.RegionAny}

	cases := []struct {
		name string
		spec engine.Spec
		opts Options
		want []string
	}{
		{
			name: "境外引擎默认优先走代理",
			spec: overseas,
			opts: Options{Proxy: proxy, ProxyScope: ProxyScopeRegion},
			want: []string{"http://127.0.0.1:7890", ""},
		},
		{
			name: "通用引擎默认优先直连",
			spec: any,
			opts: Options{Proxy: proxy, ProxyScope: ProxyScopeRegion},
			want: []string{"", "http://127.0.0.1:7890"},
		},
		{
			name: "全部引擎走代理时通用引擎也优先代理",
			spec: any,
			opts: Options{Proxy: proxy, ProxyScope: ProxyScopeAll},
			want: []string{"http://127.0.0.1:7890", ""},
		},
		{
			name: "按引擎指定的代理优先级最高",
			spec: any,
			opts: Options{
				Proxy:      proxy,
				ProxyScope: ProxyScopeRegion,
				ProxyEngine: map[string]string{
					"apibay": "http://127.0.0.1:1080",
				},
			},
			want: []string{"http://127.0.0.1:1080", "http://127.0.0.1:7890"},
		},
		{
			name: "没有配置代理时全程直连",
			spec: overseas,
			opts: Options{ProxyScope: ProxyScopeRegion},
			want: []string{""},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ProxyChain(c.spec, c.opts)
			if len(got) != len(c.want) {
				t.Fatalf("代理链 = %v，期望 %v", got, c.want)
			}
			for i := range got {
				if got[i] != c.want[i] {
					t.Errorf("代理链[%d] = %q，期望 %q（整条 %v）", i, got[i], c.want[i], got)
				}
			}
		})
	}
}

// TestCollectMagnetTrackers 校验从磁力链接收集 tracker：按协议分流、去重、限量。
func TestCollectMagnetTrackers(t *testing.T) {
	magnetURI := "magnet:?xt=urn:btih:e1fc140a6391357fa1cf08ddb70274f9c05eb88b" +
		"&tr=http%3A%2F%2Ftracker.example.com%3A80%2Fannounce" +
		"&tr=udp%3A%2F%2Ftracker.example.com%3A6969%2Fannounce" +
		"&tr=https%3A%2F%2Ftracker.example.org%2Fannounce" +
		"&tr=http%3A%2F%2Ftracker.example.com%3A80%2Fannounce"
	cands := []aggregate.Candidate{
		{Result: model.Result{MagnetURI: magnetURI}},
		{Result: model.Result{MagnetURI: "magnet:?xt=urn:btih:0000"}},
	}
	httpTrackers, udpTrackers := collectMagnetTrackers(cands, 8)
	wantHTTP := []string{"http://tracker.example.com:80/announce", "https://tracker.example.org/announce"}
	if len(httpTrackers) != len(wantHTTP) {
		t.Fatalf("HTTP tracker = %v，期望 %v", httpTrackers, wantHTTP)
	}
	for i := range wantHTTP {
		if httpTrackers[i] != wantHTTP[i] {
			t.Errorf("第 %d 个 HTTP tracker = %q，期望 %q", i, httpTrackers[i], wantHTTP[i])
		}
	}
	if len(udpTrackers) != 1 || udpTrackers[0] != "udp://tracker.example.com:6969/announce" {
		t.Errorf("UDP tracker = %v，期望一个 udp 地址", udpTrackers)
	}

	// 限量生效
	httpTrackers, _ = collectMagnetTrackers(cands, 1)
	if len(httpTrackers) != 1 {
		t.Errorf("限量后 HTTP tracker = %v，期望 1 个", httpTrackers)
	}
}

// TestAppendUnique 校验去重与空值过滤。
func TestAppendUnique(t *testing.T) {
	got := appendUnique([]string{"a", "", "b"}, []string{"b", "c", "a"})
	want := []string{"a", "b", "c"}
	if len(got) != len(want) {
		t.Fatalf("结果 = %v，期望 %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("第 %d 项 = %q，期望 %q", i, got[i], want[i])
		}
	}
}
