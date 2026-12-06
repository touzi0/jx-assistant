package main

// 更新申请（2026-12「人人可发布更新」）客户端半边：发布端点多传 base / message 两个表单
// 字段，服务端转成更新申请的 request 响应与版本冲突的 code 原样透传给前端。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPublishPassesBaseAndRequestReply(t *testing.T) {
	var got map[string]string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/market/publish", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		got = map[string]string{}
		for _, k := range []string{"type", "id", "version", "base", "message"} {
			got[k] = r.FormValue(k)
		}
		w.Header().Set("Content-Type", "application/json")
		if r.FormValue("message") == "-conflict" {
			w.WriteHeader(409)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "市场里 other-skill 已是 v1.2.1：内容有变化请升版本号", "code": "same_version"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"request": map[string]any{"id": 9, "status": "pending", "baseVersion": "1.2.1", "proposedVersion": "1.2.2"},
			"message": "已提交更新申请，审核结果会通知你",
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	a := newPublishTestApp(t, srv.URL+"/market/manifest.json")
	installTestSkill(t, a, "other-skill", map[string]string{"SKILL.md": "---\nname: 别人的技能\ndescription: d\n---\n正文\n"})

	body := map[string]any{"type": "skill", "skillId": "other-skill", "id": "other-skill", "name": "别人的技能",
		"version": "1.2.2", "description": "d", "base": "1.2.1", "message": "修复导出表头错位"}
	code, out := publishReq(t, a, body)
	if code != 200 {
		t.Fatalf("提交更新申请应 200: %d %v", code, out)
	}
	req, _ := out["request"].(map[string]any)
	if req == nil || req["status"] != "pending" || req["baseVersion"] != "1.2.1" {
		t.Fatalf("request 应原样透传: %#v", out["request"])
	}
	if out["message"] != "已提交更新申请，审核结果会通知你" {
		t.Fatalf("message 应原样透传: %#v", out["message"])
	}
	if got["base"] != "1.2.1" || got["message"] != "修复导出表头错位" || got["version"] != "1.2.2" {
		t.Fatalf("multipart 应带 base/message: %#v", got)
	}

	// 版本冲突：状态码与 error / code 都要透传（前端按 error 文案提示）
	body["message"] = "-conflict"
	code, out = publishReq(t, a, body)
	if code != 409 || out["code"] != "same_version" {
		t.Fatalf("409 与 code 应透传: %d %v", code, out)
	}
	if e, _ := out["error"].(string); !strings.Contains(e, "升版本号") {
		t.Fatalf("error 文案应透传: %#v", out["error"])
	}

	// 不带 base / message：不往服务端写这两个字段（普通上传 / 老前端）
	delete(body, "base")
	delete(body, "message")
	body["version"] = "1.2.3"
	if code, _ = publishReq(t, a, body); code != 200 {
		t.Fatalf("不带 base/message 应正常: %d", code)
	}
	if got["base"] != "" || got["message"] != "" {
		t.Fatalf("没传就不该带字段: %#v", got)
	}
}
