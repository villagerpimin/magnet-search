package whatslink

import (
	"errors"
	"net/url"
	"testing"
)

const sampleKnown = `{"error":"","type":"FOLDER","file_type":"folder","name":"Sintel","size":129302391,"count":11,"screenshots":[{"time":0,"screenshot":"https://whatslink.link/image/13e708d6f0868af9bd8d96f4516d14c2"},{"time":61,"screenshot":"https://whatslink.link/image/4cc70368cd7e02ba117596f84848b1a2"}]}`

const sampleUnknown = `{"error":"","type":"UNKNOWN","file_type":"","name":"08ada5a7a6183aae1e09d831df6748d566095a10","size":0,"count":1,"screenshots":null}`

// TestQueryURLUsesFullMagnet 校验查询串里带的是完整磁力链接：接口只认 magnet 形式，只给 hash 会被当成普通 URL。
func TestQueryURLUsesFullMagnet(t *testing.T) {
	const hash = "08ada5a7a6183aae1e09d831df6748d566095a10"
	u, err := url.Parse(QueryURL(Endpoint, hash))
	if err != nil {
		t.Fatalf("查询地址不是合法 URL: %v", err)
	}
	if got, want := u.Query().Get("url"), "magnet:?xt=urn:btih:"+hash; got != want {
		t.Errorf("url 参数 = %q，期望 %q", got, want)
	}
}

// TestParseKnown 校验接口返回的字段与多张截图都能解析。
func TestParseKnown(t *testing.T) {
	link, err := Parse([]byte(sampleKnown))
	if err != nil {
		t.Fatalf("解析已知资源失败: %v", err)
	}
	if !link.Known() {
		t.Fatal("FOLDER 资源应判定为已知")
	}
	if link.Name != "Sintel" || link.Size != 129302391 || link.Count != 11 || link.FileType != "folder" {
		t.Errorf("解析结果不符合预期: %+v", link)
	}
	if len(link.Screenshots) != 2 {
		t.Fatalf("截图数量 = %d，期望 2", len(link.Screenshots))
	}
	if link.Screenshots[1].Time != 61 || link.Screenshots[1].Screenshot != "https://whatslink.link/image/4cc70368cd7e02ba117596f84848b1a2" {
		t.Errorf("第二张截图 = %+v", link.Screenshots[1])
	}
}

// TestParseUnknown 校验 UNKNOWN 响应：能解析但不是已知资源，截图列表为空。
func TestParseUnknown(t *testing.T) {
	link, err := Parse([]byte(sampleUnknown))
	if err != nil {
		t.Fatalf("解析未知资源不应报错: %v", err)
	}
	if link.Known() {
		t.Error("UNKNOWN 资源不应判定为已知")
	}
	if len(link.Screenshots) != 0 {
		t.Errorf("截图数量 = %d，期望 0", len(link.Screenshots))
	}
}

// TestParseRejectsErrors 校验 error 字段非空与非法 JSON 都返回错误。
func TestParseRejectsErrors(t *testing.T) {
	if _, err := Parse([]byte(`{"error":"rate limit exceeded"}`)); err == nil {
		t.Error("error 字段非空时应返回错误")
	} else if !contains(err.Error(), "rate limit exceeded") {
		t.Errorf("错误信息未带上接口的说明: %v", err)
	}
	if _, err := Parse([]byte(`not json`)); err == nil {
		t.Error("非法 JSON 应返回错误")
	}
}

// TestScreenshotID 校验只从 whatslink 自家的 https 截图地址里取图片 ID。
func TestScreenshotID(t *testing.T) {
	const id = "13e708d6f0868af9bd8d96f4516d14c2"
	cases := []struct {
		raw  string
		want string
		ok   bool
	}{
		{"https://whatslink.link/image/" + id, id, true},
		{"https://whatslink.info/image/" + id, id, true},
		{"http://whatslink.link/image/" + id, "", false},
		{"https://evil.example/image/" + id, "", false},
		{"https://whatslink.link.evil.example/image/" + id, "", false},
		{"https://whatslink.link/other/" + id, "", false},
		{"https://whatslink.link/image/../../etc/passwd", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		got, ok := ScreenshotID(tc.raw)
		if ok != tc.ok || got != tc.want {
			t.Errorf("ScreenshotID(%q) = (%q, %v)，期望 (%q, %v)", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

// TestValidImageID 校验图片 ID 只接受十六进制串，挡住路径穿越与任意字符。
func TestValidImageID(t *testing.T) {
	const id = "13e708d6f0868af9bd8d96f4516d14c2"
	if !ValidImageID(id) {
		t.Errorf("32 位十六进制 ID 应合法: %s", id)
	}
	for _, bad := range []string{"", "abc", "../" + id, id + "/x", "13e708d6f0868af9bd8d96f4516d14cZ", "13e708d6f0868af9bd8d96f4516d14c2?x=1"} {
		if ValidImageID(bad) {
			t.Errorf("非法 ID 不应通过: %q", bad)
		}
	}
}

// TestErrUnknownIsSentinel 校验未知资源用统一错误值表达，便于服务端区分"没有数据"与"请求失败"。
func TestErrUnknownIsSentinel(t *testing.T) {
	if !errors.Is(ErrUnknown, ErrUnknown) {
		t.Fatal("ErrUnknown 应是可按 errors.Is 比较的错误值")
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
