package torrent

import "testing"

// TestKindOf 校验常见扩展名归类，不认识的归到「其他」。
func TestKindOf(t *testing.T) {
	cases := []struct {
		name string
		path string
		want Kind
	}{
		{"视频 mkv", "movie/abc.mkv", KindVideo},
		{"视频大写扩展名", "ABC.MP4", KindVideo},
		{"音频", "cd/track01.flac", KindAudio},
		{"图片", "cover.jpg", KindImage},
		{"压缩包", "pack/volume.rar", KindArchive},
		{"镜像", "system.iso", KindArchive},
		{"字幕", "subs/chs.ass", KindText},
		{"文档", "readme.txt", KindText},
		{"安装包", "setup.exe", KindSoftware},
		{"安卓包", "app.apk", KindSoftware},
		{"没有扩展名", "README", KindOther},
		{"未知扩展名", "data.xyz", KindOther},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := KindOf(tc.path); got != tc.want {
				t.Errorf("KindOf(%q) = %q，期望 %q", tc.path, got, tc.want)
			}
		})
	}
}

// TestKindLabel 校验分类都有中文名。
func TestKindLabel(t *testing.T) {
	for _, kind := range kindOrder {
		if label := kind.Label(); label == "" {
			t.Errorf("分类 %q 缺少中文名", kind)
		}
	}
	if got := Kind("不存在").Label(); got != "其他" {
		t.Errorf("未知分类应回退到「其他」，实际 %q", got)
	}
}

// TestGroupFiles 校验按类型汇总的数量、大小与顺序。
func TestGroupFiles(t *testing.T) {
	files := []File{
		{Path: "a.mkv", SizeBytes: 100, Kind: KindVideo},
		{Path: "b.mkv", SizeBytes: 200, Kind: KindVideo},
		{Path: "c.srt", SizeBytes: 5, Kind: KindText},
		{Path: "d.jpg", SizeBytes: 7, Kind: KindImage},
		{Path: "e.bin", SizeBytes: 1, Kind: KindOther},
	}
	groups := groupFiles(files)
	if len(groups) != 4 {
		t.Fatalf("分组数 = %d，期望 4", len(groups))
	}
	wantOrder := []Kind{KindVideo, KindImage, KindText, KindOther}
	for i, want := range wantOrder {
		if groups[i].Kind != want {
			t.Errorf("第 %d 组 = %q，期望 %q", i, groups[i].Kind, want)
		}
	}
	if groups[0].Count != 2 || groups[0].SizeBytes != 300 {
		t.Errorf("视频组 = %+v，期望 2 个 / 300 字节", groups[0])
	}
	if groups[0].Label != "视频" {
		t.Errorf("视频组中文名 = %q", groups[0].Label)
	}
}

// TestParseInfoBuildsGroups 校验从 info 字典原始字节解析时也会带上分类。
func TestParseInfoBuildsGroups(t *testing.T) {
	// 多文件种子：一个视频 + 一个字幕
	info := "d5:filesl" +
		"d6:lengthi1024e4:pathl5:a.mkvee" +
		"d6:lengthi16e4:pathl5:a.srtee" +
		"e4:name6:folder12:piece lengthi16384e6:pieces20:12345678901234567890e"
	meta, err := ParseInfo([]byte(info))
	if err != nil {
		t.Fatalf("解析 info 字典失败: %v", err)
	}
	if meta.FileCount != 2 {
		t.Fatalf("文件数 = %d，期望 2", meta.FileCount)
	}
	if len(meta.Groups) != 2 {
		t.Fatalf("分组数 = %d，期望 2", len(meta.Groups))
	}
	if meta.Groups[0].Kind != KindVideo || meta.Groups[0].Count != 1 {
		t.Errorf("首组 = %+v，期望一个视频", meta.Groups[0])
	}
	if meta.Files[0].Kind != KindVideo || meta.Files[0].KindLabel != "视频" {
		t.Errorf("首个文件分类 = %q / %q", meta.Files[0].Kind, meta.Files[0].KindLabel)
	}
	if meta.Files[1].Kind != KindText {
		t.Errorf("第二个文件分类 = %q，期望 text", meta.Files[1].Kind)
	}
	if meta.TotalBytes != 1040 {
		t.Errorf("总大小 = %d，期望 1040", meta.TotalBytes)
	}
}
