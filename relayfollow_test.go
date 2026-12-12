package main

// 网关地址跟随与连接重建（2026-12-11 修复）的测试：
//   - 新装机（Host 空）经向导 provision / 公告 announce 拿到公司网关 → 采纳落位
//     且**立即重建中继连接**（syncRemoteAccess 被拉起，remoteCtlCancel 置位）；
//   - 已配过网关（手改/向导）→ 不覆盖、不重连（2026-10-29 用户口径：手改的保留）。
//
// 断言用 remoteCtlCancel 而非真连网关：syncRemoteAccess 只在 Enabled+Host+MyID+
// PairKey 齐备时才会置它，是「连接已被拉起」的行为级判据；真拨号在 goroutine 里
// 对假地址失败重试，测试结束随进程收口，不影响断言。

import (
	"path/filepath"
	"testing"
)

// relayFollowTestApp 造一台「新装机」：远程接入出厂默认开、身份已生成、网关空。
func relayFollowTestApp(t *testing.T) *App {
	t.Helper()
	dir := t.TempDir()
	a := &App{Cfg: &Config{
		DataDir: dir,
		RemoteAccess: RemoteAccessCfg{
			Enabled: true, MyID: "jx-test01", PairKey: "pair-secret-01", Port: 2227,
		},
	}}
	a.CfgPath = filepath.Join(dir, "config.json")
	return a
}

// stopRelay 收掉测试里被拉起的中继 goroutine（置位判据读完就收，别让拨号重试
// 的日志跟着整个测试包跑）。
func stopRelay(a *App) {
	a.remoteCtlMu.Lock()
	if a.remoteCtlCancel != nil {
		a.remoteCtlCancel()
	}
	a.remoteCtlMu.Unlock()
}

// 向导配置包带网关：采纳并立即重建连接。
func TestProvisionRelayFollowsAndReconnects(t *testing.T) {
	a := relayFollowTestApp(t)
	payload := provisionPayload{Company: "测试公司", RelayHost: "gw.example.com", RelayPort: 2227}

	a.applyProvisionPayload(&payload)

	if a.Cfg.RemoteAccess.Host != "gw.example.com" || a.Cfg.RemoteAccess.Port != 2227 {
		t.Fatalf("网关应被服务端下发落位: %+v", a.Cfg.RemoteAccess)
	}
	a.remoteCtlMu.Lock()
	cancel := a.remoteCtlCancel
	a.remoteCtlMu.Unlock()
	if cancel == nil {
		t.Fatal("网关落位后应立即拉起中继连接（remoteCtlCancel 置位）——新装机连上公司即连网关，不等手动开关")
	}
	cancel()
}

// 配置包不带网关（老服务端/未配置）：不触发连接（与落位前状态一致）。
func TestProvisionNoRelayNoReconnect(t *testing.T) {
	a := relayFollowTestApp(t)
	a.applyProvisionPayload(&provisionPayload{Company: "测试公司"})

	if a.Cfg.RemoteAccess.Host != "" {
		t.Fatalf("未下发网关不应写入: %+v", a.Cfg.RemoteAccess)
	}
	if a.remoteCtlCancel != nil {
		t.Fatal("网关没落位就不该拉起连接")
		stopRelay(a)
	}
}

// 公告带网关（新装机没走向导、由公司同步器拿到公司地址的路径）：同口径。
func TestAnnounceRelayFollowsAndReconnects(t *testing.T) {
	a := relayFollowTestApp(t)
	ann := &announcePayload{Jxai: 1, Company: "测试公司", RelayHost: "gw.example.com", RelayPort: 2227, Rev: "rev-1"}

	applyAnnounce(a, ann, "https://server.example.com", false)

	if a.Cfg.RemoteAccess.Host != "gw.example.com" || a.Cfg.RemoteAccess.Port != 2227 {
		t.Fatalf("网关应被公告落位: %+v", a.Cfg.RemoteAccess)
	}
	if a.Cfg.WizardRev != "rev-1" {
		t.Fatalf("公告 rev 应落盘: %q", a.Cfg.WizardRev)
	}
	a.remoteCtlMu.Lock()
	cancel := a.remoteCtlCancel
	a.remoteCtlMu.Unlock()
	if cancel == nil {
		t.Fatal("公告落位网关后应立即拉起中继连接")
	}
	cancel()
}

// 已配过网关（手改/向导配的）：公告不覆盖、不重连——连接归用户配置管。
func TestAnnounceKeepsConfiguredRelay(t *testing.T) {
	a := relayFollowTestApp(t)
	a.Cfg.RemoteAccess.Host = "my.gw.example.com"
	a.Cfg.RemoteAccess.Port = 9999

	ann := &announcePayload{Jxai: 1, Company: "测试公司", RelayHost: "gw.example.com", RelayPort: 2227, Rev: "rev-1"}
	applyAnnounce(a, ann, "https://server.example.com", false)

	if a.Cfg.RemoteAccess.Host != "my.gw.example.com" || a.Cfg.RemoteAccess.Port != 9999 {
		t.Fatalf("手配网关不应被公告覆盖: %+v", a.Cfg.RemoteAccess)
	}
	if a.remoteCtlCancel != nil {
		t.Fatal("网关没变就不该重建连接")
		stopRelay(a)
	}
}
