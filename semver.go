package main

// semver.go —— 市场版本号的最小 SemVer 工具（与 jxai-server 服务端 semver.go 同口径，改动需同步）。
//
// 只为两件事服务：①「清单版本 vs 本机记账版本」谁高谁低——服务端回滚/撤回后清单会
// 指回旧版，客户端要能分辨「升级」与「回退」并照着退；②提交更新申请时把市场版本
// +patch 预填给用户。不引第三方依赖：解析 major.minor.patch[-prerelease][+build]，
// 比较按 SemVer 2.0（预发布版低于正式版；预发布段逐段比，数字段比大小、数字段小于
// 字母段、字母段比字典序，前缀相同段数少者小）。解析不了（老条目的 "20261026-1"
// 之类）一律当「不可比」：调用方按字符串不等处理，不误判方向。

import (
	"regexp"
	"strconv"
	"strings"
)

type semVer struct {
	major, minor, patch int
	pre                 string // 预发布段（不含前导 -），空=正式版
}

var semVerRe = regexp.MustCompile(`^[vV]?(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)

// parseSemVer 解析一个版本号；不合 SemVer 形状返回 false（不猜、不清洗）。
func parseSemVer(s string) (semVer, bool) {
	m := semVerRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return semVer{}, false
	}
	v := semVer{pre: m[4]}
	// 正则已保证是纯数字，Atoi 不会错
	v.major, _ = strconv.Atoi(m[1])
	v.minor, _ = strconv.Atoi(m[2])
	v.patch, _ = strconv.Atoi(m[3])
	return v, true
}

// compareSemVer 按 SemVer 2.0 比大小：-1 / 0 / 1。
func compareSemVer(a, b semVer) int {
	for _, p := range [][2]int{{a.major, b.major}, {a.minor, b.minor}, {a.patch, b.patch}} {
		if p[0] != p[1] {
			if p[0] < p[1] {
				return -1
			}
			return 1
		}
	}
	switch {
	case a.pre == b.pre:
		return 0
	case a.pre == "":
		return 1 // 正式版高于任何预发布版
	case b.pre == "":
		return -1
	}
	as, bs := strings.Split(a.pre, "."), strings.Split(b.pre, ".")
	for i := 0; i < len(as) && i < len(bs); i++ {
		if c := comparePreID(as[i], bs[i]); c != 0 {
			return c
		}
	}
	if len(as) != len(bs) {
		if len(as) < len(bs) {
			return -1
		}
		return 1
	}
	return 0
}

// comparePreID 比较一个预发布段：数字段按数值比且小于字母段，字母段按 ASCII 字典序。
func comparePreID(a, b string) int {
	an, aerr := strconv.Atoi(a)
	bn, berr := strconv.Atoi(b)
	switch {
	case aerr == nil && berr == nil:
		if an != bn {
			if an < bn {
				return -1
			}
			return 1
		}
		return 0
	case aerr == nil:
		return -1
	case berr == nil:
		return 1
	}
	return strings.Compare(a, b)
}

// compareVersions 比较两个版本字符串：任一不是 SemVer 返回 (0, false)——调用方按
// 「不可比」处理，绝不能把解析失败当成「相等」或「更低」。
func compareVersions(a, b string) (int, bool) {
	va, okA := parseSemVer(a)
	vb, okB := parseSemVer(b)
	if !okA || !okB {
		return 0, false
	}
	return compareSemVer(va, vb), true
}

// bumpPatch 版本号 +patch（预发布/构建段去掉）：更新申请对话框的版本预填。
// 不是 SemVer 返回空串，前端留空让用户自己填。
func bumpPatch(s string) string {
	v, ok := parseSemVer(s)
	if !ok {
		return ""
	}
	return strconv.Itoa(v.major) + "." + strconv.Itoa(v.minor) + "." + strconv.Itoa(v.patch+1)
}
