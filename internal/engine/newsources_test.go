package engine

import (
	"testing"
	"time"
)

// TestTpbParse 用真实抓取的镜像页样本校验 tpb 的解析结果。
func TestTpbParse(t *testing.T) {
	results, err := NewTpb(nil).parse(loadFixture(t, "tpb_results.html"))
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(results) != 30 {
		t.Fatalf("期望 30 条结果，实际 %d 条", len(results))
	}
	cases := []struct {
		name     string
		idx      int
		title    string
		hash     string
		size     int64
		seeders  int
		leechers int
		date     string
	}{
		{
			name:     "第一条",
			idx:      0,
			title:    "wine_1.0.0~winehq0~ubuntu~8.04-1_i386.deb",
			hash:     "a322b7db7a7d6b339abe2cb6aea4084fea9a450c",
			size:     7381975,
			seeders:  0,
			leechers: 1,
			date:     "2008-06-18",
		},
		{
			name:     "第三条",
			idx:      2,
			title:    "virtualbox-5.2_5.2.6-120293~Ubuntu~xenial_amd64.deb",
			hash:     "b45a8beaafef1a6eaed4a053e02416c1280f3841",
			size:     73557606,
			seeders:  0,
			leechers: 0,
			date:     "2018-01-27",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := results[tc.idx]
			if got.Title != tc.title {
				t.Errorf("标题 = %q，期望 %q", got.Title, tc.title)
			}
			if got.SizeBytes != tc.size {
				t.Errorf("大小 = %d，期望 %d", got.SizeBytes, tc.size)
			}
			if got.Seeders != tc.seeders || got.Leechers != tc.leechers {
				t.Errorf("做种/下载 = %d/%d，期望 %d/%d", got.Seeders, got.Leechers, tc.seeders, tc.leechers)
			}
			if got.PublishDate.Format("2006-01-02") != tc.date {
				t.Errorf("日期 = %v，期望 %s", got.PublishDate, tc.date)
			}
			if got.Source != "tpb" {
				t.Errorf("来源 = %q，期望 tpb", got.Source)
			}
			if got.MagnetURI == "" {
				t.Error("磁力链接为空")
			}
			if got.URL == "" {
				t.Error("详情页为空")
			}
			if got.InfoHash != tc.hash {
				t.Errorf("info hash = %q，期望 %q", got.InfoHash, tc.hash)
			}
		})
	}
}

// TestTpbParseEmpty 校验没有结果表时返回空列表而不是错误。
func TestTpbParseEmpty(t *testing.T) {
	results, err := NewTpb(nil).parse([]byte(`<html><body><p>no results</p></body></html>`))
	if err != nil {
		t.Fatalf("空结果页不应报错: %v", err)
	}
	if len(results) != 0 {
		t.Fatalf("期望 0 条结果，实际 %d 条", len(results))
	}
}

// TestAnimeToshoParse 用真实抓取的结果页样本校验 animetosho 的解析结果。
func TestAnimeToshoParse(t *testing.T) {
	results, err := NewAnimeTosho(nil).parse(loadFixture(t, "animetosho_results.html"))
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(results) != 75 {
		t.Fatalf("期望 75 条结果，实际 %d 条", len(results))
	}
	got := results[0]
	cases := []struct {
		name     string
		value    any
		expected any
	}{
		{"标题", got.Title, "One.Piece.Vol002.DVDRip.480p.x265.10bit.AAC.Multi-uP"},
		{"info hash", got.InfoHash, "78d336fe8394d33c316347cb6958559028428f20"},
		{"大小", got.SizeBytes, int64(2012372487)},
		{"做种数", got.Seeders, 2},
		{"下载数", got.Leechers, 10},
		{"发布时间", got.PublishDate.Format(time.RFC3339), "2026-05-06T11:02:00Z"},
		{"详情页", got.URL, "https://animetosho.org/view/one-piece-vol002-dvdrip-480p-x265-10bit-aac-multi-up.n2106671"},
	}
	for _, tc := range cases {
		if tc.value != tc.expected {
			t.Errorf("%s = %v，期望 %v", tc.name, tc.value, tc.expected)
		}
	}
	if got.Source != "animetosho" {
		t.Errorf("来源 = %q，期望 animetosho", got.Source)
	}
	if got.MagnetURI == "" {
		t.Error("磁力链接为空")
	}
}

// TestEztvParse 用真实抓取的接口样本校验 eztv 的解析与标题过滤。
func TestEztvParse(t *testing.T) {
	body := loadFixture(t, "eztv_results.json")
	all, err := NewEztv(nil).parse(body, []string{"celebrity"})
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(all) != 1 {
		t.Fatalf("期望 1 条命中，实际 %d 条", len(all))
	}
	got := all[0]
	cases := []struct {
		name     string
		value    any
		expected any
	}{
		{"标题", got.Title, "Im A Celebrity Get Me Out Of Here S26E21 1080p HDTV H264-DARKFLiX EZTV"},
		{"info hash", got.InfoHash, "7b3f3a17c79bc3dd55183b051bf0afa0e6dac13a"},
		{"大小", got.SizeBytes, int64(3764413451)},
		{"做种数", got.Seeders, 140},
		{"下载数", got.Leechers, 52},
		{"分类", got.Category, "video"},
	}
	for _, tc := range cases {
		if tc.value != tc.expected {
			t.Errorf("%s = %v，期望 %v", tc.name, tc.value, tc.expected)
		}
	}
	if got.PublishDate.IsZero() {
		t.Error("发布时间未解析")
	}
	if empty, err := NewEztv(nil).parse(body, []string{"definitelynothere"}); err != nil || len(empty) != 0 {
		t.Fatalf("不匹配的查询应返回空列表，实际 %d 条 (err=%v)", len(empty), err)
	}
}

// TestEztvTokens 校验查询词拆分：单字符片段被丢弃，避免把整页拉进来。
func TestEztvTokens(t *testing.T) {
	got := eztvTokens("The  Wire S01")
	want := []string{"the", "wire", "s01"}
	if len(got) != len(want) {
		t.Fatalf("词数 = %d，期望 %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("第 %d 个词 = %q，期望 %q", i, got[i], want[i])
		}
	}
	if !eztvMatch("The.Wire.S01E01.1080p", want) {
		t.Error("完整命中应判定为匹配")
	}
	if eztvMatch("The.Wire.S01E01.1080p", []string{"the", "breaking"}) {
		t.Error("缺少查询词时不应判定为匹配")
	}
}
