package main

// browser_upload_progress.go —— 网页上传的进度观测（browser_click 的
// upload_files 用到）。
//
// 为什么要有它（2026-12-14 用户的实况）：上传是**页面自己的** XHR/Fetch 在
// 发字节，WebView/CDP 原生层都拿不到进度——AI 把文件交给页面后只能干等
// （实测 335 MB 等了 5 分多钟，中间零反馈）。浏览器对页面上传进度唯一可观测
// 的位置在页面里（xhr.upload 的 progress 事件、fetch 的完成回调），所以这里
// 往页面注入一段钩子，**把页面自己量到的字节数集中到一个可读的全局量**上：
//   window.__jxUpload = {stage, received, total, name, via, error, items…}
// Go 侧只需定期读这一个 JSON（一次 evaluateJavaScript / Runtime.evaluate）。
//
// 三条设计口径：
//  1. **钩子只记账，不拦不改**：XHR 仍然是原来的 send/回调，只是挂上
//     progress/load/error 三个监听；站点行为与不注入时完全一致。
//  2. **进度进 transfer 事件族**（transfer.go，dir=up），不另立事件：顶部
//     那条传输进度条就是用户要看的东西，上传与下载同款。
//  3. **读数与上报分离**：页面里那份 __jxUpload 同时是 browser_evaluate 的
//     观测点（AI 想中途看百分比，一条 browser_evaluate 就能读到），Go 侧的
//     轮询只是把它转成事件推给前端。
//
// 已知边界（浏览器能力限制，如实告知，不假装支持）：fetch 上传拿不到中途
// 字节进度（Fetch 规范没有上传进度事件），只能报开始与结束；Service Worker
// 接管站点后请求在 SW 里发出，页面侧同样观测不到。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// uploadHookJS 页面侧进度钩子（幂等：重复注入只返回 already）。
// 记账对象挂在 window.__jxUpload，字段与 Go 的 pageUploadState 一一对应。
const uploadHookJS = `(function(){
  if (window.__jxUploadHooked) return 'already';
  window.__jxUploadHooked = 1;
  var st = window.__jxUpload = {seq:0, active:0, received:0, total:0, name:'', stage:'idle',
    via:'', error:'', startedAt:0, updatedAt:0, items:{}, progressUnsupported:0};
  function sum(){
    var recv=0,tot=0,act=0,done=0,n=0,err='';
    for (var k in st.items){
      var x=st.items[k]; n++;
      recv += x.received||0; tot += x.total||0;
      if (x.stage==='active') act++;
      else if (x.stage==='done') done++;
      if (x.err && !err) err = x.err;
    }
    st.received=recv; st.total=tot; st.count=n; st.updatedAt=Date.now();
    if (act>0) st.stage='active';
    else if (n>0 && done===n) st.stage='done';
    else if (err) st.stage='error';
    return st;
  }
  // 从请求体里认出要上传的文件：FormData 里的 File/Blob，或直接一个 File/Blob。
  function stats(body){
    try{
      if(!body) return null;
      var tot=0,n=0,nm='';
      if(typeof FormData!=='undefined' && body instanceof FormData){
        var it=body.entries(), r=it.next();
        while(!r.done){
          var v=r.value[1];
          if(typeof File!=='undefined' && v instanceof File){tot+=v.size;n++;nm=nm||v.name;}
          else if(typeof Blob!=='undefined' && v instanceof Blob){tot+=v.size;n++;}
          r=it.next();
        }
        return n?{total:tot,count:n,name:nm}:null;
      }
      if(typeof File!=='undefined' && body instanceof File) return {total:body.size,count:1,name:body.name};
      if(typeof Blob!=='undefined' && body instanceof Blob) return {total:body.size,count:1,name:''};
    }catch(e){}
    return null;
  }
  function begin(via,info){
    var id=++st.seq;
    st.items[id]={name:info.name||('文件'+id),total:info.total||0,received:0,via:via,stage:'active',err:''};
    st.active=id; st.via=via;
    if(info.name) st.name=info.name;
    if(!st.startedAt) st.startedAt=Date.now();
    st.error='';
    sum();
    return id;
  }
  function finish(id,stage,err){
    var it=st.items[id];
    if(!it) return;
    if(stage==='done' && it.total>0) it.received=it.total;
    it.stage=stage;
    if(err){ it.err=String(err); st.error=String(err); }
    if(st.active===id) st.active=0;
    sum();
  }
  // 记录「页面真的收到了文件」这件事：file input 的 change 事件。站点常在拿到
  // 文件后立刻清空 input（Dropzone 等），靠事后读 input.files 会读成 0——证据
  // 记在事件发生的那一刻。
  try{
    document.addEventListener('change', function(e){
      var t=e.target;
      if(!t || t.tagName!=='INPUT' || String(t.type).toLowerCase()!=='file') return;
      var fs=Array.prototype.slice.call(t.files||[]);
      window.__jxPick={n:fs.length,names:fs.map(function(f){return f.name;}),id:t.id||'',at:Date.now()};
    }, true);
  }catch(e){}
  // 一次上传开始前清账：上一次留下的 done/字节数不能当成本次的结果。
  window.__jxUploadReset=function(){
    st.items={}; st.seq=0; st.active=0; st.stage='idle'; st.received=0; st.total=0;
    st.startedAt=0; st.updatedAt=0; st.error=''; st.name=''; st.via=''; st.count=0;
    window.__jxPick=null;
    return 'reset';
  };
  var XS=XMLHttpRequest.prototype.send;
  XMLHttpRequest.prototype.send=function(body){
    try{
      var info=stats(body);
      if(info){
        var xhr=this, id=begin('xhr',info);
        try{
          if(this.upload) this.upload.addEventListener('progress',function(e){
            var it=st.items[id]; if(!it) return;
            it.received=e.loaded||0;
            if(e.lengthComputable && e.total) it.total=e.total;
            sum();
          });
        }catch(e){}
        try{ this.addEventListener('load',function(){finish(id,'done');}); }catch(e){}
        try{ this.addEventListener('error',function(){finish(id,'error','网络错误');}); }catch(e){}
        try{ this.addEventListener('abort',function(){finish(id,'error','请求被取消');}); }catch(e){}
      }
    }catch(e){}
    return XS.apply(this,arguments);
  };
  var F=window.fetch;
  if(typeof F==='function'){
    window.fetch=function(){
      var info=null;
      try{ var init=arguments[1]; info=stats(init && init.body); }catch(e){}
      if(!info) return F.apply(this,arguments);
      var id=begin('fetch',info);
      st.items[id].progressUnsupported=1; st.progressUnsupported=1;
      var p=F.apply(this,arguments);
      try{ p.then(function(){finish(id,'done');}, function(e){finish(id,'error',(e&&e.message)||'网络错误');}); }catch(e){}
      return p;
    };
  }
  return 'hooked';
})()`

// pageUploadState 页面侧上传记账的快照（window.__jxUpload 的 JSON 形态）。
type pageUploadState struct {
	Stage    string  `json:"stage"` // idle|active|done|error
	Received float64 `json:"received"`
	Total    float64 `json:"total"`
	Name     string  `json:"name"`
	Via      string  `json:"via"` // xhr|fetch
	Error    string  `json:"error"`
	Active   float64 `json:"active"`
	Count    float64 `json:"count"`     // 已登记的上传请求数（多文件站点常常一次文件一个请求）
	Updated  float64 `json:"updatedAt"` // 最后一次记账时间（页面时钟，ms）
	Started  float64 `json:"startedAt"`
	NoProg   float64 `json:"progressUnsupported"` // fetch 上传：拿不到中途字节
}

// installUploadHook 注入进度钩子并清账。必须先于「把文件交给页面」执行——页面
// 收到文件的那一刻就会发请求，钩子晚一步就只能看到「什么都没发生」；清账是为了
// 不把上一次上传留下的 done/字节数当成本次结果。
func installUploadHook(t browserTarget) error {
	if _, err := t.Evaluate(uploadHookJS); err != nil {
		return fmt.Errorf("注入上传进度钩子失败: %w", err)
	}
	if _, err := t.Evaluate(`window.__jxUploadReset?window.__jxUploadReset():null`); err != nil {
		return fmt.Errorf("重置上传进度记账失败: %w", err)
	}
	return nil
}

// readPageUpload 读页面侧上传记账（没有钩子/没在本轮导航里点过＝ok=false）。
func readPageUpload(t browserTarget) (pageUploadState, bool) {
	v, err := t.Evaluate(`JSON.stringify(window.__jxUpload || null)`)
	if err != nil {
		return pageUploadState{}, false
	}
	s, ok := v.(string)
	if !ok || s == "" || s == "null" {
		return pageUploadState{}, false
	}
	var st pageUploadState
	if json.Unmarshal([]byte(s), &st) != nil {
		return pageUploadState{}, false
	}
	return st, true
}

// uploadProgressProbe 给 browser_evaluate 的便捷读数（AI 中途看进度用）：
// 返回一句人读的进度描述，也可以直接读 window.__jxUpload 的原始 JSON。
const uploadProgressProbe = `JSON.stringify(window.__jxUpload || null)`

// uploadBytesText 字节数的人读形式（进度说明用）。
func uploadBytesText(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// uploadFilesText 文件清单的人读摘要（说明里给用户看是哪几个文件）。
func uploadFilesText(files []string) string {
	names := make([]string, 0, len(files))
	for _, f := range files {
		names = append(names, filepath.Base(f))
	}
	return strings.Join(names, "、")
}

// uploadLocalTotal 本地文件总字节（进度条的段容量：页面还没报 total 时先按
// 本机实际大小显示，页面报到 lengthComputable 的真实 total 后再以后者为准）。
func uploadLocalTotal(files []string) int64 {
	var n int64
	for _, f := range files {
		if fi, err := os.Stat(f); err == nil {
			n += fi.Size()
		}
	}
	return n
}

// browserUploadWatch 观测这次点击之后的页面上传：把页面量到的字节数转成
// transfer 事件（dir=up，顶部进度条），并返回给模型读的结论。
//
// wait 是工具层愿意同步等多久：等到上传收口就返回「完成/失败＋耗时」；
// 等不到就返回当前进度，观测继续在后台跑（进度条不断、传完自动收），AI 想
// 随时看一条 browser_evaluate 读 window.__jxUpload 即可。wait<=0 表示不等待。
//
// 「页面压根没发上传请求」（点到的元素不触发选择框、或站点根本不走 XHR）
// 在 4 秒宽限后如实收口，不让工具白等满整个 wait。
func browserUploadWatch(t browserTarget, app *App, files []string, wait time.Duration) string {
	if wait < 0 {
		wait = 0
	}
	started := time.Now()
	names := uploadFilesText(files)
	localTotal := uploadLocalTotal(files)
	title := "上传 " + names
	if len(files) > 1 {
		title = fmt.Sprintf("上传 %d 个文件（%s）", len(files), names)
	}
	o := &uploadObserver{
		t: t, app: app, names: names, want: len(files), started: started,
		id: fmt.Sprintf("browser-upload-%d", started.UnixNano()), title: title, total: localTotal,
	}
	grace := started.Add(4 * time.Second) // 「页面压根没发请求」的判定宽限
	deadline := started.Add(wait)
	for {
		st, ok := readPageUpload(t)
		note, finished, seen := o.step(st, ok)
		if finished {
			return note
		}
		now := time.Now()
		switch {
		case seen && now.After(deadline):
			go o.runUntilDone() // 上传比工具等待长：交后台盯着，进度条继续
			return o.progressText(st)
		case seen:
		case now.After(grace):
			o.finish("error", "页面没有发起上传请求")
			return "；页面侧未观测到上传请求（文件已交给页面，但页面没有发出带文件的 XHR/fetch）——" +
				"若该站点用 Service Worker 或非 XHR 通道上传，页面侧拿不到字节进度；可 browser_evaluate 读 window.__jxUpload 进一步确认"
		case wait == 0 && now.After(deadline.Add(time.Second)):
			go o.runUntilDone()
			return "；文件已交给页面，页面尚未发出上传请求（观测在后台继续：进度条出现即说明页面开始上传、传完自动归零；15 秒内没动静则按「页面没发起上传」收掉）"
		}
		time.Sleep(400 * time.Millisecond)
	}
}

// uploadObserver 一次上传的观测器：把页面侧记账转成 transfer 事件（dir=up），
// 同步阶段与后台阶段共用同一套判据。
type uploadObserver struct {
	t       browserTarget
	app     *App
	id      string
	title   string // 进度条标题
	total   int64  // 本地文件总字节（页面还没报 total 时的段容量）
	shown   bool   // 进度条已挂上（页面真发起上传时才挂，免得空占唯一的传输会话）
	names   string
	want    int // 本次交出去的文件个数（多文件站点一个文件一个请求，请求数齐了才算真完）
	started time.Time
	lastAct time.Time // 最后一次看到 active 的时刻（done 之后判断「是不是真的传完了」）
	count   int
}

// step 读一次页面状态并上账：finished=true 表示已收口（note 是人读结论）。
func (o *uploadObserver) step(st pageUploadState, ok bool) (note string, finished, seen bool) {
	if !ok {
		return "", false, o.count > 0
	}
	received, total := int64(st.Received), int64(st.Total)
	if st.Stage == "active" || received > 0 {
		seen = true
		o.lastAct = time.Now()
	}
	if int(st.Count) > o.count {
		o.count = int(st.Count)
		o.lastAct = time.Now()
	}
	if seen && !o.shown {
		o.begin()
	}
	if o.shown && seen {
		o.app.transferTick(received, total)
	}
	switch st.Stage {
	case "done":
		// 多文件串行上传：中途也会有「全 done」的瞬间，请求数没齐就再等一拍
		if o.count < o.want && time.Since(o.lastAct) < 2*time.Second {
			return "", false, seen
		}
		summary := fmt.Sprintf("上传完成：%s，共 %s，用时 %s（页面侧 %s 报告）",
			o.names, uploadBytesText(received), time.Since(o.started).Round(100*time.Millisecond), uploadViaText(st.Via))
		if o.count > 0 && o.count < o.want {
			summary += fmt.Sprintf("；页面只发出了 %d 个上传请求（交出去 %d 个文件）", o.count, o.want)
		}
		o.finish("done", summary)
		return "；" + summary, true, seen
	case "error":
		reason := st.Error
		if reason == "" {
			reason = "页面侧报告请求失败"
		}
		o.finish("error", reason)
		return fmt.Sprintf("；上传失败：%s（已传 %s，页面侧 %s 报告）", reason, uploadBytesText(received), uploadViaText(st.Via)), true, seen
	}
	return "", false, seen
}

// begin 页面真的发起上传时才挂进度条：页面没发请求（站点走 Service Worker、
// 或点到的元素根本不触发上传）就不该占掉「同时只有一条」的传输会话。
func (o *uploadObserver) begin() {
	if o.app == nil || o.shown {
		return
	}
	o.shown = o.app.transferBegin(o.id, o.title, "up", []transferSeg{{ID: "up", Name: o.names, Size: o.total}})
	if o.shown {
		o.app.transferSegStart("up")
	}
}

// progressText 同步等不到收口时的说明（后台观测继续）。
func (o *uploadObserver) progressText(st pageUploadState) string {
	rate := int64(float64(st.Received) / max(time.Since(o.started).Seconds(), 1))
	progress := fmt.Sprintf("已传 %s（总大小未知）", uploadBytesText(int64(st.Received)))
	if st.Total > 0 {
		progress = fmt.Sprintf("%.0f%%：%s / %s，平均 %s/s",
			100*st.Received/st.Total, uploadBytesText(int64(st.Received)),
			uploadBytesText(int64(st.Total)), uploadBytesText(rate))
	}
	if st.NoProg > 0 {
		progress += "，fetch 上传浏览器不暴露中途字节，只有开始/结束"
	}
	return fmt.Sprintf("；上传仍在进行：%s —— 顶部传输进度条继续走；想看当前进度可 browser_evaluate 读 window.__jxUpload 的原始 JSON（传完自动归零）", progress)
}

// runUntilDone 后台继续观测到收口（上传比工具等待长时用：进度条不半路消失）。
// 三条收口兜底，绝不让进度条挂着不走：页面 15 秒内没发起请求、传着传着 2 分钟
// 没动静、或整整 30 分钟没收口。
func (o *uploadObserver) runUntilDone() {
	deadline := o.started.Add(30 * time.Minute)
	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()
	for range ticker.C {
		st, ok := readPageUpload(o.t)
		if _, finished, _ := o.step(st, ok); finished {
			return
		}
		now := time.Now()
		switch {
		case o.count == 0 && now.Sub(o.started) > 15*time.Second:
			o.finish("error", "页面没有发起上传请求")
			return
		case o.count > 0 && now.Sub(o.lastAct) > 2*time.Minute:
			o.finish("error", "上传停滞（2 分钟没有新进度）")
			return
		case now.After(deadline):
			o.finish("error", "上传观测超时（30 分钟仍未收口）")
			return
		}
	}
}

// finish 收口 transfer 会话（shown=false 时只记日志不动进度条）。
func (o *uploadObserver) finish(stage, text string) {
	if o.app == nil || !o.shown {
		return
	}
	if stage == "done" {
		o.app.transferEnd(o.id, text)
		return
	}
	o.app.transferFail(o.id, text)
}

// uploadViaText 页面侧上报通道的人读说明。
func uploadViaText(via string) string {
	switch via {
	case "xhr":
		return "XMLHttpRequest"
	case "fetch":
		return "fetch（浏览器不暴露上传中途进度，只有开始/结束）"
	}
	return "页面脚本"
}
