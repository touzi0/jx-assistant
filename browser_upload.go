package main

// browser_click 的 upload_files（程序化文件上传）的路径准入策略。
//
// 为什么要有这一层：上传＝把本机文件的内容交给任意网站。工具是模型调的、页面
// 是任意站点——不设规则，它就成了「任意读文件并外传」的漏洞，而且比
// run_command 更隐蔽（没有命令日志、不走沙箱）。所以 fail closed：
//
//  1. 工作区内的文件：放行（AI 自己造的产物、用户上传的附件都在这里面）；
//  2. 工作区外：只有**用户在本会话里显式给过这个路径**才放行——判定标准是
//     用户消息原文提到过该路径（绝对路径，或 ~ 开头的家目录写法）。「显式
//     给出」的语义就是字面这个意思：用户说的，不是模型猜的；光说文件名不算
//     （否则模型能把任意同名文件塞给网站）；
//  3. 其余一律拒绝，错误文案说清为什么、以及怎么才放行。
//
// 不做的事：不解析符号链接做二次宽容、不按扩展名放行、不看「是不是用户刚
// 上传的」——文件真的存在 + 落在上面两类的路径里，才给。上传目录
// （<工作区>/.jxai/uploads）本身在工作区内，规则 1 已覆盖。

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// userPathMentionWindow 判定「用户显式给出」时回看的用户消息条数：够覆盖一
// 轮任务里用户给路径的那句话（路径通常在任务开头说一次，之后都是 AI 的活）。
const userPathMentionWindow = 20

// validateUploadFiles 校验并规范化 upload_files 清单（返回绝对路径）。空清单
// 是合法的（＝明确取消：页面的文件选择框收到空数组，与我们点「取消」等价）。
func validateUploadFiles(t *toolContext, files []string) ([]string, error) {
	if len(files) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(files))
	seen := map[string]bool{}
	for _, raw := range files {
		p := strings.TrimSpace(raw)
		if p == "" {
			return nil, fmt.Errorf("upload_files 里有空路径：上传要指明具体文件")
		}
		abs, err := t.resolve(p) // 相对路径按会话工作区解析（与 read/write 同口径）
		if err != nil {
			return nil, fmt.Errorf("upload_files 路径无效（%s）: %v", raw, err)
		}
		st, err := os.Stat(abs)
		if err != nil {
			return nil, fmt.Errorf("upload_files 里的文件不存在或读不了：%s", abs)
		}
		if st.IsDir() {
			// 选目录（<input webkitdirectory>）是合法形态，但只有页面开了
			// allowsDirectories 才收得下；这里放行，页面侧自己决定。
			if !t.inWorkspace(abs) && !userMentionedPath(t, abs) {
				return nil, uploadPathDenied(abs)
			}
		} else if !t.inWorkspace(abs) && !userMentionedPath(t, abs) {
			return nil, uploadPathDenied(abs)
		}
		if seen[abs] {
			continue
		}
		seen[abs] = true
		out = append(out, abs)
	}
	return out, nil
}

// uploadPathDenied 越界的统一拒绝文案：说清规则与两条出路（用户明说路径、或
// 把文件放进工作区），别让模型反复试。
func uploadPathDenied(abs string) error {
	return fmt.Errorf("拒绝上传工作区外的文件：%s（上传会把文件内容交给网页。工作区内的文件可直接上传；"+
		"工作区外的文件必须由用户在本会话里明确给出该路径才能上传——先请用户确认路径，或把文件复制/移动到工作区后再上传）",
		abs)
}

// userMentionedPath 用户在本会话里是否显式给过这个路径：回看最近若干条用户消息
// 原文是否提到它的绝对路径（或 ~ 家目录写法）。只认用户消息（role=user），模型
// 自己说的话不算数——否则「模型在回复里写一遍路径」就能自我授权。
func userMentionedPath(t *toolContext, abs string) bool {
	if t.app == nil || t.app.Store == nil || t.sess == nil || t.sess.ID == "" {
		return false
	}
	msgs, err := t.app.Store.Messages(t.sess.ID)
	if err != nil || len(msgs) == 0 {
		return false
	}
	forms := []string{abs, filepath.ToSlash(abs)}
	if home, herr := os.UserHomeDir(); herr == nil && home != "" {
		if rel, rerr := filepath.Rel(home, abs); rerr == nil && !strings.HasPrefix(rel, "..") {
			forms = append(forms, "~/"+filepath.ToSlash(rel), "~"+string(filepath.Separator)+rel)
		}
	}
	n := 0
	for i := len(msgs) - 1; i >= 0 && n < userPathMentionWindow; i-- {
		if msgs[i].Role != "user" {
			continue
		}
		n++
		text := msgs[i].Text()
		for _, f := range forms {
			if f != "" && strings.Contains(text, f) {
				return true
			}
		}
	}
	return false
}
