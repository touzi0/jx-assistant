package main

// 库连接调优参数的回归测试：cache_size 与 mmap_size 必须在主连接与只读池上
// 都真的生效（2026-11-30 实测定下的组合，理由见 store.go 顶部注释），
// 免得日后有人把 DSN 拼错或把 pragma 删掉而无人察觉。

import (
	"database/sql"
	"testing"
)

func TestStorePragmas(t *testing.T) {
	st, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	check := func(name string, db *sql.DB) {
		t.Helper()
		var cs, mm int64
		if err := db.QueryRow(`PRAGMA cache_size`).Scan(&cs); err != nil {
			t.Fatalf("%s 读 cache_size 失败: %v", name, err)
		}
		if cs != -262144 {
			t.Fatalf("%s cache_size = %d，期望 -262144（256 MB）", name, cs)
		}
		if err := db.QueryRow(`PRAGMA mmap_size`).Scan(&mm); err != nil {
			t.Fatalf("%s 读 mmap_size 失败: %v", name, err)
		}
		if mm < 2000000000 {
			t.Fatalf("%s mmap_size = %d，期望 ~2 GB（SQLite 上限）", name, mm)
		}
	}
	check("主连接", st.db)
	if st.ro == nil {
		t.Fatal("只读池没打开（长读会退回主连接）")
	}
	check("只读池", st.ro)
	var n int
	if err := st.ro.QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&n); err != nil {
		t.Fatalf("只读池查询失败: %v", err)
	}
}
