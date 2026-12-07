package magnet

import "testing"

// TestParseSize 校验常见大小写法的解析，包括二进制单位（MiB/GiB）。
func TestParseSize(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"7.04 MiB", 7381975},
		{"70.15 MiB", 73557606},
		{"1.5 GB", 1610612736},
		{"2 GiB", 2147483648},
		{"1024 KiB", 1048576},
		{"1 TB", 1099511627776},
		{"512 B", 512},
		{"", 0},
		{"不知道", 0},
	}
	for _, tc := range cases {
		if got := ParseSize(tc.in); got != tc.want {
			t.Errorf("ParseSize(%q) = %d，期望 %d", tc.in, got, tc.want)
		}
	}
}

// TestInfoHashFromMagnet 校验 hex 与 base32 两种哈希形式都能解析。
func TestInfoHashFromMagnet(t *testing.T) {
	hexCase := "magnet:?xt=urn:btih:E1FC140A6391357FA1CF08DDB70274F9C05EB88B&dn=x"
	got, ok := InfoHashFromMagnet(hexCase)
	if !ok || got != "e1fc140a6391357fa1cf08ddb70274f9c05eb88b" {
		t.Fatalf("hex 哈希解析失败: %q %v", got, ok)
	}
	b32Case := "magnet:?xt=urn:btih:PDJTN7UDSTJTYMLDI7FWSWCVSAUEFDZA&dn=y"
	got, ok = InfoHashFromMagnet(b32Case)
	if !ok || got != "78d336fe8394d33c316347cb6958559028428f20" {
		t.Fatalf("base32 哈希解析失败: %q %v", got, ok)
	}
	if _, ok := InfoHashFromMagnet("magnet:?dn=no-hash"); ok {
		t.Fatal("没有 btih 时不应解析成功")
	}
}
