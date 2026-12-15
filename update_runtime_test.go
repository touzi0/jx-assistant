package main

// runtime / skills 两块分块更新的测试。核心要锁死两件事：
//  1. 技能区热更只会动 <技能库>\_runtime 与白名单内置技能目录——技能\user 一个
//     字节都不许动（哪怕发布包里混进了 user 目录，也要整包拒绝）；
//  2. 运行时换位失败/新运行时不可用时必须回滚，旧运行时原样还在。

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// newBlocksTestApp 造一个只带配置的 App（技能目录与数据目录都指向临时目录）。
func newBlocksTestApp(t *testing.T) (*App, string) {
	t.Helper()
	dir := t.TempDir()
	skillsDir := filepath.Join(dir, "技能")
	if err := os.MkdirAll(skillsDir, 0755); err != nil {
		t.Fatal(err)
	}
	a := &App{Cfg: &Config{DataDir: filepath.Join(dir, "data"), SkillsDir: skillsDir}}
	return a, skillsDir
}

// writeFileTB 写一个文件（自动建父目录）。
func writeFileTB(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

// makeZip 用 name→content 生成 zip 字节。
func makeZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sortStrings(names)
	for _, name := range names {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(files[name])); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// serveZip 起一个只服务给定 zip 的测试服务器，返回 release 资产与命中计数。
func serveZip(t *testing.T, name string, data []byte) (releaseInfo, *int32) {
	t.Helper()
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = w.Write(data)
	}))
	t.Cleanup(srv.Close)
	rel := releaseInfo{Assets: []releaseAsset{{Name: name, BrowserDownloadURL: srv.URL + "/" + name}}}
	return rel, &hits
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestApplySkillsBlockReplacesBuiltinKeepsUser(t *testing.T) {
	a, skillsDir := newBlocksTestApp(t)
	// 现场：一个内置技能（旧文件要消失）、一个用户技能（必须原样）
	writeFileTB(t, filepath.Join(skillsDir, "pdf", "SKILL.md"), "old-guide")
	writeFileTB(t, filepath.Join(skillsDir, "pdf", "scripts", "gone.py"), "old")
	writeFileTB(t, filepath.Join(skillsDir, "user", "微信操作", "SKILL.md"), "user-skill")
	writeFileTB(t, filepath.Join(skillsDir, "user", "微信操作", "shots", "a.png"), "user-data")

	zipData := makeZip(t, map[string]string{
		"pdf/SKILL.md":       "new-guide",
		"pdf/scripts/pdf.py": "print(1)",
	})
	rel, hits := serveZip(t, "skills-sk1.zip", zipData)
	b := &updateBlock{Version: "sk-1", File: "skills-sk1.zip"}

	a.applySkillsBlock(b, rel, "")

	if got := readMark(filepath.Join(skillsDir, skillsMarkerName)); got != "sk-1" {
		t.Fatalf("版本标记应写为 sk-1，实际 %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(skillsDir, "pdf", "SKILL.md")); string(got) != "new-guide" {
		t.Fatalf("内置技能未更新，SKILL.md = %q", got)
	}
	if exists(filepath.Join(skillsDir, "pdf", "scripts", "gone.py")) {
		t.Fatal("内置技能整目录替换后，旧文件 gone.py 应当消失（这正是热更删旧文件的能力）")
	}
	// 用户技能一个字节都不能动
	if got, _ := os.ReadFile(filepath.Join(skillsDir, "user", "微信操作", "SKILL.md")); string(got) != "user-skill" {
		t.Fatalf("用户技能被改动: %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(skillsDir, "user", "微信操作", "shots", "a.png")); string(got) != "user-data" {
		t.Fatalf("用户技能数据被改动: %q", got)
	}
	// 同版本再来一轮：不该重新下载
	a.applySkillsBlock(b, rel, "")
	if n := atomic.LoadInt32(hits); n != 1 {
		t.Fatalf("同版本应跳过下载，实际请求 %d 次", n)
	}
}

func TestApplySkillsBlockRejectsUserDirInPackage(t *testing.T) {
	a, skillsDir := newBlocksTestApp(t)
	writeFileTB(t, filepath.Join(skillsDir, "pdf", "SKILL.md"), "old-guide")
	writeFileTB(t, filepath.Join(skillsDir, "user", "demo", "SKILL.md"), "user-skill")

	zipData := makeZip(t, map[string]string{
		"pdf/SKILL.md":  "new-guide",
		"user/evil.txt": "should-never-land",
	})
	rel, _ := serveZip(t, "skills-bad.zip", zipData)
	a.applySkillsBlock(&updateBlock{Version: "sk-bad", File: "skills-bad.zip"}, rel, "")

	if got, _ := os.ReadFile(filepath.Join(skillsDir, "pdf", "SKILL.md")); string(got) != "old-guide" {
		t.Fatalf("含用户技能的包应整包拒绝，内置技能不该被改，实际 %q", got)
	}
	if exists(filepath.Join(skillsDir, "user", "evil.txt")) {
		t.Fatal("包内的 user/ 目录绝不能被写入")
	}
	if got := readMark(filepath.Join(skillsDir, skillsMarkerName)); got != "" {
		t.Fatalf("拒绝后不该写版本标记，实际 %q", got)
	}
}

func TestPlanSkillDirsWhitelist(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"pdf", "_runtime", "user", "随便什么"} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := planSkillDirs(dir); err == nil {
		t.Fatal("含 _runtime / user / 未知目录的包必须被拒绝")
	}
	ok := t.TempDir()
	for _, name := range []string{"pdf", "ocr"} {
		if err := os.MkdirAll(filepath.Join(ok, name), 0755); err != nil {
			t.Fatal(err)
		}
	}
	names, err := planSkillDirs(ok)
	if err != nil {
		t.Fatalf("纯内置技能包应当通过: %v", err)
	}
	if strings.Join(names, ",") != "ocr,pdf" {
		t.Fatalf("返回的技能名应为升序 ocr,pdf，实际 %v", names)
	}
}

func TestApplyRuntimeBlockSkipsWhenMarkerMatches(t *testing.T) {
	a, skillsDir := newBlocksTestApp(t)
	rt := filepath.Join(skillsDir, "_runtime")
	writeFileTB(t, filepath.Join(rt, "python", "python314._pth"), "python314.zip\n")
	writeFileTB(t, filepath.Join(rt, runtimeMarkerName), "py3.14.8\n")

	rel, hits := serveZip(t, "runtime.zip", makeZip(t, map[string]string{"python/python.exe": "x"}))
	a.applyRuntimeBlock(&updateBlock{Version: "py3.14.8", File: "runtime.zip"}, rel, "")

	if n := atomic.LoadInt32(hits); n != 0 {
		t.Fatalf("版本一致时不该下载，实际请求 %d 次", n)
	}
	if !exists(filepath.Join(rt, "python", "python314._pth")) {
		t.Fatal("未更新时运行时目录必须原样保留")
	}
}

func TestApplyRuntimeBlockRollsBackWhenNewRuntimeBroken(t *testing.T) {
	a, skillsDir := newBlocksTestApp(t)
	rt := filepath.Join(skillsDir, "_runtime")
	// 旧运行时：3.12（故意与 pythonVersion 不同，逼它走更新路径）
	writeFileTB(t, filepath.Join(rt, "python", "python312._pth"), "python312.zip\n")
	writeFileTB(t, filepath.Join(rt, "python", "sentinel.txt"), "old-runtime")

	// 新运行时包结构合法，但 python.exe 是假文件 → 冒烟必失败 → 应回滚
	zipData := makeZip(t, map[string]string{
		"python/python314._pth": "python314.zip\n",
		"python/python.exe":     "not-a-real-exe",
	})
	rel, _ := serveZip(t, "runtime-py3.14.8.zip", zipData)
	a.applyRuntimeBlock(&updateBlock{Version: "py3.14.8", File: "runtime-py3.14.8.zip"}, rel, "")

	if got, _ := os.ReadFile(filepath.Join(rt, "python", "sentinel.txt")); string(got) != "old-runtime" {
		t.Fatal("新运行时冒烟失败后必须回滚到旧运行时")
	}
	if exists(filepath.Join(rt, "python", "python.exe")) {
		t.Fatal("回滚后不该留下新运行时的文件")
	}
	if got := readMark(filepath.Join(rt, runtimeMarkerName)); got != "" {
		t.Fatalf("回滚后不该写版本标记，实际 %q", got)
	}
	// 记账里也不该记成已应用
	st := a.loadUpdateBlockState()
	if st.Runtime != "" {
		t.Fatalf("回滚后不该记 runtime 版本，实际 %q", st.Runtime)
	}
}

func TestFinalizeRuntimeStateCleansStaleAndOldDirs(t *testing.T) {
	if !isWindowsRuntime {
		t.Skip("版本兜底（pythonVersion 常量线）只属 Windows 布局；mac 运行时版本治理走块记账，无此兜底")
	}
	a, skillsDir := newBlocksTestApp(t)
	rt := filepath.Join(skillsDir, "_runtime")
	writeFileTB(t, filepath.Join(rt, "python", "python312._pth"), "python312.zip\n")
	oldDir := filepath.Join(skillsDir, runtimeOldPrefix+"1700000000")
	writeFileTB(t, filepath.Join(oldDir, "python", "python314._pth"), "python314.zip\n")
	// 用户技能必须不受影响
	writeFileTB(t, filepath.Join(skillsDir, "user", "demo", "SKILL.md"), "user-skill")

	a.FinalizeRuntimeState()

	if exists(rt) {
		t.Fatal("启动兜底应把与当前版本不符（3.12）的旧运行时整个清掉")
	}
	if exists(oldDir) {
		t.Fatal("换位残留的 _runtime.old-* 应被清理")
	}
	if !exists(filepath.Join(skillsDir, "user", "demo", "SKILL.md")) {
		t.Fatal("清理运行时不得碰到用户技能")
	}
}

func TestUpdateBlocksParsesRuntimeAndSkills(t *testing.T) {
	raw := `{"engine":{"version":"20261020-1","file":"engine.zip"},
	         "runtime":{"version":"py3.14.8","file":"runtime-py3.14.8.zip","sha256":"AB"},
	         "skills":{"version":"sk-1","file":"skills-sk-1.zip"},
	         "components":{"voice":{"version":"1.0.0","file":"voice.zip"}}}`
	var b updateBlocks
	if err := json.Unmarshal([]byte(raw), &b); err != nil {
		t.Fatal(err)
	}
	if b.Runtime == nil || b.Runtime.Version != "py3.14.8" || b.Runtime.File != "runtime-py3.14.8.zip" {
		t.Fatalf("runtime 块解析不对: %+v", b.Runtime)
	}
	if b.Skills == nil || b.Skills.Version != "sk-1" {
		t.Fatalf("skills 块解析不对: %+v", b.Skills)
	}
	// 老客户端只认 engine/components：多出来的字段不该影响它们的解析
	if b.Engine == nil || b.Components["voice"].Version != "1.0.0" {
		t.Fatal("engine/components 解析被破坏")
	}
}

// darwinRuntimeBlockReject：runtime 块只认纯 macOS 运行时——Windows 包
// （python/）、Linux 包（linux/）、混合包、缺 macos 的包都要给出可读理由
// 拒绝；纯 macos 包（含套一层目录的发布形态）放行。纯函数，全平台可测。
func TestDarwinRuntimeBlockReject(t *testing.T) {
	cases := []struct {
		name   string
		layout []string // 运行时根下的目录名（"__wrap__" 表示整体套一层）
		want   string   // 非空 = 期望拒绝（含理由关键词），空 = 期望放行
	}{
		{name: "纯 macOS 包放行", layout: []string{"macos"}, want: ""},
		{name: "Windows 运行时拒绝", layout: []string{"python"}, want: "Windows 运行时"},
		{name: "Linux 运行时拒绝", layout: []string{"linux"}, want: "Linux 运行时"},
		{name: "混合包拒绝", layout: []string{"python", "macos"}, want: "Windows 运行时"},
		{name: "缺 macos 拒绝", layout: []string{"some-dir"}, want: "没有 macOS 运行时"},
		{name: "套一层的纯 macos 包放行", layout: []string{"__wrap__"}, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for _, name := range tc.layout {
				if name == "__wrap__" {
					wrap := filepath.Join(root, "wrapped")
					if err := os.MkdirAll(filepath.Join(wrap, "macos", "bin"), 0755); err != nil {
						t.Fatal(err)
					}
					continue
				}
				if err := os.MkdirAll(filepath.Join(root, name), 0755); err != nil {
					t.Fatal(err)
				}
			}
			reason := darwinRuntimeBlockReject(root)
			if tc.want == "" && reason != "" {
				t.Fatalf("应放行，却被拒绝: %s", reason)
			}
			if tc.want != "" && (reason == "" || !strings.Contains(reason, tc.want)) {
				t.Fatalf("应拒绝（含 %q），实际: %q", tc.want, reason)
			}
		})
	}
}


// ditto --sequesterRsrc 会在 zip 里塞 __MACOSX（AppleDouble 资源叉目录）：
// 与 _runtime 并列时把「唯一子目录」判定顶掉，纯 macos 运行时被误拒
// （2026-12-13 实测）。__MACOSX 不算业务子目录——放行。
func TestDarwinRuntimeRejectIgnoresMacJunk(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"__MACOSX", filepath.Join("wrapped", "macos", "bin"), "wrapped"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0755); err != nil {
			t.Fatal(err)
		}
	}
	// __MACOSX 与业务目录并列（顶层两个目录）：唯一业务子目录仍是 wrapped
	if reason := darwinRuntimeBlockReject(root); reason != "" {
		t.Fatalf("带 __MACOSX 的纯 macos 包应放行，被拒: %s", reason)
	}
	// findRootWith 同口径：__MACOSX 不参与唯一子目录判定
	wrap := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wrap, "__MACOSX", "junk"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wrap, "_runtime", "macos", "bin"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wrap, "_runtime", "macos", "bin", "python3"), []byte("x"), 0755); err != nil {
		t.Fatal(err)
	}
	got, err := findRootWith(wrap, "macos/bin/python3")
	if err != nil || filepath.Base(got) != "_runtime" {
		t.Fatalf("findRootWith 应穿透 __MACOSX 找到 _runtime: %q %v", got, err)
	}
}

// copyDirKeepMode 保留可执行位与符号链接（copyDir 会洗成 0644 + 展开链接：
// mac 运行时 python3 失去执行位、冒烟必死——2026-12-13 最小包自举实测）。
func TestCopyDirKeepMode(t *testing.T) {
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "bin"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "bin", "python3.12"), []byte("elf"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "plain.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("python3.12", filepath.Join(src, "bin", "python3")); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "rt")
	if err := renameOrCopyKeepMode(src, dst); err != nil {
		t.Fatal(err)
	}
	st, err := os.Lstat(filepath.Join(dst, "bin", "python3.12"))
	if err != nil || st.Mode().Perm() != 0o755 {
		t.Fatalf("执行位应保留 0755: %v %o", err, st.Mode().Perm())
	}
	st, err = os.Lstat(filepath.Join(dst, "bin", "python3"))
	if err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("符号链接应原样保留: %v", err)
	}
	st, _ = os.Lstat(filepath.Join(dst, "plain.txt"))
	if st.Mode().Perm() != 0o644 {
		t.Fatalf("普通文件保持 0644: %o", st.Mode().Perm())
	}
}
