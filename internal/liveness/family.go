package liveness

import "net"

// Family 描述允许使用的 IP 协议族。
// 零值表示"未指定"，按两族都允许处理——这样旧配置与旧调用方不需要改动。
type Family struct {
	// IPv4 允许 IPv4
	IPv4 bool
	// IPv6 允许 IPv6
	IPv6 bool
}

// BothFamilies 返回同时允许 IPv4 与 IPv6 的策略。
func BothFamilies() Family {
	return Family{IPv4: true, IPv6: true}
}

// IPv6Only 返回只允许 IPv6 的策略，用于 IPv4 出口被拦截的网络。
func IPv6Only() Family {
	return Family{IPv6: true}
}

// IPv4Only 返回只允许 IPv4 的策略。
func IPv4Only() Family {
	return Family{IPv4: true}
}

// IsZero 判断是否未指定协议族。
func (f Family) IsZero() bool {
	return !f.IPv4 && !f.IPv6
}

// WithDefaults 把未指定的策略补成两族都允许。
func (f Family) WithDefaults() Family {
	if f.IsZero() {
		return BothFamilies()
	}
	return f
}

// String 返回可读描述，用于日志与探测原因。
func (f Family) String() string {
	switch f.WithDefaults() {
	case IPv4Only():
		return "IPv4"
	case IPv6Only():
		return "IPv6"
	default:
		return "IPv4+IPv6"
	}
}

// Allows 判断地址是否可以用于探测：既要协议族被允许，也要是公网地址。
func (f Family) Allows(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		if !f.WithDefaults().IPv4 {
			return false
		}
		return isPublicIPv4(v4)
	}
	if !f.WithDefaults().IPv6 {
		return false
	}
	return isPublicIPv6(ip)
}

// allowsFamily 只判断协议族是否被允许，不要求是公网地址。
// tracker 可能部署在内网，判断公网与否是 DHT 节点专用的规则。
func (f Family) allowsFamily(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.To4() != nil {
		return f.WithDefaults().IPv4
	}
	return f.WithDefaults().IPv6
}

// AllowsLiteral 判断 host:port 形式的地址是否可以用于探测。
func (f Family) AllowsLiteral(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return true
	}
	return f.Allows(ip)
}

// network 返回拨号时使用的网络名：v4 用 udp4/tcp4，v6 用 udp6/tcp6。
func (f Family) network(proto string, ip net.IP) string {
	if ip != nil && ip.To4() == nil {
		return proto + "6"
	}
	return proto + "4"
}

// isPublicIPv4 过滤回环、内网、链路本地与组播地址。
// 紧凑节点串来自不可信的公网报文，把内网地址打进队列会让探测打到本机或局域网。
func isPublicIPv4(ip net.IP) bool {
	if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() || ip.IsMulticast() {
		return false
	}
	return true
}

// isPublicIPv6 过滤回环、未指定、链路本地、ULA（fc00::/7）与组播地址，
// 并拒绝 IPv4 映射地址（::ffff:a.b.c.d），它们应由 IPv4 分支处理。
func isPublicIPv6(ip net.IP) bool {
	if ip == nil || len(ip) != net.IPv6len {
		return false
	}
	if ip.To4() != nil {
		// IPv4 映射地址按 IPv4 规则处理，不走 IPv6 通道
		return false
	}
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsMulticast() {
		return false
	}
	// fc00::/7 是唯一本地地址（ULA），不能在公网路由
	if len(ip) >= 1 && ip[0]&0xfe == 0xfc {
		return false
	}
	return true
}
