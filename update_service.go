package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
)

const (
	updateCheckTimeout   = 30 * time.Second
	updateInstallTimeout = 30 * time.Minute
	updateProgressTick   = 100 * time.Millisecond
	// updateNoReleaseRetryDelay 是清单 404/尚未发布时的短暂重试间隔：
	// 刚发布后 GitHub Release 的 latest 指针或清单可能尚未就绪，稍等一次再判断。
	updateNoReleaseRetryDelay = 500 * time.Millisecond
	// updateLatestReleaseURL 用于清单不可达时回退确认 GitHub 上最新正式发布版本。
	updateLatestReleaseURL = "https://api.github.com/repos/liuweifeng/aura-mail/releases/latest"
)

// UpdateProgress 在下载更新包时向前端广播已下载字节数与总量，供进度条展示。
var UpdateProgress = mygo.NewEvent[UpdateProgressEvent]("update:progress")

// UpdateProgressEvent 是更新包下载进度事件（总量未知时为 0）。
type UpdateProgressEvent struct {
	Downloaded int64   `json:"downloaded"`
	Total      int64   `json:"total"`
	Percent    float64 `json:"percent"`
}

// UpdateInfo 描述检测到的新版本及其更新日志（中文 Markdown，来源于 CHANGELOG.md 对应版本段落）。
type UpdateInfo struct {
	Version string `json:"version"`
	Notes   string `json:"notes"`
	Date    string `json:"date,omitempty"`
}

// UpdateStatus 汇总当前版本、自动更新能力与最近一次检查结果。
type UpdateStatus struct {
	CurrentVersion string `json:"currentVersion"`
	// Enabled 表示当前构建与安装位置支持应用内自动更新（开发构建/只读位置为 false）。
	Enabled        bool   `json:"enabled"`
	DisabledReason string `json:"disabledReason,omitempty"`
	// Available 表示检测到可安装的新版本。
	Available  bool        `json:"available"`
	Update     *UpdateInfo `json:"update,omitempty"`
	CheckedAt  int64       `json:"checkedAt"`
	RolledBack string      `json:"rolledBack,omitempty"`
	// InstalledVersion 非空表示新版本已下载并通过签名校验，等待重启生效。
	InstalledVersion string `json:"installedVersion,omitempty"`
	// PendingRelease 表示 GitHub 上已有比当前版本更新的正式版本标签，但更新清单暂不可达（可能仍在发布中）。
	PendingRelease bool `json:"pendingRelease,omitempty"`
	// LatestVersion 是回退查询 GitHub Releases 得到的最新正式版本（不含 v 前缀）。
	LatestVersion string `json:"latestVersion,omitempty"`
}

// updaterHooks 收拢对 mygo.Updater 的调用，便于在单元测试中替换网络、安装与重启行为。
type updaterHooks struct {
	version       func() string
	enabled       func() bool
	check         func(ctx context.Context) (*mygo.Update, error)
	latestRelease func(ctx context.Context) (string, error)
	// noReleaseRetry 为清单 404/未发布时的短暂重试间隔；0 表示不重试。
	noReleaseRetry time.Duration
	install        func(ctx context.Context, up *mygo.Update, progress func(downloaded, total int64)) error
	rolledBack     func() string
	relaunch       func()
}

func defaultUpdaterHooks() updaterHooks {
	return updaterHooks{
		version:        mygo.App.Version,
		enabled:        mygo.Updater.Enabled,
		check:          mygo.Updater.Check,
		latestRelease:  fetchLatestReleaseVersion,
		noReleaseRetry: updateNoReleaseRetryDelay,
		install: func(ctx context.Context, up *mygo.Update, progress func(downloaded, total int64)) error {
			return up.Install(ctx, progress)
		},
		rolledBack: mygo.Updater.RolledBack,
		relaunch:   func() { mygo.App.Relaunch() },
	}
}

// UpdaterService 向前端提供应用内自动更新：检查 GitHub Releases 上的签名更新清单、展示中文更新日志、
// 下载并校验签名后安装，最后由界面重启到新版本。更新源固定为 mygo.config.ts 中配置的仓库。
type UpdaterService struct {
	mu    sync.Mutex
	hooks updaterHooks

	pending    *mygo.Update
	checking   bool
	installing bool

	checkedAt        int64
	available        bool
	pendingRelease   bool
	latestVersion    string
	updateInfo       *UpdateInfo
	installedVersion string
	rolledBack       string
	rolledBackRead   bool
}

func newUpdaterService() *UpdaterService {
	return newUpdaterServiceWithHooks(defaultUpdaterHooks())
}

func newUpdaterServiceWithHooks(hooks updaterHooks) *UpdaterService {
	return &UpdaterService{hooks: hooks}
}

// GetStatus 返回当前版本、自动更新能力与最近一次检查结果（不发起网络请求）。
func (s *UpdaterService) GetStatus() UpdateStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statusLocked()
}

// Check 从 GitHub Releases 检查是否有比当前版本更新的签名版本；返回最新状态，失败时返回中文错误。
func (s *UpdaterService) Check(ctx context.Context) (UpdateStatus, error) {
	s.mu.Lock()
	if s.installing {
		s.mu.Unlock()
		return UpdateStatus{}, errors.New("正在下载或安装更新，请稍候。")
	}
	if s.checking {
		s.mu.Unlock()
		return UpdateStatus{}, errors.New("正在检查更新，请稍候。")
	}
	if !s.hooks.enabled() {
		status := s.statusLocked()
		s.mu.Unlock()
		return status, nil
	}
	s.checking = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.checking = false
		s.mu.Unlock()
	}()

	checkCtx, cancel := context.WithTimeout(ctx, updateCheckTimeout)
	defer cancel()
	up, err := s.checkWithNoReleaseRetry(checkCtx)
	if err != nil {
		if isNoReleaseFeedError(err) {
			return s.handleNoRelease(checkCtx)
		}
		log.Printf("自动更新检查失败：%v", err)
		return UpdateStatus{}, fmt.Errorf("检查更新失败：%s", describeUpdateError(err, "check"))
	}

	s.mu.Lock()
	s.checkedAt = time.Now().UnixMilli()
	s.pendingRelease = false
	s.latestVersion = ""
	switch {
	case s.installedVersion != "":
		// 已安装的新版本在重启前不重复提供，保留其更新日志供界面展示。
		s.available = false
		s.pending = nil
	case up == nil:
		s.available = false
		s.pending = nil
		s.updateInfo = nil
	default:
		s.available = true
		s.pending = up
		s.updateInfo = &UpdateInfo{
			Version: up.Version,
			Notes:   up.Notes,
			Date:    up.Date.UTC().Format(time.RFC3339),
		}
	}
	status := s.statusLocked()
	s.mu.Unlock()
	return status, nil
}

// checkWithNoReleaseRetry 在清单 404/尚未发布时做一次短暂重试，兼容刚发布后清单或 latest 指针尚未就绪。
func (s *UpdaterService) checkWithNoReleaseRetry(ctx context.Context) (*mygo.Update, error) {
	up, err := s.hooks.check(ctx)
	if err == nil || !isNoReleaseFeedError(err) || s.hooks.noReleaseRetry <= 0 {
		return up, err
	}
	timer := time.NewTimer(s.hooks.noReleaseRetry)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
	}
	return s.hooks.check(ctx)
}

// handleNoRelease 处理清单 404/尚无正式发布的情况：回退查询 GitHub Releases 最新正式版标签与当前版本比较。
// 已是最新或最新标签更高（清单尚未就绪、可能正在发布中）都返回正常状态；只有回退查询本身失败才算检查失败。
func (s *UpdaterService) handleNoRelease(ctx context.Context) (UpdateStatus, error) {
	latest := ""
	if s.hooks.latestRelease != nil {
		v, err := s.hooks.latestRelease(ctx)
		switch {
		case err == nil:
			latest = normalizeReleaseVersion(v)
		case isNoReleaseFeedError(err):
			// 回退接口同样没有正式发布，按「暂无可用更新」的中性状态处理。
		default:
			log.Printf("自动更新检查失败（回退查询 GitHub Releases 失败）：%v", err)
			return UpdateStatus{}, fmt.Errorf("检查更新失败：%s", describeUpdateError(err, "check"))
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkedAt = time.Now().UnixMilli()
	s.available = false
	s.pending = nil
	s.updateInfo = nil
	s.latestVersion = latest
	switch {
	case s.installedVersion != "":
		s.pendingRelease = false
	case latest == "":
		s.pendingRelease = true
	default:
		s.pendingRelease = compareVersions(latest, s.hooks.version()) > 0
	}
	return s.statusLocked(), nil
}

// fetchLatestReleaseVersion 查询 GitHub Releases API 的最新正式版本标签并归一化为不含 v 前缀的版本号；
// 仓库尚无正式发布（404）时返回空版本与 nil 错误。
func fetchLatestReleaseVersion(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, updateLatestReleaseURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "aura-mail-updater")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", nil
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GET %s: %s", updateLatestReleaseURL, resp.Status)
	}
	var release struct {
		TagName    string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&release); err != nil {
		return "", fmt.Errorf("解析 GitHub Releases 响应失败：%w", err)
	}
	if release.Draft || release.Prerelease {
		return "", nil
	}
	version := normalizeReleaseVersion(release.TagName)
	if version == "" {
		return "", fmt.Errorf("GitHub Releases 返回了无效的版本标签 %q", release.TagName)
	}
	return version, nil
}

// DownloadAndInstall 下载当前检测到的新版本，校验签名与完整性后安装；成功后需调用 RestartToUpdate 重启生效。
// 安装失败不会修改当前应用，旧版本仍可正常使用，可再次调用重试。
func (s *UpdaterService) DownloadAndInstall(ctx context.Context) error {
	s.mu.Lock()
	if s.installing {
		s.mu.Unlock()
		return errors.New("正在下载或安装更新，请稍候。")
	}
	if s.pending == nil {
		s.mu.Unlock()
		return errors.New("当前没有可安装的更新，请先检查更新。")
	}
	up := s.pending
	s.installing = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.installing = false
		s.mu.Unlock()
	}()

	installCtx, cancel := context.WithTimeout(ctx, updateInstallTimeout)
	defer cancel()
	emitter := newProgressEmitter(func(downloaded, total int64) {
		_ = UpdateProgress.Broadcast(UpdateProgressEvent{
			Downloaded: downloaded,
			Total:      total,
			Percent:    updatePercent(downloaded, total),
		})
	})
	if err := s.hooks.install(installCtx, up, emitter.report); err != nil {
		log.Printf("自动更新安装失败：%v", err)
		return fmt.Errorf("下载或安装更新失败：%s", describeUpdateError(err, "install"))
	}
	emitter.finish()

	s.mu.Lock()
	s.installedVersion = up.Version
	s.available = false
	s.pending = nil
	if s.updateInfo == nil || s.updateInfo.Version != up.Version {
		s.updateInfo = &UpdateInfo{
			Version: up.Version,
			Notes:   up.Notes,
			Date:    up.Date.UTC().Format(time.RFC3339),
		}
	}
	s.mu.Unlock()
	return nil
}

// RestartToUpdate 重启应用以启用已安装的新版本；未安装任何更新时为空操作。
func (s *UpdaterService) RestartToUpdate() {
	s.mu.Lock()
	installed := s.installedVersion
	relaunch := s.hooks.relaunch
	s.mu.Unlock()
	if installed == "" || relaunch == nil {
		return
	}
	relaunch()
}

// statusLocked 组装当前状态，调用方需持有 s.mu。
func (s *UpdaterService) statusLocked() UpdateStatus {
	if !s.rolledBackRead && s.hooks.rolledBack != nil {
		s.rolledBack = s.hooks.rolledBack()
		s.rolledBackRead = true
	}
	enabled := s.hooks.enabled()
	status := UpdateStatus{
		CurrentVersion:   s.hooks.version(),
		Enabled:          enabled,
		Available:        enabled && s.available,
		CheckedAt:        s.checkedAt,
		RolledBack:       s.rolledBack,
		InstalledVersion: s.installedVersion,
		PendingRelease:   enabled && s.pendingRelease,
		LatestVersion:    s.latestVersion,
	}
	if !enabled {
		status.DisabledReason = updateDisabledReason()
		status.Available = false
	}
	if s.updateInfo != nil {
		info := *s.updateInfo
		status.Update = &info
	}
	return status
}

func updateDisabledReason() string {
	if mygo.IsDev() {
		return "开发版本不支持应用内自动更新。"
	}
	return "当前安装形式或位置不支持自动更新，请从 GitHub Releases 手动下载新版本。"
}

func updatePercent(downloaded, total int64) float64 {
	if total <= 0 {
		return 0
	}
	percent := float64(downloaded) / float64(total)
	if percent < 0 {
		return 0
	}
	if percent > 1 {
		return 1
	}
	return percent
}

// progressEmitter 对下载进度回调节流，避免刷屏式事件；增量包回退到完整包导致总量变化时立即上报。
type progressEmitter struct {
	mu          sync.Mutex
	last        time.Time
	lastTotal   int64
	lastPercent int
	fn          func(downloaded, total int64)
}

func newProgressEmitter(fn func(downloaded, total int64)) *progressEmitter {
	return &progressEmitter{fn: fn, lastPercent: -1}
}

func (p *progressEmitter) report(downloaded, total int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	percent := int(updatePercent(downloaded, total) * 100)
	if p.fn == nil {
		return
	}
	if !p.last.IsZero() && now.Sub(p.last) < updateProgressTick && total == p.lastTotal && downloaded < total {
		return
	}
	p.last = now
	p.lastTotal = total
	p.lastPercent = percent
	p.fn(downloaded, total)
}

func (p *progressEmitter) finish() {
	p.mu.Lock()
	total := p.lastTotal
	emittedFull := total > 0 && p.lastPercent >= 100
	fn := p.fn
	p.mu.Unlock()
	if fn != nil && total > 0 && !emittedFull {
		fn(total, total)
	}
}

// isNoReleaseFeedError 判断更新检查错误是否只是「尚无可用发布 / 更新清单暂不可达」（404 或上游未发布）。
// 这类情况不是真正的检查失败，应回退确认最新正式版本或给出中性提示。
func isNoReleaseFeedError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no release is published") ||
		strings.Contains(msg, "no version is published") ||
		strings.Contains(msg, "404")
}

// normalizeReleaseVersion 去掉 GitHub tag 的 v 前缀并校验为数字开头的版本号；无法识别时返回空串。
func normalizeReleaseVersion(tag string) string {
	tag = strings.TrimSpace(tag)
	tag = strings.TrimPrefix(tag, "v")
	if tag == "" || tag[0] < '0' || tag[0] > '9' {
		return ""
	}
	return tag
}

// compareVersions 按语义化版本规则比较版本号（忽略 v 前缀与构建元数据，预发布版低于正式版）。
func compareVersions(a, b string) int {
	coreA, preA := splitVersionPrerelease(normalizeReleaseVersion(a))
	coreB, preB := splitVersionPrerelease(normalizeReleaseVersion(b))
	if c := compareVersionFields(coreA, coreB); c != 0 {
		return c
	}
	switch {
	case preA == "" && preB == "":
		return 0
	case preA == "":
		return 1
	case preB == "":
		return -1
	default:
		return compareVersionFields(preA, preB)
	}
}

func splitVersionPrerelease(v string) (core, pre string) {
	if i := strings.IndexByte(v, '+'); i >= 0 {
		v = v[:i]
	}
	if i := strings.IndexByte(v, '-'); i >= 0 {
		return v[:i], v[i+1:]
	}
	return v, ""
}

func compareVersionFields(a, b string) int {
	fa := strings.Split(a, ".")
	fb := strings.Split(b, ".")
	for i := 0; i < len(fa) || i < len(fb); i++ {
		av, bv := "0", "0"
		if i < len(fa) {
			av = fa[i]
		}
		if i < len(fb) {
			bv = fb[i]
		}
		if av == bv {
			continue
		}
		an, aerr := strconv.Atoi(av)
		bn, berr := strconv.Atoi(bv)
		if aerr == nil && berr == nil {
			if an < bn {
				return -1
			}
			return 1
		}
		if av < bv {
			return -1
		}
		return 1
	}
	return 0
}

// describeUpdateError 把 mygo 更新器返回的英文技术错误映射为清晰的中文提示（原始错误会写入日志）。
func describeUpdateError(err error, stage string) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, mygo.ErrUpdatesDisabled) {
		return "当前版本不支持应用内自动更新。"
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "操作已取消或超时，请稍后重试。"
	}
	msg := strings.ToLower(err.Error())
	switch {
	case isNoReleaseFeedError(err):
		if stage == "install" {
			return "更新包暂时无法下载（可能仍在发布中），请稍后重试。"
		}
		return "暂无可用更新（可能正在发布中），请稍后再试。"
	case strings.Contains(msg, ": 403") || strings.Contains(msg, ": 429") || strings.Contains(msg, "rate limit"):
		return "更新服务访问受限或请求过于频繁，请稍后重试。"
	case strings.Contains(msg, "not signed with the app's key") || strings.Contains(msg, "no signature2") ||
		(strings.Contains(msg, "has no ") && strings.Contains(msg, " signature")) ||
		(strings.Contains(msg, "has no ") && strings.Contains(msg, "signature")) ||
		strings.Contains(msg, "invalid update public key"):
		return "更新包签名校验未通过，已拒绝安装，当前版本未受影响。"
	case strings.Contains(msg, "bytes, want") || strings.Contains(msg, "bytes, not"):
		return "更新包大小与清单不一致，可能下载不完整或已被篡改，已取消安装，当前版本未受影响。"
	case strings.Contains(msg, "invalid size"):
		return "更新清单中的安装包信息无效，已取消安装，当前版本未受影响。"
	case strings.Contains(msg, "cannot write next to the app") || strings.Contains(msg, "permission denied") ||
		strings.Contains(msg, "operation not permitted") || strings.Contains(msg, "read-only file system"):
		return "无法写入应用所在目录，请将 Aura Mail 安装到「应用程序」或用户目录后重试。"
	case strings.Contains(msg, "only app bundles can update themselves") || strings.Contains(msg, "cannot update themselves"):
		return "当前安装形式不支持自动更新，请从 GitHub Releases 手动下载新版本。"
	case strings.Contains(msg, "no app bundle") || strings.Contains(msg, "update archive") ||
		strings.Contains(msg, "unsupported entry") || strings.Contains(msg, "extract"):
		return "更新包内容无效，已取消安装，当前版本未受影响。"
	case strings.Contains(msg, "refusing to download") || strings.Contains(msg, "updates need https") ||
		strings.Contains(msg, "refusing the redirect"):
		return "更新地址不安全，已拒绝连接。"
	case strings.Contains(msg, "incomplete manifest") || strings.Contains(msg, "invalid manifest") ||
		strings.Contains(msg, "cannot unmarshal") || strings.Contains(msg, "invalid character") ||
		strings.Contains(msg, "unexpected end of json") || strings.Contains(msg, "unexpected eof") ||
		strings.Contains(msg, "jsontext"):
		return "更新清单内容无效，请稍后重试。"
	case strings.Contains(msg, ": 500") || strings.Contains(msg, ": 502") ||
		strings.Contains(msg, ": 503") || strings.Contains(msg, ": 504") ||
		strings.Contains(msg, "internal server error") || strings.Contains(msg, "bad gateway") ||
		strings.Contains(msg, "service unavailable") || strings.Contains(msg, "gateway timeout"):
		return "更新服务器暂时不可用，请稍后重试。"
	case strings.Contains(msg, "no such host") || strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "connection reset") || strings.Contains(msg, "timeout") ||
		strings.Contains(msg, "timed out") || strings.Contains(msg, "network is unreachable") ||
		strings.Contains(msg, "no response within") || strings.Contains(msg, "tls") ||
		strings.Contains(msg, "eof") || strings.Contains(msg, "get https://") ||
		strings.Contains(msg, `get "https://`):
		return "无法连接更新服务器，请检查网络连接后重试。"
	}
	if stage == "check" {
		return "请稍后重试。"
	}
	return "当前版本未受影响，请稍后重试。"
}
