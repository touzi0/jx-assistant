package main

// semver 单测：解析 / 比较（含预发布段规则）/ 不可解析一律「不可比」/ +patch 预填。

import "testing"

func TestSemVerCompare(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0.0", "1.0.0", 0},
		{"v1.2.3", "1.2.3", 0}, // 前导 v 容忍
		{"1.2.3+build.5", "1.2.3", 0},
		{" 1.0.0 ", "1.0.0", 0},
		{"1.0.1", "1.0.0", 1},
		{"1.0.0", "1.0.1", -1},
		{"1.10.0", "1.9.9", 1},  // 数字段按数值，不按字典序
		{"2.0.0", "1.99.99", 1}, // 先比 major
		// 预发布：低于正式版；段间数字比数值、数字小于字母、字母比字典序；前缀相同段少者小
		{"1.0.0-alpha", "1.0.0", -1},
		{"1.0.0", "1.0.0-rc.1", 1},
		{"1.0.0-alpha", "1.0.0-beta", -1},
		{"1.0.0-alpha.2", "1.0.0-alpha.1", 1},
		{"1.0.0-alpha.10", "1.0.0-alpha.9", 1},
		{"1.0.0-alpha.1", "1.0.0-alpha", 1},
		{"1.0.0-1", "1.0.0-alpha", -1},
		{"1.0.0-alpha+b1", "1.0.0-alpha+b2", 0}, // 构建段不参与比较
	}
	for _, c := range cases {
		got, ok := compareVersions(c.a, c.b)
		if !ok {
			t.Errorf("compareVersions(%q,%q) 应可比", c.a, c.b)
			continue
		}
		if got != c.want {
			t.Errorf("compareVersions(%q,%q)=%d want %d", c.a, c.b, got, c.want)
		}
		if rev, _ := compareVersions(c.b, c.a); rev != -c.want {
			t.Errorf("比较应反对称: %q vs %q got %d", c.b, c.a, rev)
		}
	}
}

func TestSemVerUnparsable(t *testing.T) {
	for _, s := range []string{"", "1.0", "1", "20261026-1", "1.0.0-", "v", "1.0.0.1", "1.0.0-alpha..1", "1.0.0-中文"} {
		if _, ok := parseSemVer(s); ok {
			t.Errorf("parseSemVer(%q) 不应解析成功", s)
		}
		if c, ok := compareVersions(s, "1.0.0"); ok || c != 0 {
			t.Errorf("compareVersions(%q,1.0.0) 应不可比且返回 0, got ok=%v c=%d", s, ok, c)
		}
		if c, ok := compareVersions("1.0.0", s); ok || c != 0 {
			t.Errorf("compareVersions(1.0.0,%q) 应不可比且返回 0, got ok=%v c=%d", s, ok, c)
		}
		if got := bumpPatch(s); got != "" {
			t.Errorf("bumpPatch(%q) 应返回空, got %q", s, got)
		}
	}
}

func TestBumpPatch(t *testing.T) {
	cases := map[string]string{
		"1.2.3":           "1.2.4",
		"v1.2.9":          "1.2.10",
		"1.9.9":           "1.9.10",
		"1.2.3-rc1+build": "1.2.4", // 预发布/构建段去掉
		"0.0.0":           "0.0.1",
	}
	for in, want := range cases {
		if got := bumpPatch(in); got != want {
			t.Errorf("bumpPatch(%q)=%q want %q", in, got, want)
		}
	}
}
