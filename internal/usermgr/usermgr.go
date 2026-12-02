// Package usermgr 提供轻量级用户管理、角色权限控制、API Key 授权与持久化。
// 存储文件默认保存于持久化数据目录（如 ./data/users.json），支持容器挂载与更新平滑保留。
package usermgr

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	RoleAdmin = "admin"
	RoleUser  = "user"

	ModelScopeAll      = "all"
	ModelScopeFreeOnly = "free_only"
	ModelScopeCustom   = "custom"
)

// User 用户数据模型。
type User struct {
	ID           string    `json:"id"`
	Username     string    `json:"username"`
	PasswordHash string    `json:"password_hash"`
	Salt         string    `json:"salt"`
	Role         string    `json:"role"`    // "admin" | "user"
	APIKey       string    `json:"api_key"` // 用户专属 API Key，格式: sk-wb2a-...
	Disabled     bool      `json:"disabled"`
	CreatedAt    time.Time `json:"created_at"`

	// 多租户配额与频控 (F-07)
	DailyCreditLimit int64     `json:"daily_credit_limit"` // 每日积分上限 (0 = 不限)
	UsedCreditToday  int64     `json:"used_credit_today"`  // 当日已消耗积分
	LastCreditDay    string    `json:"last_credit_day"`    // 统计日期 "2006-01-02"
	RPM              int       `json:"rpm"`                // 每分钟请求频次上限 (0 = 不限)
	rpmCount         int       `json:"-"`
	rpmWindow        time.Time `json:"-"`

	// 模型访问权限与共享池开关（"" / "all" = 不限模型；"custom" = 仅允许 allowed_models；"free_only" = 仅免费模型与 allowed_models）
	ModelScope      string   `json:"model_scope,omitempty"`       // "" / "all" | "custom" | "free_only"
	AllowedModels   []string `json:"allowed_models,omitempty"`    // 管理员允许/放行的指定模型列表（支持前缀或通配符 *）
	AllowSharedPool bool     `json:"allow_shared_pool,omitempty"` // 是否允许使用管理员/公共账号池执行请求
	APIOnly         bool     `json:"api_only,omitempty"`          // 是否禁止登录 Web 控制台（纯 API 共享密钥模式）
}

// NormalizeModelScope 规范化模型权限范围标识，默认返回 "all"。
func NormalizeModelScope(scope string) string {
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case ModelScopeFreeOnly, "free", "free_and_custom", "restricted":
		return ModelScopeFreeOnly
	case ModelScopeCustom, "whitelist", "allowlist", "selected":
		return ModelScopeCustom
	default:
		return ModelScopeAll
	}
}

// NormalizeAllowedModels 清洗并去重管理员指定的额外放行模型列表。
func NormalizeAllowedModels(models []string) []string {
	if len(models) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(models))
	out := make([]string, 0, len(models))
	for _, m := range models {
		clean := strings.TrimSpace(m)
		if clean == "" {
			continue
		}
		key := strings.ToLower(clean)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, clean)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// EffectiveModelScope 返回用户生效的模型访问范围（管理员始终为 "all"）。
func (u *User) EffectiveModelScope() string {
	if u == nil || u.Role == RoleAdmin {
		return ModelScopeAll
	}
	return NormalizeModelScope(u.ModelScope)
}

// IsModelRestricted 判断用户是否处于受限模型权限模式（custom 自定义白名单或 free_only 仅免费+指定）。
func (u *User) IsModelRestricted() bool {
	s := u.EffectiveModelScope()
	return s == ModelScopeFreeOnly || s == ModelScopeCustom
}

// IsFreeImplicitlyAllowed 判断用户是否默认无需列入 allowed_models 即可调用所有 0 积分免费模型。
func (u *User) IsFreeImplicitlyAllowed() bool {
	return u.EffectiveModelScope() == ModelScopeFreeOnly
}

func cloneUser(u *User, sanitizeSecrets bool) *User {
	if u == nil {
		return nil
	}
	copied := *u
	if len(u.AllowedModels) > 0 {
		copied.AllowedModels = append([]string(nil), u.AllowedModels...)
	}
	if sanitizeSecrets {
		copied.PasswordHash = ""
		copied.Salt = ""
	}
	return &copied
}

// Manager 用户管理器。
type Manager struct {
	mu            sync.RWMutex
	filePath      string
	users         map[string]*User // username -> User
	byAPIKey      map[string]*User // api_key -> User
	allowRegister bool             // 是否开放注册（默认 true）
}

type persistedStore struct {
	AllowRegister bool    `json:"allow_register"`
	Users         []*User `json:"users"`
}

// New 初始化或载入用户管理器。
// 即使磁盘不可写或初次持久化失败，也会自动在内存中初始化默认 admin 并返回可用实例，
// 绝不返回 nil，确保控制台多用户功能始终 100% 可用。
func New(filePath string, defaultAdminPassword, defaultAPIKey string) (*Manager, error) {
	m := &Manager{
		filePath:      filePath,
		users:         make(map[string]*User),
		byAPIKey:      make(map[string]*User),
		allowRegister: true,
	}

	if filePath != "" {
		_ = os.MkdirAll(filepath.Dir(filePath), 0755)
	}

	if err := m.load(); err != nil {
		// 如果文件不存在或损坏，初始化默认管理员
		m.initDefaultAdmin(defaultAdminPassword, defaultAPIKey)
		if !os.IsNotExist(err) {
			log.Printf("WARN: [usermgr] 读取用户文件 %s 异常: %v，已重置为内存默认管理员", filePath, err)
		}
		if saveErr := m.save(); saveErr != nil {
			log.Printf("WARN: [usermgr] 持久化默认用户数据至 %s 失败 (将保持内存模式运行): %v", filePath, saveErr)
		}
	} else {
		// 如果加载成功但没有用户（比如空文件），补充默认 admin
		if len(m.users) == 0 {
			m.initDefaultAdmin(defaultAdminPassword, defaultAPIKey)
			_ = m.save()
		}
	}

	return m, nil
}

func (m *Manager) initDefaultAdmin(password, apiKey string) {
	if password == "" {
		password = "admin"
	}
	if apiKey == "" {
		apiKey = GenerateAPIKey()
	}

	salt := generateRandomHex(16)
	admin := &User{
		ID:           "u_admin",
		Username:     "admin",
		PasswordHash: hashPassword(password, salt),
		Salt:         salt,
		Role:         RoleAdmin,
		APIKey:       apiKey,
		Disabled:     false,
		CreatedAt:    time.Now(),
	}
	m.users[admin.Username] = admin
	m.byAPIKey[admin.APIKey] = admin
}

// AllowRegister 获取是否开放注册。
func (m *Manager) AllowRegister() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.allowRegister
}

// SetAllowRegister 设置是否开放注册并持久化。
func (m *Manager) SetAllowRegister(allow bool) error {
	m.mu.Lock()
	m.allowRegister = allow
	m.mu.Unlock()
	if err := m.save(); err != nil {
		log.Printf("WARN: [usermgr] 开放注册配置已在内存中生效，但落盘异常: %v", err)
	}
	return nil
}

// Authenticate 用户登录验证，成功返回 User 副本。
func (m *Manager) Authenticate(username, password string) (*User, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	u, ok := m.users[strings.ToLower(strings.TrimSpace(username))]
	if !ok {
		return nil, errors.New("用户不存在或密码错误")
	}
	if u.Disabled {
		return nil, errors.New("账号已被管理员禁用")
	}
	if u.APIOnly {
		return nil, errors.New("该密钥仅限 API 调用，禁止登录 Web 控制台")
	}

	// 如果管理员密码为空（单机免密模式），且用户名为 admin，免密放行
	if u.PasswordHash == "" && (u.Role == RoleAdmin || u.Username == "admin" || u.ID == "u_admin") {
		copied := *u
		return &copied, nil
	}

	expectedHash := hashPassword(password, u.Salt)
	if subtle.ConstantTimeCompare([]byte(u.PasswordHash), []byte(expectedHash)) != 1 {
		return nil, errors.New("用户不存在或密码错误")
	}

	return cloneUser(u, false), nil
}

// FindByAPIKey 根据 APIKey 查找用户。
func (m *Manager) FindByAPIKey(apiKey string) (*User, bool) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil, false
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	u, ok := m.byAPIKey[apiKey]
	if !ok || u.Disabled {
		return nil, false
	}
	return cloneUser(u, false), true
}

// FindByUsername 根据用户名查找用户。
func (m *Manager) FindByUsername(username string) (*User, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	u, ok := m.users[strings.ToLower(strings.TrimSpace(username))]
	if !ok {
		return nil, false
	}
	return cloneUser(u, false), true
}

// Register 注册新普通用户。
func (m *Manager) Register(username, password string) (*User, error) {
	username = strings.ToLower(strings.TrimSpace(username))
	if len(username) < 3 || len(username) > 32 {
		return nil, errors.New("用户名长度须在 3-32 个字符之间")
	}
	if len(password) < 6 {
		return nil, errors.New("密码长度至少 6 位")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.allowRegister {
		return nil, errors.New("系统当前已关闭自主注册，请联系管理员")
	}

	if _, exists := m.users[username]; exists {
		return nil, errors.New("该用户名已被注册")
	}

	salt := generateRandomHex(16)
	user := &User{
		ID:           "u_" + generateRandomHex(8),
		Username:     username,
		PasswordHash: hashPassword(password, salt),
		Salt:         salt,
		Role:         RoleUser,
		APIKey:       GenerateAPIKey(),
		Disabled:     false,
		CreatedAt:    time.Now(),
	}

	m.users[username] = user
	m.byAPIKey[user.APIKey] = user

	if err := m.saveLocked(); err != nil {
		log.Printf("WARN: [usermgr] 注册用户 %s 已在内存中成功创建，但持久化到 %s 异常: %v", username, m.filePath, err)
	}

	return cloneUser(user, false), nil
}

// CreateUser 由管理员直接创建新用户（不受 allowRegister 限制，可指定角色）。
func (m *Manager) CreateUser(username, password, role string) (*User, error) {
	username = strings.ToLower(strings.TrimSpace(username))
	if len(username) < 3 || len(username) > 32 {
		return nil, errors.New("用户名长度须在 3-32 个字符之间")
	}
	if len(password) < 6 {
		return nil, errors.New("密码长度至少 6 位")
	}
	if role != RoleAdmin && role != RoleUser {
		role = RoleUser
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if _, exists := m.users[username]; exists {
		return nil, errors.New("该用户名已存在")
	}

	salt := generateRandomHex(16)
	user := &User{
		ID:           "u_" + generateRandomHex(8),
		Username:     username,
		PasswordHash: hashPassword(password, salt),
		Salt:         salt,
		Role:         role,
		APIKey:       GenerateAPIKey(),
		Disabled:     false,
		CreatedAt:    time.Now(),
	}

	m.users[username] = user
	m.byAPIKey[user.APIKey] = user

	if err := m.saveLocked(); err != nil {
		log.Printf("WARN: [usermgr] 新用户 %s 已在内存中成功创建生效，但落盘到 %s 异常: %v", username, m.filePath, err)
	}

	return cloneUser(user, false), nil
}

// ResetUserAPIKey 重置指定用户的 API Key。
func (m *Manager) ResetUserAPIKey(username string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	u, ok := m.users[strings.ToLower(strings.TrimSpace(username))]
	if !ok {
		return "", errors.New("用户不存在")
	}

	oldKey := u.APIKey
	newKey := GenerateAPIKey()

	delete(m.byAPIKey, oldKey)
	u.APIKey = newKey
	m.byAPIKey[newKey] = u

	if err := m.saveLocked(); err != nil {
		log.Printf("WARN: [usermgr] 用户 %s API Key 已重置生效，但落盘异常: %v", username, err)
	}

	return newKey, nil
}

// ChangePassword 修改用户密码。
// 若管理员 (RoleAdmin / admin) 传入 newPassword 为空字符串，则清空密码（恢复免密模式）。
// 普通用户或设置新密码时，密码长度须至少 6 位。
func (m *Manager) ChangePassword(username, oldPassword, newPassword string, bypassOld bool) error {
	newPassword = strings.TrimSpace(newPassword)

	m.mu.Lock()
	defer m.mu.Unlock()

	u, ok := m.users[strings.ToLower(strings.TrimSpace(username))]
	if !ok {
		return errors.New("用户不存在")
	}

	isAdmin := u.Role == RoleAdmin || u.Username == "admin" || u.ID == "u_admin"

	if newPassword == "" {
		if !isAdmin {
			return errors.New("普通用户密码不可为空，长度至少 6 位")
		}
		// 管理员允许留空以清除密码并恢复免密模式
	} else if len(newPassword) < 6 {
		return errors.New("新密码长度至少 6 位（若需清除密码恢复免密请留空）")
	}

	if !bypassOld && u.PasswordHash != "" {
		expectedHash := hashPassword(oldPassword, u.Salt)
		if subtle.ConstantTimeCompare([]byte(u.PasswordHash), []byte(expectedHash)) != 1 {
			return errors.New("原密码错误")
		}
	}

	if newPassword == "" {
		u.PasswordHash = ""
		u.Salt = ""
	} else {
		salt := generateRandomHex(16)
		u.Salt = salt
		u.PasswordHash = hashPassword(newPassword, salt)
	}

	if err := m.saveLocked(); err != nil {
		log.Printf("WARN: [usermgr] 用户 %s 密码修改已在内存中生效，但落盘异常: %v", username, err)
	}
	return nil
}

// ToggleUserDisabled 启用/禁用用户（管理员操作）。
func (m *Manager) ToggleUserDisabled(username string, disabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	u, ok := m.users[strings.ToLower(strings.TrimSpace(username))]
	if !ok {
		return errors.New("用户不存在")
	}
	if u.Role == RoleAdmin && disabled {
		return errors.New("不能禁用超级管理员账号")
	}

	u.Disabled = disabled
	if err := m.saveLocked(); err != nil {
		log.Printf("WARN: [usermgr] 用户 %s 启用/禁用状态已在内存中生效，但落盘异常: %v", username, err)
	}
	return nil
}

// SetUserRole 修改用户角色（管理员操作）。
func (m *Manager) SetUserRole(username, role string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	u, ok := m.users[strings.ToLower(strings.TrimSpace(username))]
	if !ok {
		return errors.New("用户不存在")
	}
	if u.Username == "admin" && role != RoleAdmin {
		return errors.New("默认 admin 用户角色不可更改")
	}

	if role != RoleAdmin && role != RoleUser {
		return errors.New("无效的角色类型")
	}

	u.Role = role
	if err := m.saveLocked(); err != nil {
		log.Printf("WARN: [usermgr] 用户 %s 角色修改已在内存中生效，但落盘异常: %v", username, err)
	}
	return nil
}

// DeleteUser 删除用户（管理员操作）。
func (m *Manager) DeleteUser(username string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	username = strings.ToLower(strings.TrimSpace(username))
	u, ok := m.users[username]
	if !ok {
		return errors.New("用户不存在")
	}
	if u.Role == RoleAdmin || u.Username == "admin" {
		return errors.New("不能删除超级管理员账号")
	}

	delete(m.users, username)
	delete(m.byAPIKey, u.APIKey)

	if err := m.saveLocked(); err != nil {
		log.Printf("WARN: [usermgr] 用户 %s 已在内存中删除，但落盘异常: %v", username, err)
	}
	return nil
}

// ListUsers 列出所有用户（管理员操作）。
func (m *Manager) ListUsers() []*User {
	m.mu.RLock()
	defer m.mu.RUnlock()

	list := make([]*User, 0, len(m.users))
	for _, u := range m.users {
		list = append(list, cloneUser(u, true))
	}
	return list
}

func (m *Manager) load() error {
	if m.filePath == "" {
		return nil
	}
	data, err := os.ReadFile(m.filePath)
	if err != nil {
		return err
	}

	var store persistedStore
	if err := json.Unmarshal(data, &store); err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	m.allowRegister = store.AllowRegister
	m.users = make(map[string]*User)
	m.byAPIKey = make(map[string]*User)

	for _, u := range store.Users {
		m.users[strings.ToLower(u.Username)] = u
		if u.APIKey != "" {
			m.byAPIKey[u.APIKey] = u
		}
	}
	return nil
}

func (m *Manager) save() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.saveLocked()
}

func (m *Manager) saveLocked() error {
	if m.filePath == "" {
		return nil
	}

	usersList := make([]*User, 0, len(m.users))
	for _, u := range m.users {
		usersList = append(usersList, u)
	}

	store := persistedStore{
		AllowRegister: m.allowRegister,
		Users:         usersList,
	}

	raw, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return err
	}

	dir := filepath.Dir(m.filePath)
	if err := os.MkdirAll(dir, 0777); err != nil {
		// continue anyway
	}
	_ = os.Chmod(dir, 0777)

	tmpFile := m.filePath + ".tmp"
	if err := os.WriteFile(tmpFile, raw, 0666); err != nil {
		// 如果写 tmp 失败（例如跨文件系统或临时受限），回退直接写入目标文件
		if writeErr := os.WriteFile(m.filePath, raw, 0666); writeErr != nil {
			return fmt.Errorf("write %s failed: %w (fallback direct write: %v)", tmpFile, err, writeErr)
		}
		_ = os.Chmod(m.filePath, 0666)
		return nil
	}
	defer func() { _ = os.Remove(tmpFile) }()
	if err := os.Rename(tmpFile, m.filePath); err != nil {
		_ = os.Remove(m.filePath)
		if err2 := os.Rename(tmpFile, m.filePath); err2 != nil {
			// 在 Docker 挂载卷或 Windows 上 rename 可能受限，回退为直接写入目标文件
			if writeErr := os.WriteFile(m.filePath, raw, 0666); writeErr != nil {
				return fmt.Errorf("rename failed (%v) and fallback direct write failed: %w", err, writeErr)
			}
		}
	}
	_ = os.Chmod(m.filePath, 0666)
	return nil
}

func hashPassword(password, salt string) string {
	sum := sha256.Sum256([]byte(password + ":" + salt))
	return hex.EncodeToString(sum[:])
}

func generateRandomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// GenerateAPIKey 生成形如 sk-wb2a-xxxxxxxx... 的高强度 API Key。
func GenerateAPIKey() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return "sk-wb2a-" + hex.EncodeToString(b)
}

// SetUserQuota 管理员设置用户的每日积分配额与 RPM 限频 (F-07)。
func (m *Manager) SetUserQuota(username string, dailyLimit int64, rpm int) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	u, ok := m.users[strings.ToLower(strings.TrimSpace(username))]
	if !ok {
		return errors.New("用户不存在")
	}
	u.DailyCreditLimit = dailyLimit
	u.RPM = rpm
	return m.saveLocked()
}

// SetUserPermissions 管理员设置用户的模型访问范围、额外允许的指定模型、共享账号池权限与纯 API 限制。
func (m *Manager) SetUserPermissions(username, modelScope string, allowedModels []string, allowSharedPool, apiOnly *bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	u, ok := m.users[strings.ToLower(strings.TrimSpace(username))]
	if !ok {
		return errors.New("用户不存在")
	}

	normalizedScope := NormalizeModelScope(modelScope)
	if u.Role == RoleAdmin && normalizedScope != ModelScopeAll {
		return errors.New("管理员账号默认拥有全部模型权限，不能限制模型范围")
	}
	if u.Role == RoleAdmin && apiOnly != nil && *apiOnly {
		return errors.New("管理员账号不能设为纯 API 禁止登录模式")
	}

	switch normalizedScope {
	case ModelScopeFreeOnly:
		u.ModelScope = ModelScopeFreeOnly
	case ModelScopeCustom:
		u.ModelScope = ModelScopeCustom
	default:
		u.ModelScope = ""
	}
	u.AllowedModels = NormalizeAllowedModels(allowedModels)
	if allowSharedPool != nil {
		u.AllowSharedPool = *allowSharedPool
	}
	if apiOnly != nil {
		u.APIOnly = *apiOnly
	}
	return m.saveLocked()
}

// CheckRPM 校验用户是否超出每分钟请求频次上限 (RPM)。
func (m *Manager) CheckRPM(apiKey string) error {
	if apiKey == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	u, ok := m.byAPIKey[apiKey]
	if !ok || u == nil || u.RPM <= 0 {
		return nil
	}

	now := time.Now()
	if now.Sub(u.rpmWindow) >= time.Minute {
		u.rpmWindow = now
		u.rpmCount = 1
		return nil
	}
	if u.rpmCount >= u.RPM {
		return fmt.Errorf("rate limited: RPM limit exceeded (%d requests/min)", u.RPM)
	}
	u.rpmCount++
	return nil
}

// CheckDailyCredit 校验用户当日积分消耗是否超限。
func (m *Manager) CheckDailyCredit(apiKey string) error {
	if apiKey == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	u, ok := m.byAPIKey[apiKey]
	if !ok || u == nil || u.DailyCreditLimit <= 0 {
		return nil
	}

	today := time.Now().Format("2006-01-02")
	if u.LastCreditDay != today {
		u.LastCreditDay = today
		u.UsedCreditToday = 0
	}

	if u.UsedCreditToday >= u.DailyCreditLimit {
		return fmt.Errorf("daily quota exceeded: used %d / %d credits today", u.UsedCreditToday, u.DailyCreditLimit)
	}
	return nil
}

// DeductDailyCredit 累加扣减用户当日积分消耗。
func (m *Manager) DeductDailyCredit(apiKey string, creditCost int64) {
	if apiKey == "" || creditCost <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	u, ok := m.byAPIKey[apiKey]
	if !ok || u == nil || u.DailyCreditLimit <= 0 {
		return
	}

	today := time.Now().Format("2006-01-02")
	if u.LastCreditDay != today {
		u.LastCreditDay = today
		u.UsedCreditToday = 0
	}
	u.UsedCreditToday += creditCost
	_ = m.saveLocked()
}

