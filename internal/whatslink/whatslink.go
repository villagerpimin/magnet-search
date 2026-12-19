// Package whatslink 对接 whatslink.info 的链接信息查询接口，用于获取磁力资源的预览图。
package whatslink

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

const (
	// Endpoint 是 whatslink.info 的查询接口地址。
	Endpoint = "https://whatslink.info/api/v1/link"
	// ImageBase 是预览图地址前缀，接口返回的截图地址指向这个主机。
	ImageBase = "https://whatslink.link/image/"
)

// ErrUnknown 表示 whatslink.info 没有这个磁力的信息。
// 它和网络失败区分开：未知资源短期内不必重试，请求失败可以稍后再试。
var ErrUnknown = errors.New("whatslink: 未知资源")

// Link 是 whatslink.info 返回的一条链接信息。
type Link struct {
	// Error 接口返回的错误说明，正常为空
	Error string `json:"error"`
	// Type 内容形态：FILE / FOLDER / UNKNOWN
	Type string `json:"type"`
	// FileType 内容类型：video / audio / image / archive / document 等
	FileType string `json:"file_type"`
	// Name 资源名称
	Name string `json:"name"`
	// Size 总大小（字节）
	Size int64 `json:"size"`
	// Count 包含的文件数
	Count int `json:"count"`
	// Screenshots 内容预览图，未知时为空
	Screenshots []Screenshot `json:"screenshots"`
}

// Screenshot 是一张预览图及其在视频里的时间位置。
type Screenshot struct {
	// Time 截图在视频内的位置（秒），接口拿不到时为 0
	Time int64 `json:"time"`
	// Screenshot 预览图地址，形如 https://whatslink.link/image/<id>
	Screenshot string `json:"screenshot"`
}

// QueryURL 构造查询地址。接口只认完整磁力链接：只传 info hash 会被当成普通 URL，
// 返回 type=UNKNOWN 的空结果，必须拼成 magnet:?xt=urn:btih:<hash> 再转义。
func QueryURL(endpoint, infoHash string) string {
	return endpoint + "?url=" + url.QueryEscape("magnet:?xt=urn:btih:"+infoHash)
}

// Parse 解析接口响应。JSON 非法或接口返回 error 字段时返回错误；
// type=UNKNOWN 不算解析失败，由调用方用 Known 判断。
func Parse(data []byte) (*Link, error) {
	var link Link
	if err := json.Unmarshal(data, &link); err != nil {
		return nil, fmt.Errorf("解析 whatslink 响应失败: %w", err)
	}
	if link.Error != "" {
		return nil, fmt.Errorf("whatslink: %s", link.Error)
	}
	return &link, nil
}

// Known 表示接口是否认识这个磁力。未知资源的响应里 name 就是 info hash、count 为 1，
// 没有任何可用信息，展示前必须排除。
func (l *Link) Known() bool {
	return l != nil && l.Type != "" && l.Type != "UNKNOWN"
}

// imageIDPattern 匹配预览图地址里的图片 ID：小写十六进制串，观察到的长度是 32 位，
// 放宽到 16–64 位以兼容格式变化，同时挡住路径与查询字符。
var imageIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{16,64}$`)

// ValidImageID 判断一个截图 ID 是否符合格式，用于在做服务端取图前校验参数。
func ValidImageID(id string) bool {
	return imageIDPattern.MatchString(id)
}

// ScreenshotID 从接口返回的截图地址里取出图片 ID。
// 只接受 whatslink.link / whatslink.info 的 https 地址，避免把服务端变成任意 URL 的代理。
func ScreenshotID(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	if host != "whatslink.link" && host != "whatslink.info" {
		return "", false
	}
	if !strings.HasPrefix(u.Path, "/image/") {
		return "", false
	}
	id := strings.TrimPrefix(u.Path, "/image/")
	if !ValidImageID(id) {
		return "", false
	}
	return id, true
}
