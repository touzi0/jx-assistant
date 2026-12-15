package main

// transfer_test.go —— 传输进度条（transfer.go）与 mac 默认更新通道推导的
// 针对性单测（纯逻辑，全平台可跑；go test 的临时目录形态不触发安装形态判定）。

import (
	"encoding/json"
	"testing"
)

// 分段会话的字段契约：事件/快照载荷的形状是前端 app-core.js 的接口，锁死
// id/dir/name/stage/received/total/speed/segs 与段的 id/name/size/received/state。
func TestTransferSessionPayloadShape(t *testing.T) {
	a := &App{}
	if got := a.transferSnapshot(); got != nil {
		t.Fatalf("无会话时快照应为 nil，得到 %v", got)
	}
	if a.transferActiveID("x") {
		t.Fatal("无会话时 transferActiveID 应为 false")
	}
	ok := a.transferBegin("update-blocks", "功能组件补齐", "down", []transferSeg{
		{ID: "runtime", Name: "Python 运行时", Size: 140000000},
		{ID: "skills", Name: "内置技能", Size: 5000000},
		{ID: "voice", Name: "语音组件", Size: 150000000},
	})
	if !ok {
		t.Fatal("transferBegin 应成功开启会话")
	}
	if !a.transferActiveID("update-blocks") {
		t.Fatal("会话应在进行中")
	}
	// 第二个会话不顶替在途会话（同屏只有一条进度条）
	if a.transferBegin("installer", "完整安装包", "down", nil) {
		t.Fatal("在途会话存在时第二个 transferBegin 应返回 false")
	}

	a.transferSegStart("runtime")
	a.transferTick(70000000, 140000000) // Content-Length 顺带补段总长
	a.transferSegApplying("runtime")
	a.transferSegStart("skills")
	a.transferTick(5000000, 5000000)
	a.transferSegDone("skills")
	a.transferSegDone("runtime")

	snap := a.transferSnapshot()
	if snap == nil {
		t.Fatal("快照不应为 nil")
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var d map[string]any
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	if d["id"] != "update-blocks" || d["dir"] != "down" || d["name"] != "功能组件补齐" || d["stage"] != "active" {
		t.Fatalf("会话基础字段不对: %v", d)
	}
	if got := int64(d["received"].(float64)); got != 75000000 {
		t.Fatalf("整体已传输应含 done 段（75000000），得到 %d", got)
	}
	if got := int64(d["total"].(float64)); got != 295000000 {
		t.Fatalf("整体总长应为各段求和（295000000），得到 %d", got)
	}
	segs, _ := d["segs"].([]any)
	if len(segs) != 3 {
		t.Fatalf("应有 3 段，得到 %d", len(segs))
	}
	first, _ := segs[0].(map[string]any)
	if first["state"] != "done" || first["id"] != "runtime" {
		t.Fatalf("runtime 段应为 done: %v", first)
	}
	second, _ := segs[1].(map[string]any)
	if second["state"] != "done" || second["size"].(float64) != 5000000 {
		t.Fatalf("skills 段应为 done 且尺寸保留: %v", second)
	}

	// 终态：skip 兜底 + 收口 + 会话清空；id 不匹配的 finish 不动在途会话
	a.transferFail("别的会话", "不该生效")
	if !a.transferActiveID("update-blocks") {
		t.Fatal("id 不匹配的 finish 不应收掉在途会话")
	}
	a.transferEnd("update-blocks", "功能组件已就绪")
	if a.transferActiveID("update-blocks") {
		t.Fatal("收口后会话应结束")
	}
	if a.transferSnapshot() != nil {
		t.Fatal("收口后快照应为 nil")
	}
}

// tick 只喂当前活跃段；applying 段不再吃字节（换位落盘阶段）。
func TestTransferTickOnlyActiveSeg(t *testing.T) {
	a := &App{}
	a.transferBegin("t", "t", "down", []transferSeg{{ID: "a", Name: "A", Size: 100}, {ID: "b", Name: "B", Size: 100}})
	a.transferSegStart("a")
	a.transferTick(10, 100)
	a.transferSegApplying("a")
	a.transferTick(99, 100) // applying 段：字节不再计入
	snap := a.transferSnapshot()
	segs := snap["segs"].([]map[string]any)
	if segs[0]["received"].(int64) != 10 {
		t.Fatalf("a 段应停在其下载完成值 10，得到 %v", segs[0]["received"])
	}
	if segs[1]["received"].(int64) != 0 {
		t.Fatalf("b 段应未开始，得到 %v", segs[1]["received"])
	}
	if snap["received"].(int64) != 10 {
		t.Fatalf("整体应只计 a 段，得到 %v", snap["received"])
	}
}

// darwinDefaultUpdateURL：registryURL（总服务器地址）→ mac 更新通道的推导，
// 后缀收敛与 marketManifestURL 同思路（剥一层、拼 /updates/mac/latest）。
func TestDarwinDefaultUpdateURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"https://jxaizz.com:2227", "https://jxaizz.com:2227/updates/mac/latest"},
		{"https://jxaizz.com:2227/", "https://jxaizz.com:2227/updates/mac/latest"},
		{"https://jxaizz.com:2227/market/manifest.json", "https://jxaizz.com:2227/updates/mac/latest"},
		{"https://jxaizz.com:2227/market", "https://jxaizz.com:2227/updates/mac/latest"},
		{"https://jxaizz.com:2227/updates/latest", "https://jxaizz.com:2227/updates/mac/latest"},
		{"https://jxaizz.com:2227/updates/mac/latest", "https://jxaizz.com:2227/updates/mac/latest"},
		{"http://192.168.0.210:2227/announce", "http://192.168.0.210:2227/updates/mac/latest"},
		{"https://corp.example.com/jxai", "https://corp.example.com/jxai/updates/mac/latest"},
		{"", ""},
		{"off", ""},
		{"不是地址", ""},
	}
	for _, c := range cases {
		if got := darwinDefaultUpdateURL(c.in); got != c.want {
			t.Errorf("darwinDefaultUpdateURL(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}
