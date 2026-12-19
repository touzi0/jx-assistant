//go:build darwin

package main

// 演示记录器 mac 实现的纯逻辑单测（键表/重采样/整帧化/滚轮合并聚合的
// 单元；采集层（tap/SCK/AVAudioEngine）走真机验证，不起单测）。只跑自己
// 改动相关的测试（go test -run TestRecDarwin .）。

import (
	"math"
	"testing"
)

// 48kHz → 16kHz = 整数比 3：箱式平均，输出样本数严格 = 输入/3（相位不漂）。
func TestRecResamplerIntegerRatio(t *testing.T) {
	var rs recResampler
	// 48000 个样本（1 秒 48k）：正弦 440Hz，幅度 0.5；按 900 样本一块喂
	//（模拟渲线程回调的分块，块边界不是 3 的倍数也必须对齐）
	const total = 48000
	var out []byte
	chunk := 910
	for off := 0; off < total; off += chunk {
		n := chunk
		if off+n > total {
			n = total - off
		}
		inter := make([]float32, n)
		for i := 0; i < n; i++ {
			inter[i] = float32(0.5 * math.Sin(2*math.Pi*440*float64(off+i)/48000))
		}
		out = append(out, rs.convert(inter, 1, 48000)...)
	}
	if got, want := len(out)/2, 16000; got != want {
		t.Fatalf("48k→16k 输出样本数 = %d，期望 %d（整数比相位漂移）", got, want)
	}
}

// 44.1kHz → 16kHz = 小数比 2.75625：线性插值 + 跨回调相位，总样本数 ±1 内。
func TestRecResamplerFractionalRatio(t *testing.T) {
	var rs recResampler
	var out []byte
	const total = 44100 // 1 秒
	chunk := 512
	for off := 0; off < total; off += chunk {
		n := chunk
		if off+n > total {
			n = total - off
		}
		inter := make([]float32, n)
		for i := 0; i < n; i++ {
			inter[i] = float32(0.5 * math.Sin(2*math.Pi*440*float64(off+i)/44100))
		}
		out = append(out, rs.convert(inter, 1, 44100)...)
	}
	// 输出样本数 = 输入时长 × 16000（±1：分数相位在末尾余一个样本正常）
	got, want := len(out)/2, 16000
	if absInt(got-want) > 1 {
		t.Fatalf("44.1k→16k 输出样本数 = %d，期望 %d±1", got, want)
	}
}

// 双声道降混：左右反相 → 单声道趋零（声道平均正确性）。
func TestRecResamplerDownmix(t *testing.T) {
	var rs recResampler
	// 48000 帧 × 2 声道，L=sin、R=-sin → 混出全零
	inter := make([]float32, 48000*2)
	for i := 0; i < 48000; i++ {
		v := float32(0.5 * math.Sin(2*math.Pi*440*float64(i)/48000))
		inter[i*2] = v
		inter[i*2+1] = -v
	}
	out := rs.convert(inter, 2, 48000)
	for i := 1; i < len(out); i += 2 {
		s := int16(out[i])<<8 | int16(out[i-1])
		if s < 0 {
			s = -s
		}
		if s > 60 { // 允许量化噪声
			t.Fatalf("双声道反相降混后第 %d 个样本非零（%d）——降混没做对", i/2, s)
		}
	}
}

// 采样率变化（设备切换）重置：不残留旧相位。
func TestRecResamplerRateSwitch(t *testing.T) {
	var rs recResampler
	a := rs.convert(make([]float32, 90), 1, 48000) // 90 样本 → 30 输出 = 60 字节
	if len(a) != 60 {
		t.Fatalf("先导 48k 输出 %d 字节，期望 60", len(a))
	}
	b := rs.convert([]float32{1, 1, 1, 1, 1, 1, 1, 1}, 1, 32000) // 切 32k：整数比 2 → 4 输出
	if len(b) != 8 {
		t.Fatalf("32k 输出 %d 字节，期望 8", len(b))
	}
}

// recF2S16 钳位与 LE 字节序。
func TestRecF2S16(t *testing.T) {
	cases := []struct {
		in   float64
		want int16
	}{{1.5, 32767}, {-1.5, -32767}, {0, 0}, {0.5, 16383}}
	for _, c := range cases {
		b := recF2S16(c.in)
		got := int16(b[1])<<8 | int16(b[0])
		if got != c.want {
			t.Fatalf("recF2S16(%v) = %d，期望 %d", c.in, got, c.want)
		}
	}
}

// 整帧化：任意碎块喂 onFrame，帧缓冲的拼接与 3200 字节（100ms）整帧边界。
func TestRecAudioFrameAssembly(t *testing.T) {
	s := &recAudioSession{vad: newRecVAD(), r: &demoRec{dir: t.TempDir()}}
	// 48k 单声道：每次 3 个样本 → 恰 1 输出样本（2 字节）；5 次共 10 字节，
	// 不足一帧全在缓冲（VAD 无段可定稿）
	for i := 0; i < 5; i++ {
		s.onFrame(make([]float32, 3), 1, 48000)
	}
	s.mu.Lock()
	n := len(s.frame)
	s.mu.Unlock()
	if n != 10 {
		t.Fatalf("碎块缓冲 = %d 字节，期望 10", n)
	}
}

// 键表一致性：字母/数字/标点键与键名表不重叠（同一 keycode 只有一种身份）。
func TestMacKeyTables(t *testing.T) {
	for kc := range macANSILetter {
		if _, ok := macKeyName[kc]; ok {
			t.Fatalf("keycode 0x%02X 同时在字母表与键名表", kc)
		}
	}
	for kc := range macANSIChar {
		if _, ok := macKeyName[kc]; ok {
			t.Fatalf("keycode 0x%02X 同时在字符表与键名表", kc)
		}
	}
	// 键名表条目（spot check）
	if macKeyName[0x24] != "Enter" || macKeyName[0x7E] != "Up" || macKeyName[0x30] != "Tab" {
		t.Fatal("键名表核心条目不对")
	}
}

// 组合键名大写化（与 Windows recComboUpper 同语义）。
func TestRecComboUpperDarwin(t *testing.T) {
	if recComboUpper("s") != "S" || recComboUpper("F5") != "F5" || recComboUpper("Tab") != "Tab" {
		t.Fatal("recComboUpper 行为不对")
	}
}

// 滚轮合并状态机（worker 内联逻辑抽出来验不了——用同等语义的模拟）：
// 同向 400ms 内合并、反向/超窗重开一条。这里验 wheelPend 的合并算术本身。
func TestRecWheelCoalesce(t *testing.T) {
	var pend *recEvent
	flush := func() *recEvent {
		e := pend
		pend = nil
		return e
	}
	feed := func(ev recEvent) *recEvent {
		if pend != nil && (pend.Delta > 0) == (ev.Delta > 0) && ev.T-pend.T < 400 {
			pend.Delta += ev.Delta
			return nil
		}
		out := flush()
		c := ev
		pend = &c
		return out
	}
	if out := feed(recEvent{T: 100, Delta: 2}); out != nil {
		t.Fatal("第一条不该立即出")
	}
	if out := feed(recEvent{T: 200, Delta: 3}); out != nil {
		t.Fatal("同向 200ms 内应合并")
	}
	if out := feed(recEvent{T: 500, Delta: -2}); out == nil || out.Delta != 5 || out.T != 100 {
		t.Fatalf("换向应先落盘上一条：got %+v", out)
	}
	// pend={500,-2}；950-500=450 ≥ 400 → 超窗先落盘 {500,-2}
	if out := feed(recEvent{T: 950, Delta: -1}); out == nil || out.Delta != -2 || out.T != 500 {
		t.Fatalf("同向 450ms 超窗应落盘上一条：got %+v", out)
	}
}
