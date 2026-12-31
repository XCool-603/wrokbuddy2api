package upstream

import (
	"hash/fnv"
	"os"
	"strings"

	"workbuddy2api/internal/auth"
)

func envProxyPool() []string {
	for _, key := range []string{"PROXY_POOL", "WB2A_PROXY_POOL"} {
		if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
			if list := auth.ParseProxyList(raw); len(list) > 0 {
				return list
			}
		}
	}
	return nil
}

// effectiveProxiesForAccount 返回某账号可用的代理列表（按优先级：账号专属列表 > 仅国际版生效的全局 PROXY_POOL）。
// 默认国内版 (CN) 账号保持直连，不自动走海外 PROXY_POOL，避免触发国内站点异地机房风控与签到失败；
// 如需强制全区走 PROXY_POOL，可显式设置环境变量 PROXY_POOL_ALL_REALMS=1。
func (c *Client) effectiveProxiesForAccount(a *auth.Auth) []string {
	if a == nil {
		return nil
	}
	uid := strings.TrimSpace(a.UID)
	if raw := a.ProxyURL(); raw != "" {
		list := auth.ParseProxyList(raw)
		out := make([]string, 0, len(list))
		for _, p := range list {
			out = append(out, auth.ExpandProxyTemplate(p, uid))
		}
		return out
	}
	allRealms := strings.EqualFold(os.Getenv("PROXY_POOL_ALL_REALMS"), "1") ||
		strings.EqualFold(os.Getenv("PROXY_POOL_ALL_REALMS"), "true")
	if !a.IsGlobal() && !allRealms {
		return nil
	}
	pool := c.ProxyPool
	if len(pool) == 0 {
		pool = envProxyPool()
	}
	if len(pool) == 0 {
		return nil
	}
	start := 0
	if uid != "" {
		h := fnv.New32a()
		_, _ = h.Write([]byte(uid))
		start = int(h.Sum32() % uint32(len(pool)))
	}
	out := make([]string, 0, len(pool))
	for i := 0; i < len(pool); i++ {
		p := pool[(start+i)%len(pool)]
		out = append(out, auth.ExpandProxyTemplate(p, uid))
	}
	return out
}

// activeProxyForAccount 返回账号当前选中的代理 URL（考虑失败自动轮转偏移）。
func (c *Client) activeProxyForAccount(a *auth.Auth) string {
	list := c.effectiveProxiesForAccount(a)
	if len(list) == 0 {
		return ""
	}
	if len(list) == 1 || a == nil || a.UID == "" {
		return list[0]
	}
	c.proxyMu.RLock()
	offset := c.proxyOffsets[a.UID]
	c.proxyMu.RUnlock()
	return list[offset%len(list)]
}

// RotateProxyForAccount 在代理连接失败或触发 IP 级 WAF 403 时，将该账号自动切换到下一个代理。
func (c *Client) RotateProxyForAccount(a *auth.Auth) (string, bool) {
	if a == nil || a.UID == "" {
		return "", false
	}
	list := c.effectiveProxiesForAccount(a)
	if len(list) <= 1 {
		return "", false
	}
	c.proxyMu.Lock()
	if c.proxyOffsets == nil {
		c.proxyOffsets = make(map[string]int)
	}
	c.proxyOffsets[a.UID] = (c.proxyOffsets[a.UID] + 1) % len(list)
	next := list[c.proxyOffsets[a.UID]]
	c.proxyMu.Unlock()
	return next, true
}
