// MCP 上传单测（market_publish.go 的 MCP 部分）：先装后传在 MCP 上落成「从
// 本机已装的连接器出发，现场打成 mcp.json 包」——四类一致性（2026-12-14）里
// MCP 是最后补上的一类，这里把它的打包、元信息、发布表单、更新与自动更新钉住。
package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newMCPTestApp 在通用测试 App 上补 MCP 注册表（data/mcp-servers.json）。
func newMCPTestApp(t *testing.T, marketURL string) *App {
	t.Helper()
	a := newMarketTestApp(t, marketURL)
	a.MCPServers = InitMCPServers(a, a.Cfg.DataDir)
	return a
}

// addMCPServer 往注册表里放一条连接器（source 决定它在市场里的分组）。
func addMCPServer(t *testing.T, a *App, name, source, command string, args ...string) {
	t.Helper()
	err := a.MCPServers.Upsert(mcpServerEntry{
		Name: name, Description: "测试连接器", Enabled: true, Source: source,
		Command: command, Args: args,
	})
	if err != nil {
		t.Fatalf("放连接器 %s 失败: %v", name, err)
	}
}

func readZipFileMap(t *testing.T, data []byte) map[string]string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("包不是合法 zip: %v", err)
	}
	out := map[string]string{}
	for _, f := range zr.File {
		rc, _ := f.Open()
		b, _ := io.ReadAll(rc)
		rc.Close()
		out[f.Name] = string(b)
	}
	return out
}

// TestMCPPackListGroupsBySourceAndSkipsBuiltin 可发布清单：内置连接器不出现，
// 市场装的一包整体算一条（多服务器条目不拆开），其余逐个单列。
func TestMCPPackListGroupsBySourceAndSkipsBuiltin(t *testing.T) {
	a := newMCPTestApp(t, "")
	addMCPServer(t, a, "solo", "manual", "node", "solo.js")
	addMCPServer(t, a, "grp-a", "market:grp-entry", "node", "a.js")
	addMCPServer(t, a, "grp-b", "market:grp-entry", "node", "b.js")
	addMCPServer(t, a, "builtin-one", "builtin:cua", "cua-driver")

	list := a.mcpPackList()
	if len(list) != 2 {
		t.Fatalf("应有 2 个可发布包（solo + grp-entry），实际 %d: %+v", len(list), list)
	}
	byRef := map[string]mcpPackEntry{}
	for _, p := range list {
		byRef[p.Ref] = p
	}
	if _, ok := byRef["builtin-one"]; ok {
		t.Fatal("内置连接器不该出现在可发布清单里")
	}
	g, ok := byRef["grp-entry"]
	if !ok || len(g.Names) != 2 {
		t.Fatalf("市场装的两个连接器应合成一包: %+v", byRef)
	}
	if s, ok := byRef["solo"]; !ok || len(s.Names) != 1 {
		t.Fatalf("手工连接的应单列一条: %+v", byRef)
	}
}

// TestMCPPublishPackage 打包内容：mcp.json 里是标准 {"mcpServers":{名:定义}}，
// 定义字段（command/args/type/url）原样带走——另一台装下来才能注册成同样的连接器。
func TestMCPPublishPackage(t *testing.T) {
	a := newMCPTestApp(t, "")
	addMCPServer(t, a, "grp-a", "market:grp-entry", "node", "a.js", "--flag")
	addMCPServer(t, a, "grp-b", "market:grp-entry", "node", "b.js")

	data, meta, err := a.prepareMCPPublish("grp-entry")
	if err != nil {
		t.Fatalf("打包应成功: %v", err)
	}
	files := readZipFileMap(t, data)
	doc, ok := files["mcp.json"]
	if !ok {
		t.Fatalf("包里应有 mcp.json: %v", files)
	}
	var parsed struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(doc), &parsed); err != nil {
		t.Fatalf("mcp.json 不是合法 JSON: %v\n%s", err, doc)
	}
	if len(parsed.MCPServers) != 2 {
		t.Fatalf("应打包两个服务器: %s", doc)
	}
	if got := parsed.MCPServers["grp-a"]; got.Command != "node" || len(got.Args) != 2 {
		t.Fatalf("grp-a 的定义没带全: %+v", got)
	}
	if meta.ID != "grp-entry" {
		t.Fatalf("市场装的包 id 应取条目 id: %q", meta.ID)
	}
	if !strings.Contains(meta.Description, "2 个服务器") {
		t.Fatalf("多服务器包描述应写明个数: %q", meta.Description)
	}

	// 按市场包里的**成员名**发：整包一起打（包是发布的单位，拆开发另一台会缺伙伴）
	data, meta, err = a.prepareMCPPublish("grp-a")
	if err != nil {
		t.Fatalf("按成员名打包应成功（按整包处理）: %v", err)
	}
	if files := readZipFileMap(t, data); len(files) != 1 || files["mcp.json"] == "" {
		t.Fatalf("整包应只有一个 mcp.json: %v", files)
	}
	if meta.ID != "grp-entry" {
		t.Fatalf("按成员名发也应落在所属市场条目 id 上: %+v", meta)
	}

	// 独立连接器：id 与展示名都取连接器名
	addMCPServer(t, a, "solo", "manual", "node", "solo.js")
	data, meta, err = a.prepareMCPPublish("solo")
	if err != nil {
		t.Fatalf("单连接器打包应成功: %v", err)
	}
	if meta.ID != "solo" || meta.Name != "solo" {
		t.Fatalf("单连接器元信息不对: %+v", meta)
	}
	if files := readZipFileMap(t, data); len(files) != 1 || files["mcp.json"] == "" {
		t.Fatalf("单连接器包应只有 mcp.json: %v", files)
	}
}

// TestMCPPublishRejectsBuiltinAndMissing 内置连接器与没装的连接器都拒（与内置
// 组件/内置技能同一口径：随程序分发的东西不上市场）。
func TestMCPPublishRejectsBuiltinAndMissing(t *testing.T) {
	a := newMCPTestApp(t, "")
	addMCPServer(t, a, "builtin-one", "builtin:cua", "cua-driver")
	if _, _, err := a.prepareMCPPublish("builtin-one"); err == nil || !strings.Contains(err.Error(), "内置") {
		t.Fatalf("内置连接器应拒: %v", err)
	}
	if _, _, err := a.prepareMCPPublish("no-such"); err == nil || !strings.Contains(err.Error(), "没有已安装") {
		t.Fatalf("没装的连接器应拒: %v", err)
	}
}

// TestMCPPublishMetaEndpoint 前端弹层取元信息的端点（type=mcp&ref=…）。
func TestMCPPublishMetaEndpoint(t *testing.T) {
	a := newMCPTestApp(t, "")
	addMCPServer(t, a, "sw-mcp", "manual", "node", "sw.js")
	code, out := callHandler(t, a.handleMarketPublishMeta, "GET", "/api/market/publish-meta?type=mcp&ref=sw-mcp", "")
	if code != 200 {
		t.Fatalf("取元信息应成功: %d %v", code, out)
	}
	if out["id"] != "sw-mcp" {
		t.Fatalf("id 应为连接器名: %v", out)
	}
	// 缺 ref 参数：400 且说明要什么
	if code, _ := callHandler(t, a.handleMarketPublishMeta, "GET", "/api/market/publish-meta?type=mcp", ""); code != 400 {
		t.Fatalf("缺 ref 应 400，收到 %d", code)
	}
}

// TestMCPPublishPostsPackageToMarket 走后端发布端点：multipart 里 type=mcp、
// 包体就是 mcp.json 那份 zip、身份头照带。
func TestMCPPublishPostsPackageToMarket(t *testing.T) {
	fm := newFakePublishMarket(t)
	a := newPublishTestApp(t, fm.srv.URL+"/market/manifest.json")
	a.MCPServers = InitMCPServers(a, a.Cfg.DataDir)
	addMCPServer(t, a, "sw-mcp", "manual", "node", "sw.js", "--stdio")

	code, out := publishReq(t, a, map[string]any{
		"type": "mcp", "mcpRef": "sw-mcp", "id": "sw-mcp", "name": "SW 连接器",
		"version": "1.0.0", "description": "SolidWorks MCP", "tags": []string{"cad"},
	})
	if code != 200 {
		t.Fatalf("发布应成功: %d %v", code, out)
	}
	if fm.fields["type"] != "mcp" || fm.fields["id"] != "sw-mcp" || fm.fields["version"] != "1.0.0" {
		t.Fatalf("转发到市场的表单不对: %v", fm.fields)
	}
	if fm.user != "张三" || fm.device == "" {
		t.Fatalf("身份头没带全: user=%q device=%q", fm.user, fm.device)
	}
	files := readZipFileMap(t, fm.zip)
	if files["mcp.json"] == "" || !strings.Contains(files["mcp.json"], "sw.js") {
		t.Fatalf("转发出去的包应是带定义 mcp.json: %v", files)
	}
}

// TestMCPPublishIDAndVersionRules id 必须是市场能接受的形态；同版本号不得复用
// （与组件/插件同一口径：内容有变先升号）。
func TestMCPPublishIDAndVersionRules(t *testing.T) {
	fm := newFakePublishMarket(t)
	fm.entries["mcp"] = []marketEntryIn{{ID: "sw-mcp", Name: "SW", Version: "1.0.0"}}
	a := newPublishTestApp(t, fm.srv.URL+"/market/manifest.json")
	a.MCPServers = InitMCPServers(a, a.Cfg.DataDir)
	addMCPServer(t, a, "sw-mcp", "manual", "node", "sw.js")

	// 表单填了不合法 id（中文/空格）：400，且不打到市场服务器
	if code, out := publishReq(t, a, map[string]any{"type": "mcp", "mcpRef": "sw-mcp", "id": "中文 名"}); code != 400 {
		t.Fatalf("非法 id 应 400: %d %v", code, out)
	}
	// 同版本号重传：400 且提示升号
	code, out := publishReq(t, a, map[string]any{"type": "mcp", "mcpRef": "sw-mcp", "id": "sw-mcp", "version": "1.0.0"})
	if code != 400 || !strings.Contains(out["error"].(string), "升一号") {
		t.Fatalf("同版本应被拒: %d %v", code, out)
	}
	if fm.hits != 0 {
		t.Fatalf("被本地规则拦下的发布不该打到市场服务器（hits=%d）", fm.hits)
	}
}

// TestMCPInstallAndAutoUpdate MCP 条目的安装 → 更新 → 卸载（与另外三类同一套
// 记账），以及**自动更新四类一致**：清单版本一变，autoUpdateMarketItems 就把
// 本机连接器换到新版。
func TestMCPInstallAndAutoUpdate(t *testing.T) {
	fm := newFakeMarket(t)
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "mcp.json"),
		[]byte(`{"mcpServers":{"mk-conn":{"type":"stdio","command":"node","args":["v1.js"]}}}`), 0644)
	fm.publish(t, "mcp", "mk-conn", "1.0.0", src, false)
	a := newMCPTestApp(t, fm.srv.URL+"/market/manifest.json")
	a.Cfg.PublisherName = "张三"

	if code, resp := callHandler(t, a.handleMarketInstall, "POST", "/api/market/install", `{"type":"mcp","id":"mk-conn"}`); code != 200 {
		t.Fatalf("MCP 安装应成功: %d %v", code, resp)
	}
	if !a.MCPServers.HasSource("market:mk-conn") {
		t.Fatal("装完后注册表里应有来源 market:mk-conn 的连接器")
	}
	if _, ok := a.MCPServers.entryOf("mk-conn"); !ok {
		t.Fatal("连接器名应取自 mcp.json")
	}

	// 市场发新版：自动更新（每小时那条链路）应把它换掉
	src2 := t.TempDir()
	os.WriteFile(filepath.Join(src2, "mcp.json"),
		[]byte(`{"mcpServers":{"mk-conn":{"type":"stdio","command":"node","args":["v2.js"]}}}`), 0644)
	fm.publish(t, "mcp", "mk-conn", "1.1.0", src2, false)
	a.autoUpdateMarketItems()
	e, ok := a.MCPServers.entryOf("mk-conn")
	if !ok || len(e.Args) != 1 || e.Args[0] != "v2.js" {
		t.Fatalf("自动更新后应是 v2 定义，实际: %+v", e)
	}
	if rec := a.loadMarketRecs()["mcp:mk-conn"]; rec.Version != "1.1.0" {
		t.Fatalf("记账版本应更新到 1.1.0: %+v", rec)
	}

	// 卸载：按来源整组撤销
	if code, resp := callHandler(t, a.handleMarketUninstall, "POST", "/api/market/uninstall", `{"type":"mcp","id":"mk-conn"}`); code != 200 {
		t.Fatalf("MCP 卸载应成功: %d %v", code, resp)
	}
	if a.MCPServers.HasSource("market:mk-conn") {
		t.Fatal("卸载后不该还留着该来源的连接器")
	}
}

// TestMarketEntryInstalledCoversFourTypes 自动更新的「本机装着才更新」判定对
// 四类都成立（组件内置项与没装的条目必须为 false）。
func TestMarketEntryInstalledCoversFourTypes(t *testing.T) {
	a := newMCPTestApp(t, "")
	addMCPServer(t, a, "mk-conn", "market:mk-conn", "node", "x.js")
	if !a.marketItemInstalled("mcp", marketEntryIn{ID: "mk-conn"}, marketInstallRec{}) {
		t.Fatal("注册表里有该来源的连接器，应判定为已装")
	}
	if a.marketItemInstalled("mcp", marketEntryIn{ID: "other"}, marketInstallRec{}) {
		t.Fatal("没有对应来源的连接器，不该判定为已装")
	}
	if a.marketItemInstalled("skill", marketEntryIn{ID: "no-such"}, marketInstallRec{}) {
		t.Fatal("技能目录不在，不该判定为已装")
	}
	if a.marketItemInstalled("component", marketEntryIn{ID: "voice"}, marketInstallRec{}) {
		t.Fatal("组件没装，不该判定为已装")
	}
}
