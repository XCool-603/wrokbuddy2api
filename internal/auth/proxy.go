package auth

import (
	"fmt"
	"net/url"
	"strings"
)

// ProxyURL 并发安全地读取账号级独立出站代理 URL（支持逗号/换行分隔多代理或 {uid} 模板）。
func (a *Auth) ProxyURL() string {
	if a == nil {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return strings.TrimSpace(a.Proxy)
}

// SetProxy 并发安全地设置账号级独立出站代理 URL（空字符串表示清空并回落代理池/全局）。
func (a *Auth) SetProxy(raw string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.Proxy = strings.TrimSpace(raw)
	a.mu.Unlock()
}

// ParseProxyList 解析逗号/分号/换行分隔的代理地址列表。
func ParseProxyList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r'
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		s := strings.TrimSpace(f)
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// ExpandProxyTemplate 替换代理 URL 中的 {uid} 占位符（便于隧道代理自动隔离每个账号的出口 IP）。
func ExpandProxyTemplate(proxyURL, uid string) string {
	if !strings.Contains(proxyURL, "{uid}") {
		return proxyURL
	}
	safe := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, strings.TrimSpace(uid))
	if safe == "" {
		safe = "default"
	}
	return strings.ReplaceAll(proxyURL, "{uid}", safe)
}

// ValidateProxyURL 校验单个或多个代理 URL（支持 {uid} 占位符与 http/https/socks5/socks5h）。
func ValidateProxyURL(raw string) (string, error) {
	list := ParseProxyList(raw)
	if len(list) == 0 {
		return "", nil
	}
	for _, p := range list {
		sample := ExpandProxyTemplate(p, "uid_check")
		u, err := url.Parse(sample)
		if err != nil || u.Host == "" {
			return "", fmt.Errorf("无效代理地址: %q", p)
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https", "socks5", "socks5h":
		default:
			return "", fmt.Errorf("不支持的代理协议 %q（仅支持 http / https / socks5 / socks5h）", u.Scheme)
		}
	}
	return strings.Join(list, ","), nil
}

// MaskProxy 脱敏单个或多个代理 URL 中的账号密码，便于控制台安全展示。
func MaskProxy(raw string) string {
	list := ParseProxyList(raw)
	if len(list) == 0 {
		return ""
	}
	masked := make([]string, 0, len(list))
	for _, p := range list {
		sample := strings.ReplaceAll(p, "{uid}", "__UID__")
		u, err := url.Parse(sample)
		if err != nil {
			masked = append(masked, "***")
			continue
		}
		if u.User != nil {
			u.User = url.User("***")
		}
		masked = append(masked, strings.ReplaceAll(u.String(), "__UID__", "{uid}"))
	}
	return strings.Join(masked, ",")
}
