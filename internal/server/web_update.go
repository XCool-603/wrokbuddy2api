package server

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"workbuddy2api/internal/sysproc"
	"workbuddy2api/internal/usermgr"
)

const (
	defaultUpdateRepo    = "XCool-603/wrokbuddy2api"
	githubReleaseAPIURL  = "https://api.github.com/repos/" + defaultUpdateRepo + "/releases/latest"
	githubReleaseAtomURL = "https://github.com/" + defaultUpdateRepo + "/releases.atom"
	githubRepoBaseURL    = "https://github.com/" + defaultUpdateRepo
)

func isDockerEnvironment() bool {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return true
	}
	if raw, err := os.ReadFile("/proc/1/cgroup"); err == nil {
		if strings.Contains(string(raw), "docker") || strings.Contains(string(raw), "containerd") {
			return true
		}
	}
	return false
}

type releaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Size               int64  `json:"size"`
}

type githubReleaseResp struct {
	TagName     string         `json:"tag_name"`
	Name        string         `json:"name"`
	Body        string         `json:"body"`
	PublishedAt string         `json:"published_at"`
	HTMLURL     string         `json:"html_url"`
	Assets      []releaseAsset `json:"assets"`
}

// findMatchingAsset 跨平台精准匹配最新发行版二进制产物（支持 Windows x64/arm64、Linux amd64/arm64、macOS darwin amd64/arm64）
func findMatchingAsset(assets []releaseAsset, goos, goarch string) (string, int64) {
	var fallbackURL string
	var fallbackSize int64

	for _, a := range assets {
		name := strings.ToLower(a.Name)
		switch goos {
		case "windows":
			if goarch == "arm64" {
				if strings.Contains(name, "windows-arm64") || strings.Contains(name, "win-arm64") {
					return a.BrowserDownloadURL, a.Size
				}
			} else {
				if name == "workbuddy2api.exe" {
					return a.BrowserDownloadURL, a.Size
				}
			}
			if strings.HasSuffix(name, ".exe") && fallbackURL == "" {
				fallbackURL = a.BrowserDownloadURL
				fallbackSize = a.Size
			}
		case "linux":
			if goarch == "arm64" && strings.Contains(name, "linux-arm64") {
				return a.BrowserDownloadURL, a.Size
			} else if (goarch == "amd64" || goarch == "386") && strings.Contains(name, "linux-amd64") {
				return a.BrowserDownloadURL, a.Size
			}
		case "darwin":
			if goarch == "arm64" && strings.Contains(name, "darwin-arm64") {
				return a.BrowserDownloadURL, a.Size
			} else if (goarch == "amd64" || goarch == "386") && strings.Contains(name, "darwin-amd64") {
				return a.BrowserDownloadURL, a.Size
			}
		}
	}
	return fallbackURL, fallbackSize
}

func getUpdateMirrors() []string {
	mirrors := []string{
		"", // 优先官方直连
		"https://gh-proxy.com/",
		"https://ghfast.top/",
		"https://ghproxy.net/",
		"https://edgeone.gh-proxy.com/",
	}

	var customPrefix string
	if custom := strings.TrimSpace(os.Getenv("GH_PROXY")); custom != "" {
		customPrefix = custom
	} else if custom := strings.TrimSpace(os.Getenv("UPDATE_MIRROR")); custom != "" {
		customPrefix = custom
	}
	if customPrefix != "" {
		if !strings.HasSuffix(customPrefix, "/") {
			customPrefix += "/"
		}
		out := []string{customPrefix}
		for _, m := range mirrors {
			if m != customPrefix {
				out = append(out, m)
			}
		}
		return out
	}
	return mirrors
}

func newUpdateHTTPClient(totalTimeout time.Duration) *http.Client {
	dialer := &net.Dialer{
		Timeout:   5 * time.Second, // 快速探测，防止国内直连卡死
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          10,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   totalTimeout,
	}
}

func parseSemverParts(ver string) ([3]int, string, bool) {
	raw := strings.TrimSpace(ver)
	raw = strings.TrimPrefix(strings.TrimPrefix(raw, "v"), "V")
	if raw == "" {
		return [3]int{}, "", false
	}
	if idx := strings.IndexByte(raw, '+'); idx >= 0 {
		raw = raw[:idx]
	}
	pre := ""
	if idx := strings.IndexByte(raw, '-'); idx >= 0 {
		pre = raw[idx+1:]
		raw = raw[:idx]
	}
	segments := strings.Split(raw, ".")
	if len(segments) == 0 || len(segments) > 4 {
		return [3]int{}, "", false
	}
	var nums [3]int
	for i := 0; i < 3 && i < len(segments); i++ {
		n, err := strconv.Atoi(strings.TrimSpace(segments[i]))
		if err != nil || n < 0 {
			return [3]int{}, "", false
		}
		nums[i] = n
	}
	return nums, pre, true
}

// compareSemverTags 比较两个语义化版本号，a > b 返回 1，a < b 返回 -1，相等返回 0。
func compareSemverTags(a, b string) int {
	pa, preA, okA := parseSemverParts(a)
	pb, preB, okB := parseSemverParts(b)
	if !okA || !okB {
		na := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(a), "v"), "V")
		nb := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(b), "v"), "V")
		if na == nb {
			return 0
		}
		if na > nb {
			return 1
		}
		return -1
	}
	for i := 0; i < 3; i++ {
		if pa[i] > pb[i] {
			return 1
		}
		if pa[i] < pb[i] {
			return -1
		}
	}
	if preA == preB {
		return 0
	}
	if preA == "" {
		return 1
	}
	if preB == "" {
		return -1
	}
	if preA > preB {
		return 1
	}
	return -1
}

type atomFeed struct {
	Entries []atomEntry `xml:"entry"`
}

type atomEntry struct {
	ID      string     `xml:"id"`
	Title   string     `xml:"title"`
	Updated string     `xml:"updated"`
	Links   []atomLink `xml:"link"`
}

type atomLink struct {
	Rel  string `xml:"rel,attr"`
	Href string `xml:"href,attr"`
}

func extractTagFromAtomEntry(e atomEntry) string {
	for _, l := range e.Links {
		if idx := strings.Index(l.Href, "/releases/tag/"); idx >= 0 {
			tag := strings.TrimSpace(l.Href[idx+len("/releases/tag/"):])
			tag = strings.TrimSuffix(tag, "/")
			if tag != "" {
				return tag
			}
		}
	}
	title := strings.TrimSpace(e.Title)
	if _, _, ok := parseSemverParts(title); ok {
		if !strings.HasPrefix(strings.ToLower(title), "v") {
			return "v" + title
		}
		return title
	}
	return ""
}

func synthesizeReleaseAssets(repoBaseURL, tag string) []releaseAsset {
	base := strings.TrimRight(repoBaseURL, "/") + "/releases/download/" + tag + "/"
	names := []string{
		"workbuddy2api.exe",
		"workbuddy2api-windows-arm64.exe",
		"workbuddy2api-linux-amd64",
		"workbuddy2api-linux-arm64",
		"workbuddy2api-darwin-amd64",
		"workbuddy2api-darwin-arm64",
	}
	assets := make([]releaseAsset, 0, len(names))
	for _, name := range names {
		assets = append(assets, releaseAsset{
			Name:               name,
			BrowserDownloadURL: base + name,
		})
	}
	return assets
}

func parseLatestReleaseFromAtom(xmlData []byte, repoBaseURL string) (*githubReleaseResp, error) {
	var feed atomFeed
	if err := xml.Unmarshal(xmlData, &feed); err != nil {
		return nil, err
	}
	var bestTag string
	var bestEntry atomEntry
	for _, e := range feed.Entries {
		tag := extractTagFromAtomEntry(e)
		if tag == "" {
			continue
		}
		if bestTag == "" || compareSemverTags(tag, bestTag) > 0 {
			bestTag = tag
			bestEntry = e
		}
	}
	if bestTag == "" {
		return nil, fmt.Errorf("Atom feed 中未包含有效 Release 标签")
	}
	htmlURL := strings.TrimRight(repoBaseURL, "/") + "/releases/tag/" + bestTag
	for _, l := range bestEntry.Links {
		if l.Rel == "alternate" && strings.TrimSpace(l.Href) != "" {
			htmlURL = strings.TrimSpace(l.Href)
			break
		}
	}
	return &githubReleaseResp{
		TagName:     bestTag,
		Name:        strings.TrimSpace(bestEntry.Title),
		Body:        "已通过 Release 订阅镜像源检测到最新版本，支持一键自动下载升级。",
		PublishedAt: strings.TrimSpace(bestEntry.Updated),
		HTMLURL:     htmlURL,
		Assets:      synthesizeReleaseAssets(repoBaseURL, bestTag),
	}, nil
}

func doFetchReleaseAPI(client *http.Client, targetURL string) (*githubReleaseResp, error) {
	req, err := http.NewRequest("GET", targetURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "workbuddy2api-updater")
	req.Header.Set("Accept", "application/vnd.github.v3+json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	var rel githubReleaseResp
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return nil, err
	}
	if strings.TrimSpace(rel.TagName) == "" {
		return nil, fmt.Errorf("响应缺少 tag_name")
	}
	return &rel, nil
}

func doFetchReleaseAtom(client *http.Client, targetURL, repoBaseURL string) (*githubReleaseResp, error) {
	req, err := http.NewRequest("GET", targetURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "workbuddy2api-updater")
	req.Header.Set("Accept", "application/atom+xml, application/xml, text/xml")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	return parseLatestReleaseFromAtom(body, repoBaseURL)
}

func fetchLatestReleaseWithOptions(client *http.Client, apiURL, atomURL, repoBaseURL string, mirrors []string) (*githubReleaseResp, error) {
	var errs []string
	directNetFailed := false

	// 第一阶段：优先探测 GitHub Releases JSON API（可拿到完整 Release Notes 与资产大小）
	for _, prefix := range mirrors {
		if strings.Contains(prefix, "ghfast.top") || strings.Contains(prefix, "ghproxy.net") || strings.Contains(prefix, "edgeone.gh-proxy.com") {
			continue
		}
		targetURL := apiURL
		sourceDesc := "GitHub API 直连"
		if prefix != "" {
			targetURL = prefix + apiURL
			sourceDesc = "API 镜像 (" + prefix + ")"
		}
		rel, err := doFetchReleaseAPI(client, targetURL)
		if err == nil {
			return rel, nil
		}
		if prefix == "" {
			directNetFailed = true
		}
		errs = append(errs, fmt.Sprintf("%s: %v", sourceDesc, err))
	}

	// 第二阶段：回退到 releases.atom 订阅源（国内 gh-proxy 等镜像稳定返回 200）
	for _, prefix := range mirrors {
		if prefix == "" && directNetFailed {
			continue
		}
		targetURL := atomURL
		sourceDesc := "Releases Atom 直连"
		if prefix != "" {
			targetURL = prefix + atomURL
			sourceDesc = "Atom 镜像 (" + prefix + ")"
		}
		rel, err := doFetchReleaseAtom(client, targetURL, repoBaseURL)
		if err == nil {
			return rel, nil
		}
		errs = append(errs, fmt.Sprintf("%s: %v", sourceDesc, err))
	}

	return nil, fmt.Errorf("所有版本探测源均失败: %s", strings.Join(errs, "; "))
}

func fetchLatestRelease() (*githubReleaseResp, error) {
	client := newUpdateHTTPClient(8 * time.Second)
	return fetchLatestReleaseWithOptions(client, githubReleaseAPIURL, githubReleaseAtomURL, githubRepoBaseURL, getUpdateMirrors())
}

func (h *Handler) handleSystemUpdateCheck(w http.ResponseWriter, r *http.Request) {
	rel, err := fetchLatestRelease()
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"success":         false,
			"current_version": CurrentVersion,
			"error":           "检查最新版本失败: " + err.Error(),
		})
		return
	}

	latestTag := strings.TrimSpace(rel.TagName)
	hasUpdate := latestTag != "" && compareSemverTags(latestTag, CurrentVersion) > 0

	downloadURL, assetSize := findMatchingAsset(rel.Assets, runtime.GOOS, runtime.GOARCH)

	writeJSON(w, http.StatusOK, map[string]any{
		"success":         true,
		"current_version": CurrentVersion,
		"latest_version":  latestTag,
		"has_update":      hasUpdate,
		"release_title":   rel.Name,
		"release_notes":   rel.Body,
		"release_url":     rel.HTMLURL,
		"download_url":    downloadURL,
		"asset_size":      assetSize,
		"is_docker":       isDockerEnvironment(),
	})
}

var updateLock sync.Mutex

// downloadAssetWithFallback 下载更新包，采用 5 秒快速探测 + 国内多镜像自动回退机制。
// 优先直连官方源，若遇国内 GFW 网络屏蔽 (i/o timeout / connection refused) 则自动无缝切换至国内高速加速镜像。
func downloadAssetWithFallback(rawURL string) (*http.Response, string, error) {
	mirrors := getUpdateMirrors()
	client := newUpdateHTTPClient(10 * time.Minute)

	var errs []string
	for _, prefix := range mirrors {
		targetURL := rawURL
		sourceDesc := "GitHub 官方直连"
		if prefix != "" {
			targetURL = prefix + rawURL
			sourceDesc = "加速镜像 (" + prefix + ")"
		}

		req, err := http.NewRequest("GET", targetURL, nil)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", sourceDesc, err))
			continue
		}
		req.Header.Set("User-Agent", "workbuddy2api-updater")

		log.Printf("[Updater] 正在尝试从 %s 下载更新包...", sourceDesc)
		resp, err := client.Do(req)
		if err != nil {
			log.Printf("[Updater] %s 下载失败: %v，自动切换备用加速源...", sourceDesc, err)
			errs = append(errs, fmt.Sprintf("%s: %v", sourceDesc, err))
			continue
		}

		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			log.Printf("[Updater] %s 响应异常 (HTTP %d)，自动切换备用加速源...", sourceDesc, resp.StatusCode)
			errs = append(errs, fmt.Sprintf("%s: HTTP %d", sourceDesc, resp.StatusCode))
			continue
		}

		log.Printf("[Updater] 成功连接更新源并开始下载: %s", targetURL)
		return resp, targetURL, nil
	}

	return nil, "", fmt.Errorf("所有下载源均失败: %s", strings.Join(errs, "; "))
}

func (h *Handler) handleSystemUpdateDo(w http.ResponseWriter, r *http.Request) {
	user := h.getWebSessionUser(r)
	if user == nil || user.Role != usermgr.RoleAdmin {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "权限不足，仅管理员可执行系统升级"})
		return
	}

	if !updateLock.TryLock() {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "已有升级任务正在进行中，请勿重复操作",
		})
		return
	}
	defer updateLock.Unlock()

	rel, err := fetchLatestRelease()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error": "获取最新版本信息失败: " + err.Error(),
		})
		return
	}

	targetAssetURL, _ := findMatchingAsset(rel.Assets, runtime.GOOS, runtime.GOARCH)
	if targetAssetURL == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"error": fmt.Sprintf("最新 Release 中未找到适用于当前系统平台 (%s/%s) 的安装包", runtime.GOOS, runtime.GOARCH),
		})
		return
	}

	currentExe, err := os.Executable()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error": "定位当前程序路径失败: " + err.Error(),
		})
		return
	}

	// 1. 下载新版本到临时文件 .new (带多镜像自动回退)
	newExePath := currentExe + ".new"
	resp, actualURL, err := downloadAssetWithFallback(targetAssetURL)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error": "下载更新包失败: " + err.Error(),
		})
		return
	}
	defer resp.Body.Close()
	log.Printf("[Updater] 正在从 %s 写入新版本...", actualURL)

	out, err := os.OpenFile(newExePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error": "无法创建新版本临时文件: " + err.Error(),
		})
		return
	}
	_, copyErr := io.Copy(out, resp.Body)
	out.Close()
	if copyErr != nil {
		_ = os.Remove(newExePath)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error": "保存更新包数据失败: " + copyErr.Error(),
		})
		return
	}
	_ = os.Chmod(newExePath, 0755)

	// 2. 跨平台二进制替换
	oldExePath := currentExe + ".old"
	_ = os.Remove(oldExePath) // 若存在旧残留先移除
	if err := os.Rename(currentExe, oldExePath); err != nil {
		_ = os.Remove(newExePath)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error": "重命名当前运行程序失败: " + err.Error(),
		})
		return
	}

	// 3. 将 newExe 重命名为 targetExe
	if err := os.Rename(newExePath, currentExe); err != nil {
		// 回滚
		_ = os.Rename(oldExePath, currentExe)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error": "替换新版本可执行文件失败: " + err.Error(),
		})
		return
	}

	// 成功响应客户端
	writeJSON(w, http.StatusOK, map[string]any{
		"success":        true,
		"latest_version": rel.TagName,
		"message":        "最新版本已成功下载并就绪，系统将在 2 秒后自动重启更新！",
	})

	// 4. 异步重启新进程并退出当前进程
	go func() {
		time.Sleep(1500 * time.Millisecond)
		if isDockerEnvironment() {
			if h.cfg.StopFunc != nil {
				h.cfg.StopFunc()
			}
			os.Exit(0)
			return
		}

		// 本地桌面或独立进程模式：启动新进程并退出旧进程
		if h.cfg.StopFunc != nil {
			h.cfg.StopFunc()
		}

		if runtime.GOOS == "windows" {
			// Windows 下延迟 1 秒启动新进程，确保原进程完全退出并释放网络端口
			spawnCmd := fmt.Sprintf("ping 127.0.0.1 -n 2 >nul & start \"\" %q", currentExe)
			cmd := sysproc.HideWindow(exec.Command("cmd", "/c", spawnCmd))
			_ = cmd.Start()
			os.Exit(0)
			return
		}

		cmd := sysproc.HideWindow(exec.Command(currentExe, os.Args[1:]...))
		cmd.Dir = filepath.Dir(currentExe)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		_ = cmd.Start()
		os.Exit(0)
	}()
}
