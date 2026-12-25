// main.go workbuddy2api 入口：加载配置、构建 pool、起调度器与 HTTP 服务。
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/dshmgr"
	"workbuddy2api/internal/logfmt"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/redisstore"
	"workbuddy2api/internal/scheduler"
	"workbuddy2api/internal/server"
	"workbuddy2api/internal/session"
	"workbuddy2api/internal/sysproc"
	"workbuddy2api/internal/upstream"
	"workbuddy2api/internal/usermgr"
)

// modelJSONPath 由 state.json 路径推导 model.json 路径（同目录同名换缀）：
// 两者同为数据目录持久化物（Docker ./data volume），配套而非各自配置。
// state 路径为空（纯内存测试形态）→ 空 = 禁用 model.json 落盘（内存 + 种子仍可用）。
func modelJSONPath(stateFile string) string {
	if stateFile == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(stateFile), "model.json")
}

func pauseOnExit() {
	if runtime.GOOS == "windows" {
		fmt.Println("\n[提示] 按回车键 (Enter) 退出程序...")
		reader := bufio.NewReader(os.Stdin)
		_, _ = reader.ReadBytes('\n')
	}
}

func fatalExit(format string, v ...any) {
	msg := fmt.Sprintf(format, v...)
	log.Printf("[FATAL ERROR] %s", msg)
	showNativeError("WorkBuddy 2API 启动失败", msg)
	pauseOnExit()
	os.Exit(1)
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	sysproc.HideWindow(cmd)
	_ = cmd.Start()
}

func main() {
	// 确保工作目录为可执行文件所在目录（双击运行/快捷方式运行时至关重要，但开发时 go run 避开临时目录）
	if exePath, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exePath)
		// 如果不是 go run 产生的临时构建目录，才切换工作目录到 exeDir
		if !strings.Contains(strings.ToLower(exeDir), "go-build") && !strings.Contains(strings.ToLower(exeDir), "temp") {
			_ = os.Chdir(exeDir)
		}
	}

	cfgPath := flag.String("config", "config.json", "path to config json")
	headless := flag.Bool("headless", false, "run without GUI window")
	flag.Parse()

	// 若默认 config.json 不存在，自动创建默认配置文件供用户查阅与修改
	if *cfgPath == "config.json" {
		if _, err := os.Stat("config.json"); os.IsNotExist(err) {
			defaultCfg := Default()
			defaultCfg.Admin.Enabled = true        // 方便单机使用控制台
			defaultCfg.APIKey = "sk-workbuddy2api" // 默认生成 API Key，避免 admin.enabled 导致启动校验冲突
			if data, err := json.MarshalIndent(defaultCfg, "", "  "); err == nil {
				_ = os.WriteFile("config.json", data, 0644)
				log.Printf("已自动生成默认配置文件 config.json")
			}
		}
	}

	cfg, err := Load(*cfgPath)
	if err != nil {
		// 配置文件不存在时给一次机会用纯默认 + env
		if os.IsNotExist(err) {
			log.Printf("config %s not found, using defaults+env", *cfgPath)
			cfg, err = Load("")
		}
		if err != nil {
			fatalExit("加载配置文件失败: %v\n请检查 config.json 是否格式正确", err)
		}
	}

	// 自动创建 auth_dir 和 state_file 目录，保证目录具有完全读写权限
	if cfg.AuthDir != "" {
		if err := os.MkdirAll(cfg.AuthDir, 0777); err != nil {
			log.Printf("WARN: mkdir auth_dir %s: %v", cfg.AuthDir, err)
		}
		_ = os.Chmod(cfg.AuthDir, 0777)
	}
	if cfg.StateFile != "" {
		stateDir := filepath.Dir(cfg.StateFile)
		if err := os.MkdirAll(stateDir, 0777); err != nil {
			log.Printf("WARN: mkdir state dir %s: %v", stateDir, err)
		}
		_ = os.Chmod(stateDir, 0777)
	}

	auths, err := auth.LoadDir(cfg.AuthDir)
	if err != nil {
		log.Printf("WARN: load auths: %v (首次运行可能无账号，请在面板中添加)", err)
		auths = nil
	}
	log.Printf("loaded %d account(s) from %s", len(auths), cfg.AuthDir)

	// global realm 路由开关（config global.enabled，缺省 true）：注入 auth 包全局闸。
	// Realm()/IsGlobal() 先过此闸——显式 false 时恒 cn（逃生门：纯 CN 锁定的第一道闸）。
	auth.SetGlobalEnabled(cfg.Global.Enabled)

	// model.json 本地缓存接线（context_length 四级查找链第 3 级）：数据目录与
	// state.json 同风格（Docker volume 持久化路径 ./data）。首次缺失/损坏自动回落
	// 仓库种子 embed；models.dev 按需拉取成功后原子写回。
	upstream.SetModelCatalogPath(modelJSONPath(cfg.StateFile))

	// 初始化 Token 与调用指标永久记忆
	metricsPath := filepath.Join(filepath.Dir(cfg.StateFile), "metrics.json")
	server.InitMetricsPersistence(metricsPath)

	// redisstore：未配置/连接失败 → Noop（纯内存模式，一切功能照常）。
	store := redisstore.New(cfg.Upstash.URL, cfg.Upstash.Token)

	p := pool.New(cfg.StateFile)
	defer p.Close() // 进程退出前停后台落盘 goroutine + 最后补一次落盘（FIX-4:goroutine 泄漏）
	p.SetStore(store)
	p.RestoreFromSnapshot() // 择新恢复：Redis 快照比本地新才采用，否则本地优先
	p.SyncToDir(auths)      // 与 auths 目录对齐：新账号加入、已删除文件账号剔除（状态保留）

	// 打印账号池启动明细与域/归属分布（提升 Docker 环境下排障可观测性）
	cnCount := 0
	globalCount := 0
	for _, a := range auths {
		if a.Realm() == "global" {
			globalCount++
		} else {
			cnCount++
		}
		log.Printf("INFO: [startup] account: uid=%s nick=%s realm=%s owner=%s domain=%s",
			logfmt.Label(a.UID, a.Nickname), a.Nickname, a.Realm(), a.OwnerValue(), a.Domain)
	}
	log.Printf("INFO: [startup] account pool summary: total=%d (cn=%d, global=%d)", len(auths), cnCount, globalCount)

	// auths 目录热加载：新增凭证文件自动进池，免去「加完账号手动重启网关」。
	// 启动时的 SyncToDir 已建立基线，监听只在后续目录内容变化时触发（见 pool/watch.go）。
	stopWatch := p.StartAuthDirWatch(cfg.AuthDir)
	defer stopWatch()

	// 熔断器 + 在途上限 + 三因子加权调优（从 config 注入，非正值回退默认）。
	p.SetBreaker(cfg.Pool.BreakerThreshold, cfg.BreakerCooldownDur, cfg.BreakerCooldownMaxD)
	// 连败降权（issue #114）：ErrClient/传输层连败 N 次临时出池。
	p.SetDegrade(cfg.Pool.DegradeThreshold, cfg.DegradeCooldownDur, cfg.DegradeCooldownMaxD)
	p.SetMaxInFlight(cfg.Pool.MaxInFlight)
	p.SetMaxInFlightGlobal(cfg.Pool.MaxInFlightGlobal) // global 域在途分档（WAF 403 修复 P1-1，默认 2）
	p.SetSoftRateMax(cfg.SoftRateMaxDur)               // 软冷却指数退避封顶（soft_rate_max，默认 2h）
	p.SetWeights(cfg.Pool.IdleWeightPerHour, cfg.Pool.IdleWeightMax)
	p.SetCostExploreInterval(cfg.CostExploreIntervalDur) // costTier 探索窗口（issue #136，默认 30m；0 关停）

	// 会话粘性路由（可配关闭）。
	var sessRouter *session.Router
	redisMode := "noop"
	if _, ok := store.(redisstore.Noop); !ok {
		redisMode = "upstash"
	}
	if cfg.SessionSticky.Enabled {
		sessRouter = session.New(session.Config{
			TTL:        cfg.SessionTTL,
			GCInterval: cfg.SessionGCInterval,
			Store:      store,
			Available:  p.AvailableUIDs,
			// 按模型的可用性口径：绑定号在当前模型被 6004 限额时重分配，
			// 而不是被钉在这个号上反复失败。
			// realm 感知闭包：带前缀模型名按 realm 过滤可用账号（跨 realm 不泄漏，
			// 见 wiring.go）；裸名走 cn（现状零回归）。
			AvailableForModel: realmAwareAvailableForModel(p),
		})
		sessRouter.LoadFromStore() // 启动时从 Redis 恢复粘性（读操作仅此处）
		sessRouter.StartGC()
		defer sessRouter.StopGC()
	}
	sessCount := func() int {
		if sessRouter != nil {
			return sessRouter.Count()
		}
		return 0
	}

	up := upstream.NewWithProxy(cfg.Upstream.Proxy)
	// 短 RPC 总时长上限（refresh/checkin/balance/FetchModels），语义不变。
	up.HTTP.Timeout = time.Duration(cfg.Upstream.TimeoutSeconds) * time.Second
	// 聊天 SSE 首字节前（响应头）上限：cfg 已 normalize（缺省回落 timeout_seconds）。
	up.HeaderTimeout = time.Duration(cfg.Upstream.HeaderTimeoutSeconds) * time.Second
	if tr, ok := up.ChatHTTP.Transport.(*http.Transport); ok {
		tr.ResponseHeaderTimeout = up.HeaderTimeout
	}
	// 聊天 SSE 流中空闲上限（S3 空闲监控读取）。
	up.IdleTimeout = time.Duration(cfg.Upstream.IdleTimeoutSeconds) * time.Second
	up.SanitizeFingerprints = cfg.Features.SanitizeBlacklistFingerprints
	// 出站 UA（A 段）：非空才做显式覆盖，空 = 默认 WorkBuddy 三段式
	// `WorkBuddy/<client_version> WorkBuddy/<client_version> CLI/<cli_version>`。
	up.UserAgent = cfg.Upstream.UserAgent
	// 版本段（upstream.client_version / cli_version）：空 = 各走内置默认。
	up.ClientVersion = cfg.Upstream.ClientVersion
	up.CliVersion = cfg.Upstream.CliVersion
	// 设备风控头（X-Device-Token）全局兜底 + 文件读取路径；空 = 不注入。
	up.DeviceToken = cfg.Upstream.DeviceToken
	up.DeviceTokenFile = cfg.Upstream.DeviceTokenFile
	// 用量归属头（X-Product/X-IDE-*）+ 客户端 IP 透传开关（见 ChatHeaders / handler）。
	up.ClientName = cfg.Upstream.ClientName
	up.PassthroughIP = cfg.Upstream.PassthroughIP
	// global realm 双域路由（config global 段）：base 空回落内置默认 https://www.workbuddy.ai；
	// GlobalEnabled 与 auth 包开关一致（双保险第二道闸在 upstream.globalOn）。
	up.ChatBaseGlobal = cfg.Global.ChatBase
	up.BillingBaseGlobal = cfg.Global.BillingBase
	up.GlobalEnabled = cfg.Global.Enabled

	sch := scheduler.New(scheduler.Config{
		Pool:                p,
		Upstream:            up,
		CheckinHours:        cfg.Schedule.CheckinHours,
		TravelHours:         cfg.Schedule.TravelHours,
		ActivityHours:       cfg.Schedule.ActivityHours,
		KeepaliveHours:      cfg.Schedule.KeepaliveHours,
		SchoolHours:         cfg.Schedule.SchoolHours,
		CatHours:            cfg.Schedule.CatHours,
		TasksHours:          cfg.Schedule.TasksHours,
		ActivityReportCount: cfg.Schedule.ActivityReportCount,
		ExpiringSoonWindow:  cfg.ExpiringSoonDur, // 快过期积分优先消耗（issue:积分过期）
		CheckinDisabled:     !cfg.Schedule.CheckinEnabled,
		TravelDisabled:      !cfg.Schedule.TravelEnabled,
		ActivityDisabled:    !cfg.Schedule.ActivityEnabled,
		KeepaliveDisabled:   !cfg.Schedule.KeepaliveEnabled,
		SchoolDisabled:      !cfg.Schedule.SchoolEnabled,
		CatDisabled:         !cfg.Schedule.CatEnabled,
		TasksDisabled:       !cfg.Schedule.TasksEnabled,
	})
	switch {
	case !cfg.Schedule.CheckinEnabled:
		log.Printf("签到已禁用（schedule.checkin_enabled=false）")
	default:
		log.Printf("签到已启用：%v 点（签到 + 余额查询解冻）", cfg.Schedule.CheckinHours)
	}
	switch {
	case !cfg.Schedule.TravelEnabled:
		log.Printf("猫猫旅行已禁用（schedule.travel_enabled=false）")
	default:
		log.Printf("猫猫旅行已启用：%v 点（独立排程：领养 / 派出 / 领奖）", cfg.Schedule.TravelHours)
	}
	switch {
	case !cfg.Schedule.ActivityEnabled:
		log.Printf("活跃上报已禁用（schedule.activity_enabled=false）")
	default:
		log.Printf("活跃上报已启用：%v 点（每号 %d 条，点亮连登 + 补满领猫对话门槛）", cfg.Schedule.ActivityHours, cfg.Schedule.ActivityReportCount)
	}
	if !cfg.Schedule.KeepaliveEnabled {
		log.Printf("token 保活已禁用（schedule.keepalive_enabled=false）")
	} else {
		log.Printf("token 保活已启用：%v 点", cfg.Schedule.KeepaliveHours)
	}
	if !cfg.Schedule.SchoolEnabled {
		log.Printf("开学季任务已禁用（schedule.school_enabled=false）")
	} else {
		log.Printf("开学季任务已启用：%v 点（school_open_day_2026.py ALL --run --yes）", cfg.Schedule.SchoolHours)
	}
	if !cfg.Schedule.CatEnabled {
		log.Printf("夜猫子任务已禁用（schedule.cat_enabled=false）")
	} else {
		log.Printf("夜猫子任务已启用：%v 点（task_runner.py ALL --yes --only black_cat）", cfg.Schedule.CatHours)
	}
	if !cfg.Schedule.TasksEnabled {
		log.Printf("全量任务已禁用（schedule.tasks_enabled=false）")
	} else {
		log.Printf("全量任务已启用：%v 点（task_runner.py ALL --yes）", cfg.Schedule.TasksHours)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 初始化用户与角色管理器（数据落盘于 ./data/users.json）
	usersFile := filepath.Join("./data", "users.json")
	if cfg.StateFile != "" {
		usersFile = filepath.Join(filepath.Dir(cfg.StateFile), "users.json")
	}
	usersDir := filepath.Dir(usersFile)
	_ = os.MkdirAll(usersDir, 0777)
	_ = os.Chmod(usersDir, 0777)
	userMgr, err := usermgr.New(usersFile, cfg.WebPassword, cfg.APIKey)
	if err != nil || userMgr == nil {
		log.Printf("WARN: [usermgr] 初始化持久化用户数据异常 (%v)，自动启用纯内存用户管理器", err)
		userMgr, _ = usermgr.New("", cfg.WebPassword, cfg.APIKey)
	}

	// 初始化 DeepSeek Harness (dsh) 进程管理器
	var dshManager *dshmgr.Manager
	if strings.EqualFold(os.Getenv("ENABLE_DSH"), "1") || strings.EqualFold(os.Getenv("ENABLE_DSH"), "true") || strings.EqualFold(os.Getenv("WB2A_ENABLE_DSH"), "1") || strings.EqualFold(os.Getenv("WB2A_ENABLE_DSH"), "true") {
		dshDir := filepath.Join("./data", "dsh")
		if cfg.StateFile != "" {
			dshDir = filepath.Join(filepath.Dir(cfg.StateFile), "dsh")
		}
		dshManager = dshmgr.New(dshDir)
	}
	// disabled old unconditional init: dshManager := dshmgr.New(dshDir)

	alertMgr := server.NewAlertManager(server.AlertConfig{
		Enabled:   cfg.Alert.Enabled,
		Webhooks:  cfg.Alert.Webhooks,
		Events:    cfg.Alert.Events,
		MinCredit: cfg.Alert.MinCredit,
	})

	h := server.NewHandler(server.Config{
		Pool:         p,
		Upstream:     up,
		APIKey:             cfg.APIKey,
		ListenAddr:         cfg.Listen,
		IPWhitelistEnabled: cfg.IPWhitelistEnabled,
		AllowedIPs:         cfg.AllowedIPs,
		AllowLocalhost:     cfg.AllowLocalhost,
		CheckinEnabled:     &cfg.Schedule.CheckinEnabled,
		CheckinHours:       cfg.Schedule.CheckinHours,
		ExpiringSoon:       cfg.ExpiringSoonDur,
		Session:      sessRouter,
		StickyCount:  sessCount,
		RedisMode:    redisMode,
		SoftCooldown: cfg.SoftRateDur,
		PromptMode:   cfg.Prompt.Mode,
		PromptText:   cfg.PromptText,
		// global realm 开关（handler 侧第三道闸：modelList 据此决定是否列 global 名单）。
		GlobalEnabled: cfg.Global.Enabled,
		// 运维管理端点开关（config admin.enabled，默认 false）。
		AdminEnabled:    cfg.Admin.Enabled,
		ConfigPath:      *cfgPath,
		StateFile:       cfg.StateFile,
		AuthDir:         cfg.AuthDir,
		WebPassword:     cfg.WebPassword,
		UserMgr:         userMgr,
		DshMgr:          dshManager,
		StopFunc:        stop,
		QueueTimeout:    time.Duration(cfg.Pool.QueueTimeoutSeconds) * time.Second,
		ModelAliases:    cfg.ModelAliases,
		ModelRoutes:     cfg.ModelRoutes,
		FreeModels:      cfg.FreeModels,
		AutoFreeEnabled: cfg.AutoFreeEnabled,
		AlertMgr:             alertMgr,
		RunTasksFunc:         sch.RunTasksNow,
		RunTasksAccountsFunc: sch.RunTasksForAccounts,
		RunTravelFunc:        sch.RunTravelNow,
	})

	go sch.Run(ctx)

	// 服务启动后 1 秒全量拉取所有 CN 与 GLOBAL 账号的真实积分余额（避免重启后显示历史旧值或 0）
	go func() {
		select {
		case <-time.After(1 * time.Second):
			h.WarmupCreditsAsync()
		case <-ctx.Done():
			return
		}
		ticker := time.NewTicker(30 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				h.WarmupCreditsAsync()
			case <-ctx.Done():
				return
			}
		}
	}()

	// 服务启动自检：按「签到 -> 成长任务(含5连对话解锁领猫) -> 猫猫旅行(领养/派出/领奖)」顺序联动执行，
	// 避免新号还没解锁对话门槛时派猫失败并被当日防抖跳过。
	go func() {
		select {
		case <-time.After(3 * time.Second):
		case <-ctx.Done():
			return
		}
		if cfg.Schedule.CheckinEnabled {
			log.Printf("[scheduler] 服务启动自检：1/3 执行首次自动签到与余额刷新...")
			sch.RunCheckinNow()
		}
		if ctx.Err() != nil {
			return
		}
		if cfg.Schedule.TasksEnabled {
			log.Printf("[scheduler] 服务启动自检：2/3 执行全量成长任务与最新活动积分流水线...")
			sch.RunTasksNow()
		}
		if ctx.Err() != nil {
			return
		}
		if cfg.Schedule.TravelEnabled {
			log.Printf("[scheduler] 服务启动自检：3/3 执行猫猫旅行巡检（领养/派出/领奖）...")
			sch.RunTravelNow()
		}
	}()

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           h,
		ReadHeaderTimeout: 30 * time.Second,
		// ReadTimeout 覆盖整个请求读取（含 body）：防慢速 body 拖死连接。
		// max_body_mb 已移除（请求体无上限，交由上游自然响应），超大 body 成为
		// 唯一的自然约束：60s 内传不完会得到连接错误（read timeout）而非 413。
		ReadTimeout: 60 * time.Second,
		// IdleTimeout keep-alive 空闲连接回收：配合 ctx 传播（FIX-2）防连接泄漏堆积。
		// 注意：SSE 流式响应期间连接非空闲，不受此项掐断；不设全局 WriteTimeout
		// （长流式生成合法时长可达数分钟，全局 WriteTimeout 会误杀在途 SSE）。
		IdleTimeout: 120 * time.Second,
	}
	go func() {
		<-ctx.Done()
		server.SaveMetricsSnapshot() // 信号触发：先落盘指标数据
		p.Flush()                    // 先落盘账号池状态再做优雅停机
		// Flush 已把最后一笔状态快照提交给 Redis（fire-and-forget）；store.Close
		// 等 Upstash 在途/排队写排空再关连接——最后一笔镜像必须写完才退出（发现 4）。
		// Noop 的 Close 是空操作；单写上限 5s × 上限 8，Close 内部另有超时兜底。
		if cErr := store.Close(); cErr != nil {
			log.Printf("WARN: [server] redisstore close: %v", cErr)
		}
		if dshManager != nil {
			dshManager.Stop()
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	if cfg.Global.Enabled {
		log.Printf("global realm 已启用（chat_base=%q billing_base=%q，空=默认 workbuddy.ai）",
			cfg.Global.ChatBase, cfg.Global.BillingBase)
	} else {
		log.Printf("global realm 已禁用（config global.enabled=false，纯 CN）")
	}

	host := "127.0.0.1"
	port := "7863"
	if strings.Contains(cfg.Listen, ":") {
		parts := strings.Split(cfg.Listen, ":")
		if parts[0] != "" && parts[0] != "0.0.0.0" {
			host = parts[0]
		}
		if len(parts) > 1 && parts[1] != "" {
			port = parts[1]
		}
	}
	uiURL := fmt.Sprintf("http://%s:%s", host, port)

	// 后台启动 HTTP 服务
	go func() {
		log.Printf("workbuddy2api listening on %s (api_key=%v)", cfg.Listen, cfg.APIKey != "")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			fatalExit("HTTP 端口监听失败: %v\n请检查端口 %s 是否被其他程序占用，或者以管理员身份运行", err, cfg.Listen)
		}
	}()

	// 桌面窗口模式 (非 headless)
	if !*headless {
		if runDesktopGUI(uiURL, stop) {
			return
		}
	}

	// 无头模式或不支持 webview 时的回退
	if !*headless {
		go func() {
			time.Sleep(500 * time.Millisecond)
			log.Printf("[WebUI] 正在打开控制面板: %s", uiURL)
			openBrowser(uiURL)
		}()
	}

	<-ctx.Done()
	log.Printf("bye")
}
