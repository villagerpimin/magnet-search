package torrent

import (
	"path"
	"sort"
	"strings"
)

// Kind 是文件类型，用于把种子里的文件归类展示。
type Kind string

const (
	// KindVideo 视频
	KindVideo Kind = "video"
	// KindAudio 音频
	KindAudio Kind = "audio"
	// KindImage 图片
	KindImage Kind = "image"
	// KindArchive 压缩包与磁盘镜像
	KindArchive Kind = "archive"
	// KindText 文档、字幕与纯文本
	KindText Kind = "text"
	// KindSoftware 程序与安装包
	KindSoftware Kind = "software"
	// KindOther 未知类型
	KindOther Kind = "other"
)

// kindOrder 是分类的展示顺序：先看内容，再看附属文件。
var kindOrder = []Kind{
	KindVideo, KindAudio, KindImage, KindArchive, KindText, KindSoftware, KindOther,
}

// kindLabels 是各分类的中文名。
var kindLabels = map[Kind]string{
	KindVideo:    "视频",
	KindAudio:    "音频",
	KindImage:    "图片",
	KindArchive:  "压缩包/镜像",
	KindText:     "文档/字幕",
	KindSoftware: "软件/安装包",
	KindOther:    "其他",
}

// extensionKinds 是扩展名到类型的映射，全部小写、不带点。
var extensionKinds = map[string]Kind{
	// 视频
	"mp4": KindVideo, "mkv": KindVideo, "avi": KindVideo, "mov": KindVideo,
	"wmv": KindVideo, "flv": KindVideo, "rmvb": KindVideo, "rm": KindVideo,
	"ts": KindVideo, "m2ts": KindVideo, "mpg": KindVideo, "mpeg": KindVideo,
	"m4v": KindVideo, "webm": KindVideo, "vob": KindVideo, "asf": KindVideo,
	"3gp": KindVideo, "f4v": KindVideo, "mts": KindVideo, "divx": KindVideo,
	"ogv": KindVideo, "m3u8": KindVideo,
	// 音频
	"mp3": KindAudio, "flac": KindAudio, "aac": KindAudio, "m4a": KindAudio,
	"wav": KindAudio, "ogg": KindAudio, "ape": KindAudio, "wma": KindAudio,
	"dsf": KindAudio, "dff": KindAudio, "opus": KindAudio, "aiff": KindAudio,
	"alac": KindAudio, "mka": KindAudio,
	// 图片
	"jpg": KindImage, "jpeg": KindImage, "png": KindImage, "gif": KindImage,
	"bmp": KindImage, "webp": KindImage, "tif": KindImage, "tiff": KindImage,
	"heic": KindImage, "avif": KindImage, "jxl": KindImage,
	// 压缩包与镜像
	"zip": KindArchive, "rar": KindArchive, "7z": KindArchive, "tar": KindArchive,
	"gz": KindArchive, "bz2": KindArchive, "xz": KindArchive, "tgz": KindArchive,
	"tbz2": KindArchive, "zst": KindArchive, "cab": KindArchive, "iso": KindArchive,
	"img": KindArchive, "vhd": KindArchive, "wim": KindArchive, "dmgng": KindArchive,
	"dz": KindArchive, "lzh": KindArchive, "arj": KindArchive,
	// 文档、字幕与文本
	"txt": KindText, "nfo": KindText, "md": KindText, "pdf": KindText,
	"epub": KindText, "mobi": KindText, "azw3": KindText, "doc": KindText,
	"docx": KindText, "xls": KindText, "xlsx": KindText, "ppt": KindText,
	"pptx": KindText, "csv": KindText, "srt": KindText, "ass": KindText,
	"ssa": KindText, "sub": KindText, "idx": KindText, "lrc": KindText,
	"json": KindText, "xml": KindText, "yaml": KindText, "yml": KindText,
	"log": KindText, "html": KindText, "htm": KindText, "rtf": KindText,
	// 程序与安装包
	"exe": KindSoftware, "msi": KindSoftware, "dmg": KindSoftware, "pkg": KindSoftware,
	"apk": KindSoftware, "ipa": KindSoftware, "deb": KindSoftware, "rpm": KindSoftware,
	"sh": KindSoftware, "bat": KindSoftware, "jar": KindSoftware, "bin": KindSoftware,
	"appx": KindSoftware, "msix": KindSoftware, "appimage": KindSoftware,
}

// KindOf 依据文件名（或路径）的扩展名判断类型，无法判断时归为「其他」。
func KindOf(name string) Kind {
	ext := strings.ToLower(strings.TrimPrefix(path.Ext(strings.TrimSpace(name)), "."))
	if ext == "" {
		return KindOther
	}
	if kind, ok := extensionKinds[ext]; ok {
		return kind
	}
	return KindOther
}

// Label 返回分类的中文名。
func (k Kind) Label() string {
	if label, ok := kindLabels[k]; ok {
		return label
	}
	return kindLabels[KindOther]
}

// Group 是一类文件的汇总。
type Group struct {
	// Kind 类型标识
	Kind Kind `json:"kind"`
	// Label 中文名
	Label string `json:"label"`
	// Count 文件数
	Count int `json:"count"`
	// SizeBytes 该类文件的总字节数
	SizeBytes int64 `json:"size_bytes"`
}

// groupFiles 按类型汇总文件列表，返回按展示顺序排列的分组。
func groupFiles(files []File) []Group {
	stats := make(map[Kind]*Group, len(kindOrder))
	for _, f := range files {
		g, ok := stats[f.Kind]
		if !ok {
			g = &Group{Kind: f.Kind, Label: f.Kind.Label()}
			stats[f.Kind] = g
		}
		g.Count++
		if f.SizeBytes > 0 {
			g.SizeBytes += f.SizeBytes
		}
	}
	groups := make([]Group, 0, len(stats))
	for _, kind := range kindOrder {
		if g, ok := stats[kind]; ok {
			groups = append(groups, *g)
		}
	}
	// 未在展示顺序里的类型（理论上不会出现）不丢弃，按类型名排在最后
	if len(groups) < len(stats) {
		var extra []Group
		for kind, g := range stats {
			found := false
			for _, ordered := range kindOrder {
				if ordered == kind {
					found = true
					break
				}
			}
			if !found {
				extra = append(extra, *g)
			}
		}
		sort.Slice(extra, func(i, j int) bool { return extra[i].Kind < extra[j].Kind })
		groups = append(groups, extra...)
	}
	return groups
}
