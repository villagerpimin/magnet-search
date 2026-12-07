package liveness

import (
	"net"
	"testing"
)

// TestFamilyAllows 校验协议族策略：公网地址按族放行，私网/回环/ULA 一律拒绝。
func TestFamilyAllows(t *testing.T) {
	cases := []struct {
		name string
		fam  Family
		ip   string
		want bool
	}{
		{"双栈放行公网 IPv4", BothFamilies(), "8.8.8.8", true},
		{"双栈放行公网 IPv6", BothFamilies(), "2001:db8::1", true},
		{"仅 IPv6 拒绝 IPv4", IPv6Only(), "8.8.8.8", false},
		{"仅 IPv4 拒绝 IPv6", IPv4Only(), "2001:db8::1", false},
		{"拒绝回环 IPv4", BothFamilies(), "127.0.0.1", false},
		{"拒绝内网 IPv4", BothFamilies(), "192.168.1.1", false},
		{"拒绝回环 IPv6", BothFamilies(), "::1", false},
		{"拒绝链路本地 IPv6", BothFamilies(), "fe80::1", false},
		{"拒绝 ULA", BothFamilies(), "fd12:3456::1", false},
		{"拒绝组播 IPv6", BothFamilies(), "ff02::1", false},
		{"IPv4 映射地址按 IPv4 处理", BothFamilies(), "::ffff:8.8.8.8", true},
		{"仅 IPv6 拒绝 IPv4 映射地址", IPv6Only(), "::ffff:8.8.8.8", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ip := net.ParseIP(tc.ip)
			if ip == nil {
				t.Fatalf("测试地址非法: %s", tc.ip)
			}
			if got := tc.fam.Allows(ip); got != tc.want {
				t.Errorf("%s.Allows(%s) = %v，期望 %v", tc.fam.String(), tc.ip, got, tc.want)
			}
		})
	}
}

// TestFamilyAllowsFamily 校验只判断协议族、不判断公网（tracker 可能在内网）。
func TestFamilyAllowsFamily(t *testing.T) {
	if !IPv6Only().allowsFamily(net.ParseIP("fd00::1")) {
		t.Error("允许 IPv6 时应接受内网 IPv6 地址")
	}
	if IPv6Only().allowsFamily(net.ParseIP("192.168.1.1")) {
		t.Error("只允许 IPv6 时不应接受 IPv4 地址")
	}
	if IPv4Only().allowsFamily(net.ParseIP("2001:db8::1")) {
		t.Error("只允许 IPv4 时不应接受 IPv6 地址")
	}
}

// TestFamilyString 校验描述文本，并确认零值按双栈处理。
func TestFamilyString(t *testing.T) {
	cases := []struct {
		fam  Family
		want string
	}{
		{Family{}, "IPv4+IPv6"},
		{BothFamilies(), "IPv4+IPv6"},
		{IPv4Only(), "IPv4"},
		{IPv6Only(), "IPv6"},
	}
	for _, tc := range cases {
		if got := tc.fam.String(); got != tc.want {
			t.Errorf("%+v.String() = %q，期望 %q", tc.fam, got, tc.want)
		}
	}
	if !(Family{}).IsZero() {
		t.Error("零值应判定为未指定")
	}
	if IPv6Only().IsZero() {
		t.Error("IPv6Only 不是零值")
	}
	if got := (Family{}).WithDefaults(); !got.IPv4 || !got.IPv6 {
		t.Errorf("零值补默认后 = %+v，期望双栈", got)
	}
}

// TestFamilyNetwork 校验拨号网络名按地址族选择。
func TestFamilyNetwork(t *testing.T) {
	fam := BothFamilies()
	if got := fam.network("udp", net.ParseIP("8.8.8.8")); got != "udp4" {
		t.Errorf("IPv4 拨号网络 = %q，期望 udp4", got)
	}
	if got := fam.network("tcp", net.ParseIP("2001:db8::1")); got != "tcp6" {
		t.Errorf("IPv6 拨号网络 = %q，期望 tcp6", got)
	}
}
