package main

// mcpinstall.go 的测试：带文件的 MCP 市场包落位（payload 复制 / 越界拒绝 /
// 纯配置包零动作）与走假市场的端到端（market.go case "mcp" → 落位 → 注册 →
// 响应带后续步骤）。pip/venv 那一段不进 CI：单测的包不带 requirements.txt
// （走「只落文件、不建 venv」分支），真装走手动入口 TestMCPInstallFromPackageNow。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeTestMCPPkgDir 造一个带文件的 MCP 包源目录：mcp.json 用相对 <id>/ 的路径
// （与市场上 4 个设计软件桥同一形态），payload 一个目录 + 一个文件；不带
// requirements.txt（带了就会真跑 venv+pip）。
func writeTestMCPPkgDir(t *testing.T, id, payloadJSON string) string {
	t.Helper()
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "src"), 0755)
	os.WriteFile(filepath.Join(dir, "src", "server.py"), []byte("print('hi')"), 0644)
	os.WriteFile(filepath.Join(dir, "addon.py"), []byte("# addon"), 0644)
	os.WriteFile(filepath.Join(dir, "mcp.json"),
		[]byte(`{"mcpServers":{"`+id+`":{"type":"stdio","command":"`+id+`\\server.py","args":["`+id+`\\src\\server.py"]}}}`), 0644)
	os.WriteFile(filepath.Join(dir, "install-manifest.json"), []byte(`{"id":"`+id+`","name":"测试桥","version":"1.0.0","payload":`+payloadJSON+`,"verify_import":[],"next":["装插件后点 Connect"]}`), 0644)
	return dir
}

func TestMCPInstallFromPackage(t *testing.T) {
	r := newTestMCPR(t)

	// 包里没有的 payload 条目 → 报错；只该有 <id>/ 一个目录、目录外无痕迹
	pkgBad := writeTestMCPPkgDir(t, "fake-bridge", `["src","addon.py","missing.txt"]`)
	if _, err := r.InstallFromPackage(pkgBad); err == nil || !strings.Contains(err.Error(), "missing.txt") {
		t.Fatalf("缺文件的 payload 应报错: %v", err)
	}
	if entries, _ := os.ReadDir(r.Root()); len(entries) != 1 || entries[0].Name() != "fake-bridge" {
		t.Fatalf("只该有 <id>/ 一个目录: %v", entries)
	}

	// 正常落位（重装同一 id，失败前复制的半截被整棵替换）：目录 + 文件到位、
	// 返回后续步骤；没有 requirements.txt → 不建 venv
	pkg := writeTestMCPPkgDir(t, "fake-bridge", `["src","addon.py"]`)
	notes, err := r.InstallFromPackage(pkg)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 || notes[0] != "装插件后点 Connect" {
		t.Fatalf("应返回 manifest.next 作为后续步骤: %v", notes)
	}
	dest := filepath.Join(r.Root(), "fake-bridge")
	for _, rel := range []string{"src/server.py", "addon.py"} {
		if !fileExists(filepath.Join(dest, filepath.FromSlash(rel))) {
			t.Errorf("payload 未落位: %s", rel)
		}
	}
	if fileExists(mcpVenvPython(dest)) {
		t.Error("无 requirements.txt 不该建 venv")
	}
	// 更新语义：payload 目录整棵替换——旧版多出来的文件不残留
	os.WriteFile(filepath.Join(dest, "src", "stale.py"), []byte("old"), 0644)
	if _, err := r.InstallFromPackage(pkg); err != nil {
		t.Fatal(err)
	}
	if fileExists(filepath.Join(dest, "src", "stale.py")) {
		t.Error("目录 payload 应整棵替换，旧文件应消失")
	}

	// 纯配置包（没有 install-manifest.json）：零动作、空提示
	notes, err = r.InstallFromPackage(t.TempDir())
	if err != nil || notes != nil {
		t.Fatalf("纯配置包应零动作: %v %v", notes, err)
	}

	// 坏清单：非法 id / 越界路径 / 指向包根 / 绝对路径 → 一律拒绝，不落位
	for name, man := range map[string]string{
		"bad id":    `{"id":"../x","payload":[]}`,
		"traversal": `{"id":"evil-1","payload":["../secret.txt"]}`,
		"root":      `{"id":"evil-2","payload":["."]}`,
		"absolute":  `{"id":"evil-3","payload":["C:\\Windows\\win.ini"]}`,
	} {
		p := t.TempDir()
		os.WriteFile(filepath.Join(p, "install-manifest.json"), []byte(man), 0644)
		if _, err := r.InstallFromPackage(p); err == nil {
			t.Errorf("%s: 应被拒绝", name)
		}
	}
	for _, bad := range []string{"evil-1", "evil-2", "evil-3"} {
		if fileExists(filepath.Join(r.Root(), bad)) {
			t.Errorf("被拒绝的包不该建目录 %s", bad)
		}
	}
}

// TestMarketMCPFilePackageInstall 端到端：市场里的带文件 MCP 包 → 落位到
// data/mcp-servers/<id>/ → 注册来源 market:<条目id> 的连接器 → 响应带后续
// 步骤；纯配置包照旧只注册、不落文件。
func TestMarketMCPFilePackageInstall(t *testing.T) {
	fm := newFakeMarket(t)
	a := newMCPTestApp(t, fm.srv.URL+"/market/manifest.json")
	a.MCPServers = InitMCPServers(a, a.Cfg.DataDir)
	fm.publish(t, "mcp", "fake-bridge", "1.0.0", writeTestMCPPkgDir(t, "fake-bridge", `["src","addon.py"]`), false)
	// 纯配置包：只有一个 mcp.json，http 形态
	cfgOnly := t.TempDir()
	os.WriteFile(filepath.Join(cfgOnly, "mcp.json"),
		[]byte(`{"mcpServers":{"cfg-only":{"type":"http","url":"https://x/mcp"}}}`), 0644)
	fm.publish(t, "mcp", "cfg-only", "1.0.0", cfgOnly, false)

	code, resp := callHandler(t, a.handleMarketInstall, "POST", "/api/market/install", `{"type":"mcp","id":"fake-bridge"}`)
	if code != 200 {
		t.Fatalf("带文件包安装失败: %d %v", code, resp)
	}
	dest := filepath.Join(a.MCPServers.Root(), "fake-bridge")
	if !fileExists(filepath.Join(dest, "src", "server.py")) || !fileExists(filepath.Join(dest, "addon.py")) {
		t.Fatalf("桥代码未落位到 %s", dest)
	}
	if !a.MCPServers.HasSource("market:fake-bridge") {
		t.Fatal("应注册来源 market:fake-bridge 的连接器")
	}
	if st := a.MCPServers.List()[0]; st.Command != `fake-bridge\server.py` {
		t.Fatalf("注册的 command 应保持包里的相对路径（按 mcp-servers 根解析）: %+v", st)
	}
	notes, _ := resp["notes"].([]any)
	if len(notes) != 1 || notes[0] != "装插件后点 Connect" {
		t.Fatalf("响应应带后续步骤: %v", resp["notes"])
	}

	code, resp = callHandler(t, a.handleMarketInstall, "POST", "/api/market/install", `{"type":"mcp","id":"cfg-only"}`)
	if code != 200 {
		t.Fatalf("纯配置包安装失败: %d %v", code, resp)
	}
	if _, has := resp["notes"]; has {
		t.Fatalf("纯配置包不该有 notes: %v", resp)
	}
	if !a.MCPServers.HasSource("market:cfg-only") || fileExists(filepath.Join(a.MCPServers.Root(), "cfg-only")) {
		t.Fatal("纯配置包只注册、不落文件")
	}
}

// TestMCPInstallFromPackageNow 手动实装入口（不入 CI）：JX_MCP_PKG_ZIP=<市场
// MCP 包 zip> 时走与市场安装完全同一条链路（installMarketEntry：解压 → 落位
// → venv+pip → 冒烟 → 注册），落在开发数据目录 data/ 下（JX_MCP_DATA_DIR 可改，
// 指到空目录即为「干净机器」），再握手列工具。
func TestMCPInstallFromPackageNow(t *testing.T) {
	zipPath := strings.TrimSpace(os.Getenv("JX_MCP_PKG_ZIP"))
	if zipPath == "" {
		t.Skip("set JX_MCP_PKG_ZIP=<market mcp package .zip> to run the real installer")
	}
	dataDir := strings.TrimSpace(os.Getenv("JX_MCP_DATA_DIR"))
	if dataDir == "" {
		dataDir = "data"
	}
	a := &App{}
	a.MCPServers = InitMCPServers(a, dataDir)
	id := strings.TrimSuffix(filepath.Base(zipPath), filepath.Ext(zipPath))
	_, extra, err := a.installMarketEntry(marketEntryIn{ID: id, Name: id, Version: "manual"}, "mcp", zipPath)
	if err != nil {
		t.Fatalf("安装失败: %v", err)
	}
	t.Logf("注册的连接器: %v；后续步骤: %v", extra["servers"], extra["notes"])
	names, _ := extra["servers"].([]string)
	for _, n := range names {
		tools, err := a.MCPServers.Test(n)
		if err != nil {
			t.Errorf("%s 连通测试失败: %v", n, err)
			continue
		}
		tn := []string{}
		for _, tl := range tools {
			tn = append(tn, tl.Name)
		}
		t.Logf("[%s] 已连接，工具 %d 个: %s", n, len(tools), strings.Join(tn, ", "))
	}
	a.MCPServers.ShutdownAll()
}
