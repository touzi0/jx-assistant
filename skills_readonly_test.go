package main

// 技能双目录（只读源 + 可写主目录）单测（skills.go / skill_manager.go /
// migrations.go 的 2026-12-13 改造）：安装目录只读（mac .app 装进
// /Applications 形态）时主目录落 <DataDir>/技能/、包内目录只读共享、
// 读合并可写优先、市场安装写主目录且不碰只读源、存量影子技能迁移。
//
// 只读形态的模拟：go test 的测试二进制在可写临时目录里运行，在它的旁边
// 造 技能/ 目录后 chmod 去掉写位——dirWritable 判定与 .app 只读安装一致
// （存在但写不进去）。同包测试串行执行（均未 t.Parallel），造目录/恢复
// 权限/清理都在单个测试函数内闭环，不外溢。

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// makeReadonlySkillsExeSide 在测试二进制旁造一个只读的 技能/ 目录（只读
// 安装形态的最小模拟），返回其绝对路径；测试结束恢复权限并删除。root 下
// chmod 不阻写（个别 CI 形态），直接跳过整个测试。
func makeReadonlySkillsExeSide(t *testing.T) string {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root 下目录权限位不构成只读，跳过只读安装形态模拟")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ro := filepath.Join(filepath.Dir(exe), "技能")
	if dirExists(ro) { // 上一个测试没清干净（防御）：先清场
		_ = os.Chmod(ro, 0755)
		_ = os.RemoveAll(ro)
	}
	t.Cleanup(func() {
		_ = os.Chmod(ro, 0755)
		_ = os.RemoveAll(ro)
	})
	return ro
}

func writeSkillMD(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

// TestSkillsDirReadOnlyInstallShape 只读安装形态的解析与读合并：
//   - 主目录落 <DataDir>/技能/（且不释放内嵌母本——只读源在场时无必要）；
//   - readonlySkillsDir 命中包内目录；内置技能从只读源读到；
//   - 主目录出现同名（用户装/热更）后可写优先，覆盖只读源；
//   - 显式配置 skillsDir 时单目录语义：只读源不启用。
func TestSkillsDirReadOnlyInstallShape(t *testing.T) {
	ro := makeReadonlySkillsExeSide(t)
	writeSkillMD(t, filepath.Join(ro, "pdf"), "---\nname: pdf\ndescription: 基线\n---\n基线正文")
	os.WriteFile(filepath.Join(ro, "pdf", "manifest.json"),
		[]byte(`{"id":"pdf","name":"pdf","version":"1","entry":"scripts/x.py"}`), 0644)
	os.Chmod(ro, 0555) // 只读安装形态

	a := &App{Cfg: &Config{DataDir: t.TempDir()}}
	dir, err := a.SkillsDir()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(a.Cfg.DataDir, "技能")
	if dir != want {
		t.Fatalf("主目录应落数据区: %s != %s", dir, want)
	}
	if got := a.readonlySkillsDir(); got != ro {
		t.Fatalf("只读源应命中包内目录: %q != %q", got, ro)
	}
	if dirExists(dir) {
		t.Fatal("有只读源时不应释放内嵌母本（主目录保持不存在，首个写操作按需创建）")
	}
	// 内置技能读合并：主目录没有 → 只读源
	if got, err := a.readSkillGuide("pdf"); err != nil || !strings.Contains(got, "基线正文") {
		t.Fatalf("内置技能应从只读源读到: %v %q", err, got)
	}
	// 用户技能目录创建在可写主目录下
	userDir, err := a.userSkillsDir()
	if err != nil || userDir != filepath.Join(want, "user") {
		t.Fatalf("用户技能目录应在可写主目录: %v %s", err, userDir)
	}

	// 主目录出现同名技能（用户覆盖内置/热更落点）：可写优先
	writeSkillMD(t, filepath.Join(want, "pdf"), "---\nname: pdf\ndescription: 新版\n---\n新版正文")
	if got, err := a.readSkillGuide("pdf"); err != nil || !strings.Contains(got, "新版正文") {
		t.Fatalf("同名时应主目录优先: %v %q", err, got)
	}

	// 显式配置 skillsDir：单目录语义，只读源不启用（用户指定了就是全部）
	a2 := &App{Cfg: &Config{DataDir: t.TempDir(), SkillsDir: t.TempDir()}}
	if got, err := a2.SkillsDir(); err != nil || got != a2.Cfg.SkillsDir {
		t.Fatalf("显式配置应原样生效: %v %s", err, got)
	}
	if a2.readonlySkillsDir() != "" {
		t.Fatal("显式配置 skillsDir 时不启用只读源")
	}
}

// TestSkillsDirWritableExeSideUnchanged 回归：exe 旁技能目录可写（开发 /
// Windows 便携 / 旧 mac 桌面可写位置）时主目录仍是 exe 旁那棵——读写同
// 目录、无只读源，行为与历史完全一致。
func TestSkillsDirWritableExeSideUnchanged(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	side := filepath.Join(filepath.Dir(exe), "技能")
	if dirExists(side) {
		_ = os.RemoveAll(side)
	}
	t.Cleanup(func() { _ = os.RemoveAll(side) })
	os.MkdirAll(filepath.Join(side, "pdf"), 0755) // 可写

	a := &App{Cfg: &Config{DataDir: t.TempDir()}}
	dir, err := a.SkillsDir()
	if err != nil {
		t.Fatal(err)
	}
	if dir != side {
		t.Fatalf("exe 旁可写时应沿用原目录: %s != %s", dir, side)
	}
	if a.readonlySkillsDir() != "" {
		t.Fatal("可写安装目录不应产生只读源")
	}
}

// TestMarketSkillInstallsToWritableWithReadonlySource 验收 ①/② 的机制层：
// 只读源在场（包内有 技能/）时，市场安装/覆盖更新全部落可写主目录
// （<DataDir>/技能/user/），只读源一个字节不动（mtime 不变、内容不变）。
func TestMarketSkillInstallsToWritableWithReadonlySource(t *testing.T) {
	ro := makeReadonlySkillsExeSide(t)
	writeSkillMD(t, filepath.Join(ro, "user", "old-shadow"), "---\nname: 旧影子\ndescription: x\n---\n影子")
	os.Chmod(ro, 0555)

	fm := newFakeMarket(t)
	fm.publish(t, "skill", "mk-skill", "1.0.0", writeVersionedSkillSrc(t, "1.0.0"), false)
	a := &App{Cfg: &Config{DataDir: t.TempDir(), MarketURL: fm.srv.URL + "/market/manifest.json"}}
	roStat, _ := os.Stat(ro)

	if code, resp := callHandler(t, a.handleMarketInstall, "POST", "/api/market/install", `{"type":"skill","id":"mk-skill"}`); code != 200 {
		t.Fatalf("市场安装应成功: %d %v", code, resp)
	}
	main := filepath.Join(a.Cfg.DataDir, "技能", "user", "mk-skill")
	if raw, err := os.ReadFile(filepath.Join(main, "SKILL.md")); err != nil || !strings.Contains(string(raw), "1.0.0") {
		t.Fatalf("技能应装到可写主目录: %v", err)
	}
	// 覆盖更新（1.1.0）同样落主目录、生效
	fm.publish(t, "skill", "mk-skill", "1.1.0", writeVersionedSkillSrc(t, "1.1.0"), false)
	if code, resp := callHandler(t, a.handleMarketInstall, "POST", "/api/market/install", `{"type":"skill","id":"mk-skill"}`); code != 200 {
		t.Fatalf("市场覆盖更新应成功: %d %v", code, resp)
	}
	if raw, _ := os.ReadFile(filepath.Join(main, "SKILL.md")); !strings.Contains(string(raw), "1.1.0") {
		t.Fatalf("覆盖更新后应读到新版: %s", raw)
	}
	// 只读源未被改动：mtime 与内容原样
	if after, err := os.Stat(ro); err != nil || !after.ModTime().Equal(roStat.ModTime()) {
		t.Fatalf("只读源 mtime 应不变: %v → %v (%v)", roStat.ModTime(), after, err)
	}
	if _, err := os.Stat(filepath.Join(ro, "user", "mk-skill")); !os.IsNotExist(err) {
		t.Fatal("只读源不应长出市场技能目录")
	}
	// 装进主目录的技能能被清单看到（listSkills 走主目录）
	list, err := a.listSkills()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range list.User {
		if s.ID == "mk-skill" && strings.Contains(s.Description, "市场") {
			found = true
		}
	}
	if !found {
		t.Fatalf("市场技能应出现在用户技能清单: %#v", list.User)
	}
	// 只读源里的旧影子（迁移未跑/失败的兜底）也能看到——读合并
	shadow := false
	for _, s := range list.User {
		if s.ID == "old-shadow" {
			shadow = true
		}
	}
	if !shadow {
		t.Fatalf("只读源的影子技能应兜底可见: %#v", list.User)
	}
}

// TestMigrateSkillsFromReadonly 一次性迁移（20261213.skills-from-readonly）：
// .app 可写时代装进包内的用户技能复制到可写主目录（源删不动、原样保留）；
// 主目录已有同名不覆盖；泄漏名单技能没有市场记账的不搬（口径同 purge）；
// 只读源里的旧迁移账本合并进视图（已跑过的一次性任务不重跑）。
func TestMigrateSkillsFromReadonly(t *testing.T) {
	ro := makeReadonlySkillsExeSide(t)
	writeSkillMD(t, filepath.Join(ro, "user", "my-skill"), "---\nname: 我的\ndescription: d\n---\n正文")
	writeSkillMD(t, filepath.Join(ro, "user", "jxmes-master"), "---\nname: 泄漏\n description: d\n---\n正文") // 泄漏名单、无市场记账
	writeSkillMD(t, filepath.Join(ro, "user", "com-probe"), "---\nname: 泄漏2\ndescription: d\n---\n正文")
	os.WriteFile(filepath.Join(ro, migrationsFileName),
		[]byte(`{"20261030.purge-leaked-skills":"2026-10-30T12:00:00+08:00"}`), 0644)
	os.Chmod(ro, 0555)

	dataDir := t.TempDir()
	// 市场记账：com-probe 是市场正式安装的（豁免泄漏清理与跳过搬运）
	os.MkdirAll(dataDir, 0755)
	os.WriteFile(filepath.Join(dataDir, "market_installed.json"),
		[]byte(`{"skill:com-probe":{"version":"1.0","key":"com-probe","installedAt":"2026-12-01T10:00:00+08:00"}}`), 0644)

	a := &App{Cfg: &Config{DataDir: dataDir}}
	a.runMigrations()
	main := filepath.Join(dataDir, "技能", "user")
	if raw, err := os.ReadFile(filepath.Join(main, "my-skill", "SKILL.md")); err != nil || !strings.Contains(string(raw), "正文") {
		t.Fatalf("普通用户技能应搬到主目录: %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(main, "com-probe", "SKILL.md")); err != nil || !strings.Contains(string(raw), "正文") {
		t.Fatalf("市场正式安装的泄漏名单技能应豁免搬运: %v", err)
	}
	if dirExists(filepath.Join(main, "jxmes-master")) {
		t.Fatal("泄漏名单且无市场记账的技能不应搬运（搬运即二次扩散）")
	}
	// 只读源原样保留（只读删不动），旧账本合并进视图：purge 已记账，不再重跑
	if !dirExists(filepath.Join(ro, "user", "jxmes-master")) {
		t.Fatal("只读源的影子目录应原样保留")
	}
	recs := a.loadMigrationRecs()
	if _, ok := recs["20261030.purge-leaked-skills"]; !ok {
		t.Fatalf("只读源旧账本应合并进视图: %#v", recs)
	}
	if _, ok := recs["20261213.skills-from-readonly"]; !ok {
		t.Fatalf("新迁移应记账（幂等，下轮跳过）: %#v", recs)
	}
	// 幂等：再跑一遍不重复复制、不报错
	a2 := &App{Cfg: &Config{DataDir: dataDir}}
	a2.runMigrations()
}

// TestRuntimeExeCandidatesOrder 运行时候选顺序：主目录 _runtime 优先、只读
// 基线兜底（runtimePyInside 平台形态）；exeInReadonlyRuntime 只认只读源内
// 的解释器。
func TestRuntimeExeCandidatesOrder(t *testing.T) {
	ro := makeReadonlySkillsExeSide(t)
	os.MkdirAll(filepath.Join(ro, "_runtime"), 0755)
	os.Chmod(ro, 0555)

	dataDir := t.TempDir()
	a := &App{Cfg: &Config{DataDir: dataDir}}
	cands := a.runtimeExeCandidates()
	if len(cands) != 2 {
		t.Fatalf("应有两个候选: %#v", cands)
	}
	if want := runtimePyInside(filepath.Join(dataDir, "技能", "_runtime")); cands[0] != want {
		t.Fatalf("首选应是主目录: %s != %s", cands[0], want)
	}
	if want := runtimePyInside(filepath.Join(ro, "_runtime")); cands[1] != want {
		t.Fatalf("次选应是只读基线: %s != %s", cands[1], want)
	}
	if !a.exeInReadonlyRuntime(runtimePyInside(filepath.Join(ro, "_runtime"))) {
		t.Fatal("只读基线内的解释器应判定为只读")
	}
	if a.exeInReadonlyRuntime(runtimePyInside(filepath.Join(dataDir, "技能", "_runtime"))) {
		t.Fatal("主目录内的解释器不应判定为只读")
	}
	if a.exeInReadonlyRuntime("/usr/bin/python3") {
		t.Fatal("系统解释器不属于只读源")
	}
}

// TestMarketInstallZipPath 独立于 HTTP 的安装落点直测（installMarketSkillZip
// 直接吃 zip）：zip 由本地构造，验证只读源在场时安装仍成功且只写主目录。
func TestMarketInstallZipPath(t *testing.T) {
	ro := makeReadonlySkillsExeSide(t)
	os.MkdirAll(filepath.Join(ro, "pdf"), 0755)
	os.Chmod(ro, 0555)

	tmp := t.TempDir()
	zipPath := filepath.Join(tmp, "pkg.zip")
	zf, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	w, err := zw.Create("SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte("---\nname: 直装\ndescription: d\n---\n正文"))
	zw.Close()
	zf.Close()

	a := &App{Cfg: &Config{DataDir: t.TempDir()}}
	if _, err := a.installMarketSkillZip(marketEntryIn{ID: "zip-skill", Version: "1.0.0"}, zipPath); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join(a.Cfg.DataDir, "技能", "user", "zip-skill", "SKILL.md")); err != nil {
		t.Fatalf("应装到可写主目录: %v", err)
	} else if !strings.Contains(string(raw), "正文") {
		t.Fatalf("内容不对: %s", raw)
	}
	// 只读源不被触碰：没有 zip-skill 目录
	if _, err := os.Stat(filepath.Join(ro, "user", "zip-skill")); !os.IsNotExist(err) {
		t.Fatal("只读源不应被写入")
	}
}
