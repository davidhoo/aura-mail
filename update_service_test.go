package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo"
)

func newTestUpdateHooks() updaterHooks {
	return updaterHooks{
		version:    func() string { return "0.2.5" },
		enabled:    func() bool { return true },
		check:      func(context.Context) (*mygo.Update, error) { return nil, nil },
		install:    func(context.Context, *mygo.Update, func(int64, int64)) error { return nil },
		rolledBack: func() string { return "" },
		relaunch:   func() {},
	}
}

func TestUpdaterServiceCheckAndStatus(t *testing.T) {
	var next *mygo.Update
	hooks := newTestUpdateHooks()
	hooks.check = func(context.Context) (*mygo.Update, error) { return next, nil }
	svc := newUpdaterServiceWithHooks(hooks)

	initial := svc.GetStatus()
	if !initial.Enabled || initial.CurrentVersion != "0.2.5" || initial.Available || initial.CheckedAt != 0 {
		t.Fatalf("初始状态不符合预期：%+v", initial)
	}

	upToDate, err := svc.Check(context.Background())
	if err != nil {
		t.Fatalf("Check 不应失败：%v", err)
	}
	if upToDate.Available || upToDate.Update != nil || upToDate.CheckedAt <= 0 {
		t.Fatalf("已是最新版本时状态不符合预期：%+v", upToDate)
	}

	next = &mygo.Update{
		Version: "0.3.0",
		Notes:   "### ✨ 新增功能\n- 应用内自动更新",
		Date:    time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC),
	}
	found, err := svc.Check(context.Background())
	if err != nil {
		t.Fatalf("Check 不应失败：%v", err)
	}
	if !found.Available || found.Update == nil {
		t.Fatalf("检测到新版本时应返回可用更新：%+v", found)
	}
	if found.Update.Version != "0.3.0" || !strings.Contains(found.Update.Notes, "应用内自动更新") {
		t.Fatalf("更新信息不符合预期：%+v", found.Update)
	}
	if found.Update.Date != "2026-12-18T08:00:00Z" {
		t.Fatalf("更新日期格式不符合预期：%q", found.Update.Date)
	}
	stored := svc.GetStatus()
	if !stored.Available || stored.Update == nil || stored.Update.Version != "0.3.0" {
		t.Fatalf("GetStatus 应保留最近一次检查结果：%+v", stored)
	}

	next = nil
	cleared, err := svc.Check(context.Background())
	if err != nil {
		t.Fatalf("Check 不应失败：%v", err)
	}
	if cleared.Available || cleared.Update != nil {
		t.Fatalf("上游已无更新时应清空可用状态：%+v", cleared)
	}
}

func TestUpdaterServiceCheckDisabled(t *testing.T) {
	var calls atomic.Int32
	hooks := newTestUpdateHooks()
	hooks.enabled = func() bool { return false }
	hooks.check = func(context.Context) (*mygo.Update, error) {
		calls.Add(1)
		return &mygo.Update{Version: "0.3.0"}, nil
	}
	svc := newUpdaterServiceWithHooks(hooks)

	status, err := svc.Check(context.Background())
	if err != nil {
		t.Fatalf("不可自动更新时 Check 不应返回错误：%v", err)
	}
	if status.Enabled || status.DisabledReason == "" || status.Available {
		t.Fatalf("不可自动更新时应说明原因：%+v", status)
	}
	if calls.Load() != 0 {
		t.Fatalf("不可自动更新时不应发起网络检查，实际调用 %d 次", calls.Load())
	}
}

func TestUpdaterServiceCheckError(t *testing.T) {
	hooks := newTestUpdateHooks()
	hooks.check = func(context.Context) (*mygo.Update, error) {
		return nil, errors.New("mygo: checking for updates: Get \"https://github.com/liuweifeng/aura-mail/releases/latest/download/update-darwin-arm64.json\": dial tcp: lookup github.com: no such host")
	}
	svc := newUpdaterServiceWithHooks(hooks)

	_, err := svc.Check(context.Background())
	if err == nil {
		t.Fatal("网络错误时 Check 应返回错误")
	}
	if !strings.Contains(err.Error(), "检查更新失败：") || !strings.Contains(err.Error(), "无法连接更新服务器") {
		t.Fatalf("错误提示应清晰且中文化，实际 %q", err.Error())
	}
	if got := svc.GetStatus(); got.CheckedAt != 0 || got.Available {
		t.Fatalf("检查失败不应更新检查结果：%+v", got)
	}
}

func TestUpdaterServiceInstallProgressAndRestart(t *testing.T) {
	hooks := newTestUpdateHooks()
	up := &mygo.Update{
		Version: "0.3.0",
		Notes:   "### 更新内容\n- 修复若干问题",
		Date:    time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC),
	}
	hooks.check = func(context.Context) (*mygo.Update, error) { return up, nil }
	var installCalls atomic.Int32
	var relaunchCalls atomic.Int32
	hooks.install = func(_ context.Context, target *mygo.Update, progress func(int64, int64)) error {
		installCalls.Add(1)
		if target.Version != "0.3.0" {
			t.Errorf("安装的版本错误：%s", target.Version)
		}
		progress(25, 100)
		progress(100, 100)
		return nil
	}
	hooks.relaunch = func() { relaunchCalls.Add(1) }
	svc := newUpdaterServiceWithHooks(hooks)

	if _, err := svc.Check(context.Background()); err != nil {
		t.Fatalf("Check 失败：%v", err)
	}
	if err := svc.DownloadAndInstall(context.Background()); err != nil {
		t.Fatalf("DownloadAndInstall 失败：%v", err)
	}
	if installCalls.Load() != 1 {
		t.Fatalf("应调用一次安装，实际 %d 次", installCalls.Load())
	}
	afterInstall := svc.GetStatus()
	if afterInstall.Available || afterInstall.InstalledVersion != "0.3.0" {
		t.Fatalf("安装成功后状态不符合预期：%+v", afterInstall)
	}
	if afterInstall.Update == nil || afterInstall.Update.Version != "0.3.0" {
		t.Fatalf("安装成功后应保留更新日志供界面展示：%+v", afterInstall)
	}
	// 重启前再次检查不应重新提供同一版本
	again, err := svc.Check(context.Background())
	if err != nil {
		t.Fatalf("Check 失败：%v", err)
	}
	if again.Available || again.InstalledVersion != "0.3.0" {
		t.Fatalf("已安装待重启时不应再次提供同一版本：%+v", again)
	}
	svc.RestartToUpdate()
	if relaunchCalls.Load() != 1 {
		t.Fatalf("安装后 RestartToUpdate 应触发重启，实际 %d 次", relaunchCalls.Load())
	}
}

func TestUpdaterServiceInstallErrorKeepsCurrentVersionUsable(t *testing.T) {
	hooks := newTestUpdateHooks()
	hooks.check = func(context.Context) (*mygo.Update, error) {
		return &mygo.Update{Version: "0.3.0", Notes: "更新日志"}, nil
	}
	var approved atomic.Bool
	var relaunchCalls atomic.Int32
	hooks.install = func(context.Context, *mygo.Update, func(int64, int64)) error {
		if !approved.Load() {
			return errors.New("mygo: installing the update: the update is not signed with the app's key as the archive of 0.3.0 for darwin-arm64")
		}
		return nil
	}
	hooks.relaunch = func() { relaunchCalls.Add(1) }
	svc := newUpdaterServiceWithHooks(hooks)

	if _, err := svc.Check(context.Background()); err != nil {
		t.Fatalf("Check 失败：%v", err)
	}
	err := svc.DownloadAndInstall(context.Background())
	if err == nil {
		t.Fatal("签名校验失败时应返回错误")
	}
	if !strings.Contains(err.Error(), "签名校验未通过") || !strings.Contains(err.Error(), "当前版本未受影响") {
		t.Fatalf("签名失败提示不清晰：%q", err.Error())
	}
	failed := svc.GetStatus()
	if !failed.Available || failed.InstalledVersion != "" {
		t.Fatalf("安装失败后应保留可重试状态且不标记已安装：%+v", failed)
	}
	svc.RestartToUpdate()
	if relaunchCalls.Load() != 0 {
		t.Fatalf("未安装成功时不应重启应用，实际 %d 次", relaunchCalls.Load())
	}

	// 修复后重试应可正常完成安装
	approved.Store(true)
	if err := svc.DownloadAndInstall(context.Background()); err != nil {
		t.Fatalf("重试安装失败：%v", err)
	}
	if got := svc.GetStatus(); got.InstalledVersion != "0.3.0" {
		t.Fatalf("重试安装成功后应标记已安装：%+v", got)
	}
	svc.RestartToUpdate()
	if relaunchCalls.Load() != 1 {
		t.Fatalf("安装成功后应触发一次重启，实际 %d 次", relaunchCalls.Load())
	}
}

func TestUpdaterServiceInstallWithoutCheck(t *testing.T) {
	svc := newUpdaterServiceWithHooks(newTestUpdateHooks())
	if err := svc.DownloadAndInstall(context.Background()); err == nil || !strings.Contains(err.Error(), "请先检查更新") {
		t.Fatalf("未检查更新时安装应提示先检查，实际 %v", err)
	}
}

func TestUpdaterServiceConcurrentGuards(t *testing.T) {
	hooks := newTestUpdateHooks()
	releaseInstall := make(chan struct{})
	startedInstall := make(chan struct{})
	hooks.check = func(context.Context) (*mygo.Update, error) {
		return &mygo.Update{Version: "0.3.0", Notes: "更新日志"}, nil
	}
	hooks.install = func(ctx context.Context, _ *mygo.Update, _ func(int64, int64)) error {
		close(startedInstall)
		select {
		case <-releaseInstall:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	svc := newUpdaterServiceWithHooks(hooks)
	if _, err := svc.Check(context.Background()); err != nil {
		t.Fatalf("Check 失败：%v", err)
	}

	var wg sync.WaitGroup
	installErr := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		installErr <- svc.DownloadAndInstall(context.Background())
	}()
	<-startedInstall

	if _, err := svc.Check(context.Background()); err == nil || !strings.Contains(err.Error(), "正在下载或安装更新") {
		t.Fatalf("安装期间检查更新应被拒绝，实际 %v", err)
	}
	if err := svc.DownloadAndInstall(context.Background()); err == nil || !strings.Contains(err.Error(), "正在下载或安装更新") {
		t.Fatalf("重复安装应被拒绝，实际 %v", err)
	}
	var statusWG sync.WaitGroup
	for i := 0; i < 4; i++ {
		statusWG.Add(1)
		go func() {
			defer statusWG.Done()
			_ = svc.GetStatus()
		}()
	}
	statusWG.Wait()

	close(releaseInstall)
	wg.Wait()
	if err := <-installErr; err != nil {
		t.Fatalf("安装应成功：%v", err)
	}
}

func TestUpdaterServiceRolledBackReportedOnce(t *testing.T) {
	var calls atomic.Int32
	hooks := newTestUpdateHooks()
	hooks.rolledBack = func() string {
		if calls.Add(1) == 1 {
			return "0.3.0"
		}
		return ""
	}
	svc := newUpdaterServiceWithHooks(hooks)
	if got := svc.GetStatus().RolledBack; got != "0.3.0" {
		t.Fatalf("应报告被回滚的版本，实际 %q", got)
	}
	if got := svc.GetStatus().RolledBack; got != "0.3.0" {
		t.Fatalf("本次运行内应持续展示回滚信息，实际 %q", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("RolledBack 只应调用一次，实际 %d 次", calls.Load())
	}
}

func TestProgressEmitterThrottleAndFinish(t *testing.T) {
	type sample struct{ downloaded, total int64 }
	var samples []sample
	emitter := newProgressEmitter(func(downloaded, total int64) {
		samples = append(samples, sample{downloaded, total})
	})
	emitter.report(1, 100)
	emitter.report(2, 100)  // 100ms 内且总量未变，应被节流
	emitter.report(50, 100) // 100ms 内且尚未完成，仍应被节流
	emitter.report(100, 100)
	emitter.finish() // 已上报 100%，不应重复
	if len(samples) != 2 {
		t.Fatalf("节流结果不符合预期：%+v", samples)
	}
	if samples[0] != (sample{1, 100}) || samples[1] != (sample{100, 100}) {
		t.Fatalf("进度样本不符合预期：%+v", samples)
	}

	// 增量包失败回退到完整包时总量变化，应立即上报新进度
	emitter.report(10, 1000)
	if len(samples) != 3 || samples[2] != (sample{10, 1000}) {
		t.Fatalf("总量变化时应立即上报：%+v", samples)
	}
	emitter.finish()
	if len(samples) != 4 || samples[3] != (sample{1000, 1000}) {
		t.Fatalf("finish 应补发 100%%：%+v", samples)
	}
}

func TestUpdatePercent(t *testing.T) {
	cases := []struct {
		downloaded, total int64
		want              float64
	}{
		{0, 0, 0},
		{10, 0, 0},
		{0, 100, 0},
		{25, 100, 0.25},
		{100, 100, 1},
		{150, 100, 1},
		{-5, 100, 0},
	}
	for _, tc := range cases {
		if got := updatePercent(tc.downloaded, tc.total); got != tc.want {
			t.Errorf("updatePercent(%d,%d)=%v，期望 %v", tc.downloaded, tc.total, got, tc.want)
		}
	}
}

func TestDescribeUpdateError(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		stage string
		want  string
	}{
		{"更新被禁用", mygo.ErrUpdatesDisabled, "check", "不支持应用内自动更新"},
		{"超时", context.DeadlineExceeded, "check", "超时"},
		{"无发布版本", errors.New("GET https://github.com/liuweifeng/aura-mail/releases/latest/download/update-darwin-arm64.json: 404 Not Found"), "check", "尚未找到可用的正式发布版本"},
		{"访问受限", errors.New("GET https://api.github.com/repos/liuweifeng/aura-mail/releases: 403 Forbidden"), "check", "访问受限"},
		{"签名错误", errors.New("mygo: installing the update: the update is not signed with the app's key as the archive of 0.3.0 for darwin-arm64"), "install", "签名校验未通过"},
		{"清单缺少签名", errors.New("mygo: checking for updates: the manifest of 0.3.0 has no signature2: build it with this MyGo"), "check", "签名校验未通过"},
		{"大小不符", errors.New("downloaded 123 bytes, want 456"), "install", "大小与清单不一致"},
		{"无写入权限", errors.New("cannot write next to the app: permission denied"), "install", "无法写入应用所在目录"},
		{"更新包无效", errors.New("the update holds no app bundle"), "install", "更新包内容无效"},
		{"网络不可达", errors.New("Get \"https://github.com/liuweifeng/aura-mail/releases/latest/download/update-darwin-arm64.json\": dial tcp: lookup github.com: no such host"), "check", "无法连接更新服务器"},
		{"非 HTTPS", errors.New("refusing to download http://example.com/update.json: updates need HTTPS"), "check", "更新地址不安全"},
		{"未知检查错误", errors.New("boom"), "check", "检查更新失败，请稍后重试"},
		{"未知安装错误", errors.New("boom"), "install", "当前版本未受影响"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := describeUpdateError(tc.err, tc.stage)
			if !strings.Contains(got, tc.want) {
				t.Fatalf("describeUpdateError()=%q，期望包含 %q", got, tc.want)
			}
		})
	}
}
