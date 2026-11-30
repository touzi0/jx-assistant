package main

// 证书策略（tlspolicy.go，2026-11-30 用户口径：判据从"目标主机类型"改成"环节"）：
//   发现环节（局域网广播带回的地址）→ 公网 IP 严格校验：自签必被拒（唯一要守的）
//   其他所有环节（远程网关/WSS、外网模型渠道、公告/市场/更新…）→ 一律放宽：
//       任意 IP + 自签/无证书都能连
//   域名、内网/回环 IP → 两个环节都放宽
// 端到端：同一个"公网 IP + 自签证书"的服务端，地址是广播刚给的（markDiscovered）
// 就必连不上（http 与 wss 两个链路都拒），不是广播给的（其他环节）就照常连上。

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func sceneName(s tlsScene) string {
	if s == tlsSceneDiscovery {
		return "发现环节"
	}
	return "其他环节"
}

func TestRelaxedTLSFor(t *testing.T) {
	cases := []struct {
		host  string
		scene tlsScene
		want  bool
		why   string
	}{
		// 其他环节（除发现环节外的所有链路）：一律放宽——含公网 IP（2026-11-30
		// 用户口径：出差在外用公网 IP 连公司服务器、远程网关、外网模型渠道都靠它）
		{"8.8.8.8", tlsSceneGeneral, true, "公网 IPv4：其他环节放宽（本次改动）"},
		{"114.114.114.114", tlsSceneGeneral, true, "公网 IPv4（国内 DNS）"},
		{"2001:4860:4860::8888", tlsSceneGeneral, true, "公网 IPv6"},
		{"jxaizz.com", tlsSceneGeneral, true, "公司公网域名"},
		{"jxkj.mycloudnas.com", tlsSceneGeneral, true, "老域名"},
		{"api.deepseek.com", tlsSceneGeneral, true, "第三方 API"},
		{"nas", tlsSceneGeneral, true, "单标签内网名"},
		{"192.168.0.210", tlsSceneGeneral, true, "内网"},
		{"127.0.0.1", tlsSceneGeneral, true, "回环"},
		{"", tlsSceneGeneral, true, "空主机名：连目标都算不上"},

		// 发现环节：域名 / 内网 / 回环 / 链路本地 IP 照旧放宽
		{"jxaizz.com", tlsSceneDiscovery, true, "公司公网域名"},
		{"api.deepseek.com", tlsSceneDiscovery, true, "第三方 API（按用户口径也放宽）"},
		{"nas", tlsSceneDiscovery, true, "单标签内网名"},
		{"jxai-server.local", tlsSceneDiscovery, true, "mDNS 名"},
		{"192.168.0.210", tlsSceneDiscovery, true, "内网（2026-10-26 报错的地址）"},
		{"10.1.2.3", tlsSceneDiscovery, true, "10/8"},
		{"172.20.1.1", tlsSceneDiscovery, true, "172.16/12"},
		{"127.0.0.1", tlsSceneDiscovery, true, "回环"},
		{"169.254.10.10", tlsSceneDiscovery, true, "链路本地"},
		{"::1", tlsSceneDiscovery, true, "IPv6 回环"},
		{"fe80::1", tlsSceneDiscovery, true, "IPv6 链路本地"},
		{"fd00::1", tlsSceneDiscovery, true, "IPv6 唯一本地"},
		{"[192.168.0.210]", tlsSceneDiscovery, true, "带方括号的 IPv6/IPv4 写法"},

		// 发现环节：公网 IP 严格（唯一要守的场景）
		{"8.8.8.8", tlsSceneDiscovery, false, "公网 IPv4"},
		{"1.1.1.1", tlsSceneDiscovery, false, "公网 IPv4"},
		{"114.114.114.114", tlsSceneDiscovery, false, "公网 IPv4（国内 DNS）"},
		{"2001:4860:4860::8888", tlsSceneDiscovery, false, "公网 IPv6"},
		{"", tlsSceneDiscovery, false, "空主机名"},
	}
	for _, c := range cases {
		if got := relaxedTLSFor(c.host, c.scene); got != c.want {
			t.Errorf("relaxedTLSFor(%q, %s) = %v，期望 %v（%s）",
				c.host, sceneName(c.scene), got, c.want, c.why)
		}
	}
}

// 地址来源登记（判"环节"的唯一依据）：广播给的地址登记一段时间后失效，
// 过期即回到普通口径（地址进了配置就不再是"广播刚给的"）。
func TestDiscoveryMarksExpire(t *testing.T) {
	resetDiscoveryMarks(t)

	markDiscovered("https://8.8.8.8:2227/")
	markDiscovered("1.1.1.1:2228") // 不带协议、带端口的裸地址也要认
	if sceneForHost("8.8.8.8") != tlsSceneDiscovery || sceneForHost("1.1.1.1") != tlsSceneDiscovery {
		t.Fatal("广播带回的地址没被登记为发现环节")
	}
	if sceneForHost("114.114.114.114") != tlsSceneGeneral {
		t.Fatal("没登记过的地址不该走发现口径")
	}
	expireDiscoveryMarks()
	if sceneForHost("8.8.8.8") != tlsSceneGeneral {
		t.Fatal("登记过期后应回到普通口径")
	}
	if !relaxedTLSFor("8.8.8.8", sceneForHost("8.8.8.8")) {
		t.Fatal("过期后的公网 IP 应放宽（其他环节口径）")
	}
}

// 端到端：公网 IP + 自签证书，两个口径的实测差别。
// 本机没有公网地址，用 isPublicIP 替换点把回环当成公网 IP，其余走真实拨号与握手。
func TestTLSPolicyFollowsAddressOrigin(t *testing.T) {
	oldPub := isPublicIP
	isPublicIP = func(ip net.IP) bool { return ip.IsLoopback() } // 把回环当公网
	t.Cleanup(func() { isPublicIP = oldPub })
	resetDiscoveryMarks(t)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()
	host := serverHost(srv.URL) // 127.0.0.1
	if !isPublicIP(net.ParseIP(host)) {
		t.Fatal("测试前提不成立：回环应被当成公网 IP")
	}

	// ① 发现环节（地址是广播刚给的）：公网 IP + 自签证书 → 必须拒绝
	markDiscovered(srv.URL)
	if sceneForHost(host) != tlsSceneDiscovery {
		t.Fatal("广播给的地址没走发现口径")
	}
	_, err := newCompanyHTTPClient(5 * time.Second).Get(srv.URL)
	if err == nil {
		t.Fatal("发现环节连上了公网 IP 的自签证书——严格口径没生效")
	}
	if !certErr(err) {
		t.Fatalf("发现环节失败原因不是证书问题：%v", err)
	}
	if _, err := dialTLSWithConfig(companyTLSConfig(host), srv.Listener.Addr().String()); err == nil {
		t.Fatal("发现环节的 WSS 拨号也信任了公网 IP 的自签证书——两端口径不一致")
	}

	// ② 其他环节（同一份自签证书，地址不是广播给的）→ 照常连上
	expireDiscoveryMarks()
	if sceneForHost(host) != tlsSceneGeneral {
		t.Fatal("登记过期后应回到普通口径")
	}
	getOK(t, newCompanyHTTPClient(5*time.Second), srv.URL, "公司服务端 client")
	getOK(t, streamHTTP, srv.URL, "模型渠道 client（llm.go streamHTTP）")
	conn, err := dialTLSWithConfig(companyTLSConfig(host), srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("远程网关（WSS 拨号用的 companyTLSConfig）应能带自签证书连上：%v", err)
	}
	conn.Close()
}

// getOK 请求并校验响应体，失败即报错（label 说明这是哪条链路）。
func getOK(t *testing.T, c *http.Client, url, label string) {
	t.Helper()
	resp, err := c.Get(url)
	if err != nil {
		t.Fatalf("%s 应能连上，实际失败：%v", label, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "ok" {
		t.Fatalf("%s 响应异常：%d %q", label, resp.StatusCode, body)
	}
}

// dialTLSWithConfig 按给定 tls.Config 真拨一次 TLS（WSS 拨号那头就是这么用的）。
func dialTLSWithConfig(cfg *tls.Config, addr string) (net.Conn, error) {
	d := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 5 * time.Second}, Config: cfg}
	return d.DialContext(context.Background(), "tcp", addr)
}

// certErr 失败原因是不是证书校验失败（而不是连不上之类）。
func certErr(err error) bool {
	return strings.Contains(err.Error(), "x509") || strings.Contains(err.Error(), "certificate")
}

// resetDiscoveryMarks 清空地址来源登记（各用例之间互不串味）。
func resetDiscoveryMarks(t *testing.T) {
	t.Helper()
	clear := func() {
		discoveryMarks.mu.Lock()
		discoveryMarks.until = map[string]time.Time{}
		discoveryMarks.mu.Unlock()
	}
	clear()
	t.Cleanup(clear)
}

// expireDiscoveryMarks 把现有登记全部改成"已过期"（等价于 TTL 到点）。
func expireDiscoveryMarks() {
	discoveryMarks.mu.Lock()
	for h := range discoveryMarks.until {
		discoveryMarks.until[h] = time.Now().Add(-time.Second)
	}
	discoveryMarks.mu.Unlock()
}

// 自签证书的服务端：companyTransport（内网/回环地址 → 两个环节都放宽）应能连上，
// 默认 client 必须失败——证明放宽确实生效、且不是"全局无视证书"。
func TestCompanyTransportAcceptsSelfSigned(t *testing.T) {
	resetDiscoveryMarks(t)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	// ① 默认 Transport：自签证书必须被拒
	if _, err := (&http.Client{Timeout: 5 * time.Second}).Get(srv.URL); err == nil {
		t.Fatal("默认 client 竟然信任了自签证书——说明环境被全局改过，测试无意义")
	} else if !certErr(err) {
		t.Fatalf("默认 client 失败原因不是证书问题：%v", err)
	}

	// ② companyTransport（127.0.0.1 = 回环 → 放宽）
	getOK(t, newCompanyHTTPClient(5*time.Second), srv.URL, "内网/回环地址 client")
}

// companyTLSConfig 是 WSS 拨号用的：判定口径必须与 http 侧完全一致，
// 否则会出现"向导能进、中继连不上"这类割裂。
func TestCompanyTLSConfigMatchesPolicy(t *testing.T) {
	resetDiscoveryMarks(t)

	for _, host := range []string{"192.168.0.210", "jxaizz.com", "8.8.8.8"} {
		cfg := companyTLSConfig(host)
		if want := relaxedTLSFor(host, sceneForHost(host)); cfg.InsecureSkipVerify != want {
			t.Fatalf("%s：TLSConfig.InsecureSkipVerify=%v 与 relaxedTLSFor=%v 不一致",
				host, cfg.InsecureSkipVerify, want)
		}
		if cfg.ServerName != host {
			t.Fatalf("%s：ServerName 应为 %s，实际 %s", host, host, cfg.ServerName)
		}
	}
	// 广播给的公网 IP：wss 侧同样严格（发现环节的口径两个链路一致）
	markDiscovered("https://8.8.8.8:2227")
	if companyTLSConfig("8.8.8.8").InsecureSkipVerify {
		t.Fatal("广播给的公网 IP 在 WSS 侧也应严格校验证书")
	}
}
