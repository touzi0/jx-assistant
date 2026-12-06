package main

// 请求记录改内存环形缓冲（2026-12-04，此前是 messages.kind='request' 行）的回归：
//   1. 环形只留最近 keepRequests 条、旧→新、会话之间互不影响、摘除即空；
//   2. 原始数据导出从内存取：没记录时口径说清「重启后清空」，有记录给纯数组；
//   3. 库迁移 0017 只删 request 行——其它 kind 一行不动、seq 不变，删后的
//      seq 空洞不影响后续追加（新行接着 MAX(seq)+1）。

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

func TestRequestRingKeepsLatestThree(t *testing.T) {
	var r requestRing
	for i := 1; i <= keepRequests+2; i++ {
		r.put("s1", lastRequestRec{Step: i, Body: json.RawMessage(`{"step":` + strconv.Itoa(i) + `}`)})
	}
	r.put("s2", lastRequestRec{Step: 99})

	got := r.get("s1")
	if len(got) != keepRequests {
		t.Fatalf("环形应只留最近 %d 条，得到 %d", keepRequests, len(got))
	}
	for i, rec := range got {
		want := i + 3 // 第 1、2 条已被顶掉
		if rec.Step != want {
			t.Fatalf("顺序应旧→新：第 %d 条 step=%d，期望 %d", i, rec.Step, want)
		}
	}
	if s2 := r.get("s2"); len(s2) != 1 || s2[0].Step != 99 {
		t.Fatalf("会话之间互不影响: %+v", s2)
	}
	r.drop("s1")
	if n := len(r.get("s1")); n != 0 {
		t.Fatalf("摘除后应为空，得到 %d 条", n)
	}
	if n := len(r.get("nobody")); n != 0 {
		t.Fatalf("没记录的会话应给空，得到 %d 条", n)
	}
	// 返回的是副本：调用方改动不污染缓冲
	got2 := r.get("s2")
	got2[0].Step = -1
	if r.get("s2")[0].Step != 99 {
		t.Fatal("get 应回放副本")
	}
}

func TestExportRawRequestsFromMemory(t *testing.T) {
	e := &ContextEngine{app: &App{}}
	sess := &SessionMeta{ID: "mx", Title: "内存导出"}
	_, err := e.ExportRawRequests(sess)
	if err == nil || !strings.Contains(err.Error(), "重启后清空") {
		t.Fatalf("没记录时应报错并说明「重启后清空」口径，得到 %v", err)
	}
	e.RecordRequest(sess, "http://x/v1/chat", "p/m", 2, 5, 100, "sysh", "envh", []byte(`{"model":"m","messages":[]}`))
	e.RecordRequest(sess, "http://x/v1/chat", "p/m", 3, 6, 120, "sysh", "envh", []byte(`{"model":"m","messages":[1]}`))
	data, err := e.ExportRawRequests(sess)
	if err != nil {
		t.Fatal(err)
	}
	var arr []map[string]any
	if err := json.Unmarshal(data, &arr); err != nil || len(arr) != 2 {
		t.Fatalf("应导出 2 条请求体的纯数组: %v, %s", err, data)
	}
	// 请求体按旧→新原样给出（导出侧只是整体重排版，不改内容、不附加元数据）
	if m0, m1 := arr[0]["messages"], arr[1]["messages"]; len(m0.([]any)) != 0 || len(m1.([]any)) != 1 {
		t.Fatalf("请求体内容应原样（旧→新）: %s", data)
	}
	for _, top := range arr {
		if len(top) != 2 { // 只有请求体自身的键：没有 url/model 等导出侧附加字段
			t.Fatalf("导出应是不带附加元数据的纯请求体: %s", data)
		}
	}
	// 会话删除/清空：缓冲摘掉，导出回到「没记录」
	e.ForgetSession(sess.ID)
	if n := len(e.RecentRequests(sess)); n != 0 {
		t.Fatalf("摘除后应为空，得到 %d", n)
	}
}

func TestMigrationDropsOnlyRequestRows(t *testing.T) {
	st, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sess := &SessionMeta{ID: "m17", Title: "迁移 0017", Mode: "task", CreatedAt: now(), UpdatedAt: now()}
	if err := st.Create(sess); err != nil {
		t.Fatal(err)
	}
	// 混合 kinds：模拟旧库（request 行夹在对话与快照之间）
	must := func(sm *StoredMessage) {
		t.Helper()
		if err := st.AppendRow(sess.ID, sm); err != nil {
			t.Fatal(err)
		}
	}
	must(&StoredMessage{Message: TextMessage("user", "一"), Kind: kindChat, CreatedAt: now()})
	must(&StoredMessage{Message: TextMessage("system", `{"body":{}}`), Kind: kindRequest, CreatedAt: now()})
	must(&StoredMessage{Message: TextMessage("system", `{"sys":"a"}`), Kind: kindPrompt, CreatedAt: now()})
	must(&StoredMessage{Message: TextMessage("assistant", "二"), Kind: kindChat, CreatedAt: now()})
	must(&StoredMessage{Message: TextMessage("system", `{"type":"call"}`), Kind: kindAudit, CreatedAt: now()})
	must(&StoredMessage{Message: TextMessage("system", `{"sys":"b"}`), Kind: kindPrompt, CreatedAt: now()})
	must(&StoredMessage{Message: TextMessage("system", `{"body":{}}`), Kind: kindRequest, CreatedAt: now()})
	must(&StoredMessage{Message: TextMessage("user", "三"), Kind: kindChat, CreatedAt: now()})

	// 重放迁移 0017（从账本摘掉后重跑 createSchema；其余条目已记账会跳过）
	if _, err := st.db.Exec(`DELETE FROM schema_migration WHERE id='0017_drop_request_rows'`); err != nil {
		t.Fatal(err)
	}
	if err := st.createSchema(); err != nil {
		t.Fatalf("重放迁移失败: %v", err)
	}

	rows, err := st.RawMessagesAll(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	var seqs []int64
	for _, m := range rows {
		if m.Kind == kindRequest {
			t.Fatalf("request 行应被迁移删掉，发现 seq=%d", m.Seq)
		}
		seqs = append(seqs, m.Seq)
	}
	// 其余 6 行一行不少、seq 原样（2 和 7 成为空洞，不重排）
	want := []int64{1, 3, 4, 5, 6, 8}
	if len(seqs) != len(want) {
		t.Fatalf("其余行应一行不动：%v", seqs)
	}
	for i := range want {
		if seqs[i] != want[i] {
			t.Fatalf("其余行 seq 应原样（空洞不重排）：得到 %v，期望 %v", seqs, want)
		}
	}
	// 空洞之后照常追加：接着 MAX(seq)+1，不与任何旧行撞 UNIQUE(session_id, seq)
	if err := st.Append(sess.ID, TextMessage("user", "四")); err != nil {
		t.Fatalf("空洞后追加失败: %v", err)
	}
	if err := st.Append(sess.ID, TextMessage("user", "五")); err != nil {
		t.Fatalf("空洞后追加失败: %v", err)
	}
	all, _ := st.RawMessagesAll(sess.ID)
	if n := len(all); n != 8 {
		t.Fatalf("追加后应有 8 行，得到 %d", n)
	}
	if l1, l2 := all[6].Seq, all[7].Seq; l1 != 9 || l2 != 10 {
		t.Fatalf("新行应接着 9、10，得到 %d、%d", l1, l2)
	}
	// 幂等：再跑一遍账本已记，不会动任何行
	if err := st.createSchema(); err != nil {
		t.Fatal(err)
	}
	if all2, _ := st.RawMessagesAll(sess.ID); len(all2) != 8 {
		t.Fatalf("迁移记账后重跑不应再动行: %d", len(all2))
	}
}
