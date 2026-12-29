package upstream

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"workbuddy2api/internal/auth"
)

func TestPerAccountProxyRouting(t *testing.T) {
	var hitsA, hitsB int32
	proxyA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hitsA, 1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"data":{"ok":"from-proxy-a"}}`)
	}))
	defer proxyA.Close()

	proxyB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hitsB, 1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"data":{"ok":"from-proxy-b"}}`)
	}))
	defer proxyB.Close()

	c := New()
	acctA := &auth.Auth{UID: "global-a", Proxy: proxyA.URL}
	acctB := &auth.Auth{UID: "global-b", Proxy: proxyB.URL}

	reqA, _ := http.NewRequest(http.MethodGet, "http://upstream.example.invalid/ping", nil)
	if _, err := c.doJSONForAccount(acctA, reqA); err != nil {
		t.Fatalf("acctA proxy request failed: %v", err)
	}
	reqB, _ := http.NewRequest(http.MethodGet, "http://upstream.example.invalid/ping", nil)
	if _, err := c.doJSONForAccount(acctB, reqB); err != nil {
		t.Fatalf("acctB proxy request failed: %v", err)
	}

	if hitsA != 1 || hitsB != 1 {
		t.Fatalf("expected hitsA=1 hitsB=1, got hitsA=%d hitsB=%d", hitsA, hitsB)
	}
	if got := auth.MaskProxy("http://user:secret@1.2.3.4:8080"); got != "http://%2A%2A%2A@1.2.3.4:8080" && got != "http://***@1.2.3.4:8080" {
		t.Fatalf("unexpected masked proxy: %q", got)
	}
}

func TestProxyPoolAutoAllocationAndRotation(t *testing.T) {
	c := New()
	c.ProxyPool = []string{"http://p1.local:8080", "http://p2.local:8080", "http://p3.local:8080"}

	a := &auth.Auth{UID: "global-auto-1"}
	a.SetRealm("global")
	first := c.activeProxyForAccount(a)
	if first == "" {
		t.Fatalf("expected auto-assigned proxy from ProxyPool, got empty")
	}
	// CN 账号未手动绑代理时默认直连，不自动走海外 PROXY_POOL
	cnAcct := &auth.Auth{UID: "cn-direct-1"}
	cnAcct.SetRealm("cn")
	if gotCN := c.activeProxyForAccount(cnAcct); gotCN != "" {
		t.Fatalf("expected CN account to bypass PROXY_POOL by default, got %q", gotCN)
	}
	// 稳定性：重复查询同一账号返回同一个代理
	if again := c.activeProxyForAccount(a); again != first {
		t.Fatalf("expected stable assignment %q, got %q", first, again)
	}
	// 轮转：失败切换后必须切到不同代理
	next, ok := c.RotateProxyForAccount(a)
	if !ok || next == first {
		t.Fatalf("expected rotation to different proxy, ok=%v first=%q next=%q", ok, first, next)
	}
	// 模板展开：{uid} 自动替换
	tmpl := &auth.Auth{UID: "global:alice@gmail.com", Proxy: "http://user-{uid}:pass@tunnel.local:9000"}
	gotTmpl := c.activeProxyForAccount(tmpl)
	if gotTmpl != "http://user-global_alice_gmail_com:pass@tunnel.local:9000" {
		t.Fatalf("unexpected expanded template proxy: %q", gotTmpl)
	}
}
