package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---- 熔断状态机 ----

func TestDecisionBreakerStateMachine(t *testing.T) {
	var logs []string
	var logMu sync.Mutex
	clock := time.Date(2026, 1, 2, 3, 4, 5, 0, time.Local)
	b := newAIBreaker()
	b.now = func() time.Time { return clock }
	b.logf = func(format string, args ...any) {
		logMu.Lock()
		defer logMu.Unlock()
		logs = append(logs, format)
	}

	// 阈值以下只累计失败次数，不熔断，自动触发仍放行
	if !b.AllowAuto() {
		t.Fatalf("初始状态应允许自动触发")
	}
	if b.RecordFailure(2) {
		t.Fatalf("第 1 次失败不应进入熔断")
	}
	if !b.AllowAuto() {
		t.Fatalf("未达到阈值前应允许自动触发")
	}
	if snap := b.Snapshot(); snap.State != breakerClosed || snap.FailureStreak != 1 {
		t.Fatalf("第 1 次失败后状态不符合预期：%+v", snap)
	}

	// 达到阈值：进入熔断，退避 30s
	if !b.RecordFailure(2) {
		t.Fatalf("第 2 次失败应触发熔断")
	}
	snap := b.Snapshot()
	if snap.State != breakerOpen || snap.FailureStreak != 2 {
		t.Fatalf("达到阈值后应进入熔断：%+v", snap)
	}
	if got := snap.RetryAt.Sub(clock); got != 30*time.Second {
		t.Fatalf("首次熔断退避应为 30s，实际 %s", got)
	}
	if b.AllowAuto() {
		t.Fatalf("熔断期内应跳过自动触发")
	}

	// 退避期内继续失败：退避时间按 1m → 2m → 5m 递增，并在第 4 次之后封顶 15m
	clock = clock.Add(29 * time.Second)
	if b.AllowAuto() {
		t.Fatalf("退避期内仍未到期时应继续跳过自动触发")
	}
	// 退避到期后的首次自动尝试作为探测：放行
	clock = clock.Add(time.Second)
	if !b.AllowAuto() {
		t.Fatalf("退避到期后应放行一次探测请求")
	}

	wantBackoffs := []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute, 15 * time.Minute, 15 * time.Minute}
	for i, want := range wantBackoffs {
		b.RecordFailure(2)
		got := b.Snapshot().RetryAt.Sub(clock)
		if got != want {
			t.Fatalf("第 %d 次延长退避应为 %s，实际 %s", i+1, want, got)
		}
	}

	// 成功一次即恢复：清空失败次数与熔断
	b.RecordSuccess()
	snap = b.Snapshot()
	if snap.State != breakerClosed || snap.FailureStreak != 0 || !snap.RetryAt.IsZero() {
		t.Fatalf("成功后应完全重置熔断：%+v", snap)
	}
	if !b.AllowAuto() {
		t.Fatalf("恢复后应允许自动触发")
	}

	// 手动重试：失败计数未达阈值时也能立即恢复正常
	b.RecordFailure(2)
	b.Reset()
	if b.AllowAuto() != true || b.Snapshot().FailureStreak != 0 {
		t.Fatalf("手动重置后应立即允许自动触发")
	}

	// 日志限频：熔断期间反复触发也不会刷屏
	logMu.Lock()
	n := len(logs)
	logMu.Unlock()
	if n == 0 || n > 2 {
		t.Fatalf("熔断日志应存在且限频（不超过 2 条），实际 %d 条：%v", n, logs)
	}
}

func TestNextBreakerBackoff(t *testing.T) {
	cases := map[int]time.Duration{
		0: 30 * time.Second,
		1: 30 * time.Second,
		2: time.Minute,
		3: 2 * time.Minute,
		4: 5 * time.Minute,
		5: 15 * time.Minute,
		9: 15 * time.Minute,
	}
	for streak, want := range cases {
		if got := nextBreakerBackoff(streak); got != want {
			t.Fatalf("streak=%d 期望 %s，实际 %s", streak, want, got)
		}
	}
}

// ---- 测试夹具 ----

// aiStubServer 是可切换行为的决策模型桩：故障时返回首字节即断开的响应（必现的连接层失败，不等超时）。
type aiStubServer struct {
	*httptest.Server
	requests atomic.Int64
	failing  atomic.Bool
	status   atomic.Int64
	valid    atomic.Bool
	dumpBody atomic.Bool
	dumped   atomic.Int64
	failAt   atomic.Int64 // 非 0 时，仅第 failAt 个请求失败一次（用于构造确定性偶发失败）
	chatOK   atomic.Bool  // 为 true 时 /v1/chat/completions 返回合法 chat 响应（覆盖大模型成功路径）
}

// respondFailure 以「声明长度后立即断开」的方式返回连接层失败（客户端读到 EOF，不等待超时）。
func (stub *aiStubServer) respondFailure(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", "1024")
	_, _ = w.Write([]byte(`{"answers":{`))
}

func newAIStubServer(t *testing.T) *aiStubServer {
	t.Helper()
	stub := &aiStubServer{}
	stub.valid.Store(true)
	stub.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := stub.requests.Add(1)
		// 先筛选再读正文：客户端断开时读正文会拿到 EOF，导致请求根本不在桩里计数
		if stub.failing.Load() {
			stub.respondFailure(w)
			return
		}
		if at := stub.failAt.Load(); at > 0 && n == at {
			stub.respondFailure(w)
			return
		}
		if status := stub.status.Load(); status > 0 {
			// 必须先读完请求正文再回复：并发 6 路请求 + 不回包时，客户端会先收到 unexpected EOF（被当作网络失败）
			_, _ = io.Copy(io.Discard, r.Body)
			if stub.dumpBody.Load() {
				stub.dumped.Add(1)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(int(status))
			_, _ = w.Write([]byte(`{"error":{"message":"模型名称无效"}}`))
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		if stub.chatOK.Load() && strings.HasSuffix(r.URL.Path, "/chat/completions") {
			_, _ = w.Write([]byte(`{"model":"deepseek-chat","choices":[{"message":{"role":"assistant","content":"已确认排期，周五 18:00 可以上线。"}}]}`))
			return
		}
		if !stub.valid.Load() {
			_, _ = w.Write([]byte(`{"answers":{},"model":"decision-model"}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"answers": {
				"needs_email_reply": {"type":"noul","noul":0.9},
				"needs_external_portal_action": {"type":"noul","noul":0.05},
				"is_automated_notice": {"type":"noul","noul":0.05},
				"cc_mentions_me": {"type":"noul","noul":0.05},
				"explicitly_asks_me": {"type":"noul","noul":0.9},
				"is_urgent": {"type":"noul","noul":0.4},
				"is_sensitive_hr": {"type":"noul","noul":0.05},
				"intent_kind": {"type":"choice","choice":"reply_needed","confidence":0.9}
			},
			"latency_ms": 12,
			"model": "decision-model"
		}`))
	}))
	t.Cleanup(stub.Close)
	return stub
}

type aiFixture struct {
	svc   *MailService
	store *MailStore
	acc   Account
	stub  *aiStubServer
}

func newAIFixture(t *testing.T, messageCount int) *aiFixture {
	t.Helper()
	stub := newAIStubServer(t)
	fx := newAIFixtureWithStub(t, messageCount, stub)
	return fx
}

// newAIFixtureWithStub 使用给定桩服务搭建测试夹具（便于在测试中途切换决策端点）。
func newAIFixtureWithStub(t *testing.T, messageCount int, stub *aiStubServer) *aiFixture {
	t.Helper()
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	t.Cleanup(func() { store.Close() })

	acc := Account{ID: "acc-breaker", Label: "公司", Email: "me@example.com", DisplayName: "我", Provider: ProviderExchangeEWS, Endpoint: "https://mail.example.com/EWS/Exchange.asmx", AuthMode: "basic"}
	if err := store.UpsertAccount(acc); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}
	inbox := Folder{ID: folderLocalID(acc.ID, "inbox"), AccountID: acc.ID, RemoteID: "inbox", DisplayName: "收件箱", FolderType: "inbox"}
	if err := store.UpsertFolders([]Folder{inbox}); err != nil {
		t.Fatalf("写入文件夹失败：%v", err)
	}
	now := time.Now().UnixMilli()
	msgs := make([]MessageSummary, 0, messageCount)
	for i := 0; i < messageCount; i++ {
		remoteID := "m-" + strconv.Itoa(i)
		msgs = append(msgs, MessageSummary{
			ID:          messageLocalID(acc.ID, remoteID),
			AccountID:   acc.ID,
			FolderID:    inbox.ID,
			RemoteID:    remoteID,
			Subject:     "请确认周五上线排期 " + remoteID,
			SenderName:  "同事",
			SenderEmail: "sender@example.com",
			To:          []EmailAddress{{Name: "我", Email: "me@example.com"}},
			BodyPreview: "请今天内确认发布窗口。",
			ReceivedAt:  now - int64(i)*1000,
		})
	}
	if err := store.UpsertMessageSummaries(msgs); err != nil {
		t.Fatalf("写入邮件失败：%v", err)
	}

	svc := &MailService{
		store:        store,
		creds:        newCredentialStoreWithBackend(newMemorySecretBackend()),
		aiHTTPClient: stub.Client(),
	}
	if _, err := svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:           true,
		DecisionEndpoint:  stub.URL + "/v1/systemone",
		DecisionModel:     "decision-model",
		LLMEndpoint:       stub.URL + "/v1/chat/completions",
		LLMModel:          "deepseek-chat",
		IntranetOnly:      true,
		ReplyTone:         "concise",
		FollowUpHours:     48,
		AutoAnalyzeOnSync: true,
	}); err != nil {
		t.Fatalf("保存 AI 配置失败：%v", err)
	}
	// 单测里把熔断日志吞掉，避免测试输出被日志淹没
	breaker := svc.decisionBreaker(store.GetAIConfig())
	breaker.mu.Lock()
	breaker.logf = func(string, ...any) {}
	breaker.mu.Unlock()
	llmBreaker := svc.llmBreaker(store.GetAIConfig())
	llmBreaker.mu.Lock()
	llmBreaker.logf = func(string, ...any) {}
	llmBreaker.mu.Unlock()
	return &aiFixture{svc: svc, store: store, acc: acc, stub: stub}
}

// clearAIMeta 清空夹具中全部邮件的本地 AI 分类结果，用于验证「重新分类」路径。
func (fx *aiFixture) clearAIMeta(t *testing.T) {
	t.Helper()
	fx.store.mu.Lock()
	defer fx.store.mu.Unlock()
	if _, err := fx.store.db.Exec(`DELETE FROM message_ai_meta`); err != nil {
		t.Fatalf("清空 AI 分类结果失败：%v", err)
	}
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return cond()
}

// ---- 批量早停 ----

func TestAnalyzeMessagesEarlyStopOnConsecutiveNetworkFailures(t *testing.T) {
	fx := newAIFixture(t, 80)
	fx.stub.failing.Store(true)

	start := time.Now()
	res, err := fx.svc.analyzeMessagesSystemOneBounded(context.Background(), fx.acc.ID, nil, false, 2)
	if err == nil {
		t.Fatalf("服务不可达时应返回早停错误，避免前端空转")
	}
	if len(res) != 0 {
		t.Fatalf("服务不可达时不应产出分类结果，实际 %d 条", len(res))
	}
	reqs := fx.stub.requests.Load()
	// 并发 6 + 连续 3 次失败后取消（已分派的少量请求可能随后才被跳过），请求数应远小于 80
	if reqs == 0 || reqs > 10 {
		t.Fatalf("连续网络类失败应早停剩余请求（并发 6 上限），实际请求 %d 次", reqs)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("早停应在批次内立即生效，实际耗时 %s", elapsed)
	}

	// 失败的邮件保持未分类
	unclassified := 0
	list, err := fx.store.ListMessages(MessageListQuery{AccountID: fx.acc.ID, View: "inbox", Limit: 80})
	if err != nil {
		t.Fatalf("读取邮件失败：%v", err)
	}
	ids := make([]string, len(list))
	for i, m := range list {
		ids[i] = m.ID
	}
	metas, _ := fx.store.GetMessageAIMetaMap(ids)
	for _, m := range list {
		if meta, ok := metas[m.ID]; !ok || meta.DecidedAt == 0 {
			unclassified++
		}
	}
	if unclassified != 80 {
		t.Fatalf("早停后失败的邮件应保持未分类，实际未分类 %d 封", unclassified)
	}

	// 熔断状态已记录失败
	if snap := fx.svc.decisionBreaker(fx.store.GetAIConfig()).Snapshot(); snap.FailureStreak == 0 {
		t.Fatalf("服务不可达后应记录熔断失败次数")
	}

	// 服务恢复后（手动重试 = 穿透熔断的显式探测）分类补齐，成功一次即清除熔断
	fx.stub.failing.Store(false)
	fx.stub.requests.Store(0)
	ok, err := fx.svc.AnalyzeMessagesSystemOne(context.Background(), fx.acc.ID, nil, true)
	if err != nil {
		t.Fatalf("服务恢复后应能补分类：%v", err)
	}
	if len(ok) != 80 {
		t.Fatalf("恢复后应补齐全部 80 封，实际 %d 封", len(ok))
	}
	if snap := fx.svc.decisionBreaker(fx.store.GetAIConfig()).Snapshot(); snap.State != breakerClosed || snap.FailureStreak != 0 {
		t.Fatalf("成功一次后熔断应完全复位：%+v", snap)
	}
}

// ---- 熔断期自动触发跳过 ----

func TestAutoDecisionSkippedWhileBreakerOpen(t *testing.T) {
	fx := newAIFixture(t, 3)
	fx.stub.failing.Store(true)

	// 连续两轮自动分流失败（每轮连续失败后早停，一轮只算一次失败）后进入退避
	_, _ = fx.svc.AnalyzeMessagesSystemOne(context.Background(), fx.acc.ID, nil, false)
	_, _ = fx.svc.analyzeMessagesSystemOneBounded(context.Background(), fx.acc.ID, nil, false, 2)
	firstRound := fx.stub.requests.Load()
	if firstRound == 0 {
		t.Fatalf("首轮自动分流应尝试请求决策服务")
	}

	// 仍处于熔断期：自动触发直接跳过，不再发起任何请求
	fx.svc.triggerAutoDecisionAsync(fx.acc.ID)
	fx.svc.triggerAutoDecisionAsync(fx.acc.ID)
	time.Sleep(100 * time.Millisecond)
	if got := fx.stub.requests.Load(); got != firstRound {
		t.Fatalf("熔断期内自动触发不应再请求决策服务，首轮 %d 次，当前 %d 次", firstRound, got)
	}
	if st, _ := fx.svc.GetAIUnavailableState(); !st.Unavailable || st.Scope != AIScopeDecision || st.RetryInSec <= 0 {
		t.Fatalf("熔断期内应对外暴露中性的不可用状态：%+v", st)
	}

	// 手动重试（RetryAIDecision）不受熔断限制：清空熔断后立即再请求；仍然失败则立即重新退避
	fx.stub.requests.Store(0)
	if _, err := fx.svc.RetryAIDecision(context.Background(), fx.acc.ID); err == nil {
		t.Fatalf("手动重试在服务仍不可达时应返回失败")
	}
	if fx.stub.requests.Load() == 0 {
		t.Fatalf("手动重试应显式再请求决策服务")
	}
	if snap := fx.svc.decisionBreaker(fx.store.GetAIConfig()).Snapshot(); snap.State != breakerOpen {
		t.Fatalf("手动重试失败后应重新进入熔断：%+v", snap)
	}

	// 服务恢复 + 退避到期：自动触发放行并恢复正常分流
	fx.stub.failing.Store(false)
	fx.stub.requests.Store(0)
	breaker := fx.svc.decisionBreaker(fx.store.GetAIConfig())
	breaker.mu.Lock()
	breaker.retryAt = time.Now().Add(-time.Second)
	breaker.mu.Unlock()
	// 重置分类结果，验证自动分流真的跑通
	if meta, ok, _ := fx.store.GetMessageAIMeta(messageLocalID(fx.acc.ID, "m-0")); ok && meta.DecidedAt > 0 {
		t.Fatalf("未分类邮件不应存在旧分类")
	}
	fx.svc.triggerAutoDecisionAsync(fx.acc.ID)
	if !waitUntil(t, 5*time.Second, func() bool {
		meta, ok, err := fx.store.GetMessageAIMeta(messageLocalID(fx.acc.ID, "m-0"))
		return err == nil && ok && meta.DecidedAt > 0
	}) {
		t.Fatalf("退避到期且服务恢复后自动分流应正常工作")
	}
	if snap := breaker.Snapshot(); snap.State != breakerClosed || snap.FailureStreak != 0 {
		t.Fatalf("自动分流成功后应恢复正常：%+v", snap)
	}
	if st, _ := fx.svc.GetAIUnavailableState(); st.Unavailable {
		t.Fatalf("恢复后应清除不可用状态：%+v", st)
	}
}

// ---- 手动重试穿透熔断（复审意见 1） ----

func TestRetryAIDecisionBypassesOpenBreaker(t *testing.T) {
	fx := newAIFixture(t, 4)
	breaker := fx.svc.decisionBreaker(fx.store.GetAIConfig())

	// 先制造熔断：服务不可达，一轮内连续失败达到阈值
	fx.stub.failing.Store(true)
	_, _ = fx.svc.AnalyzeMessagesSystemOne(context.Background(), fx.acc.ID, nil, false)
	if snap := breaker.Snapshot(); snap.State != breakerOpen {
		t.Fatalf("服务不可达一轮后应进入熔断：%+v", snap)
	}

	// 熔断期内自动触发被拦截（不发起请求）
	fx.stub.requests.Store(0)
	if _, err := fx.svc.AnalyzeMessagesSystemOne(context.Background(), fx.acc.ID, nil, false); err == nil {
		t.Fatalf("熔断期内自动路径应直接返回不可用提示")
	}
	if fx.stub.requests.Load() != 0 {
		t.Fatalf("熔断期内自动路径不应请求决策服务，实际 %d 次", fx.stub.requests.Load())
	}

	// 手动重试（RetryAIDecision）必须穿透熔断：清空熔断后立即再次请求，服务已恢复则成功并补齐
	fx.stub.failing.Store(false)
	fx.stub.requests.Store(0)
	res, err := fx.svc.RetryAIDecision(context.Background(), fx.acc.ID)
	if err != nil {
		t.Fatalf("手动重试应穿透熔断并成功：%v", err)
	}
	if fx.stub.requests.Load() == 0 {
		t.Fatalf("手动重试应显式请求决策服务")
	}
	if len(res) != 4 {
		t.Fatalf("手动重试应补齐 4 封未分类邮件，实际 %d 封", len(res))
	}
	if snap := breaker.Snapshot(); snap.State != breakerClosed || snap.FailureStreak != 0 {
		t.Fatalf("手动重试成功后应恢复正常：%+v", snap)
	}

	// 熔断期内手动重试仍连不上：清空本地分类结果再验证（保证确实有未分类邮件可重试）
	fx.clearAIMeta(t)
	fx.stub.failing.Store(true)
	fx.stub.requests.Store(0)
	if _, err := fx.svc.RetryAIDecision(context.Background(), fx.acc.ID); err == nil {
		t.Fatalf("服务仍不可达时手动重试应返回失败")
	}
	if fx.stub.requests.Load() == 0 {
		t.Fatalf("熔断期内的手动重试也必须显式请求决策服务")
	}
	if snap := breaker.Snapshot(); snap.State != breakerOpen {
		t.Fatalf("手动重试失败后应保持退避：%+v", snap)
	}
	// 退避期内自动路径再次被拦截（不会因为刚做过手动重试而放开）
	before := fx.stub.requests.Load()
	if _, err := fx.svc.AnalyzeMessagesSystemOne(context.Background(), fx.acc.ID, nil, false); err == nil {
		t.Fatalf("手动重试失败后的自动路径仍应被熔断拦截")
	}
	if fx.stub.requests.Load() != before {
		t.Fatalf("手动重试失败后自动路径不应再请求决策服务")
	}
}

// ---- 并发下无数据竞争（复审意见 2，配合 go test -race 验证） ----

func TestBreakerAccessConcurrentSafe(t *testing.T) {
	fx := newAIFixture(t, 12)
	fx.stub.failing.Store(true)

	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			switch i % 6 {
			case 0:
				_, _ = fx.svc.AnalyzeMessagesSystemOne(context.Background(), fx.acc.ID, nil, i%2 == 0)
			case 1:
				_, _ = fx.svc.GetAIUnavailableState()
			case 2:
				_ = fx.svc.allowLLMCall(fx.svc.currentAIConfig())
				_ = fx.svc.llmBreakerSnapshot()
			case 3:
				_, _ = fx.svc.GetTodayBriefing(context.Background(), fx.acc.ID)
			case 4:
				// 大模型成功路径（ai_llm.go 不再外层无锁判空，统一走持锁的 recordLLMCallSuccess）
				fx.svc.recordLLMCallSuccess()
				_ = fx.svc.llmBreakerSnapshot()
			case 5:
				// 大模型真实调用失败路径：经 recordLLMCallFailure 持锁登记退避
				_ = fx.svc.recordLLMCallFailure(fx.svc.currentAIConfig(), &aiTransportError{msg: "不可达", wrap: context.DeadlineExceeded})
			}
		}(i)
	}
	wg.Wait()
	// 并发读写的最终状态必须自洽：不可用时 scope/retryAt 都不为空
	if st, _ := fx.svc.GetAIUnavailableState(); st.Unavailable {
		if st.Scope == "" || st.RetryAt == 0 {
			t.Fatalf("并发下不可用状态字段不一致：%+v", st)
		}
	}
}

// TestLLMBreakerLazyInitConcurrentSafe 专门覆盖 aiLLMBreaker 尚未创建（nil）时，
// 多路并发首次访问（allowLLMCall / 成功 / 失败 / 快照 / 状态汇总）触发的惰性赋值：
// 修掉 ai_llm.go 外层无锁判空后，所有访问都经持锁访问器，-race 下不应报竞争。
func TestLLMBreakerLazyInitConcurrentSafe(t *testing.T) {
	fx := newAIFixture(t, 4)
	fx.stub.failing.Store(false)
	fx.stub.chatOK.Store(true)

	// 还原「尚未发起过大模型请求」的初始状态
	fx.svc.aiBreakerMu.Lock()
	fx.svc.aiLLMBreaker = nil
	fx.svc.aiLLMKey = ""
	fx.svc.aiBreakerMu.Unlock()

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			switch i % 5 {
			case 0:
				_, _ = fx.svc.DraftWithAI(context.Background(), AIDraftInput{Mode: "expand", Instruction: "确认排期", Subject: "排期", Tone: "concise"})
			case 1:
				_ = fx.svc.allowLLMCall(fx.svc.currentAIConfig())
			case 2:
				fx.svc.recordLLMCallSuccess()
			case 3:
				_ = fx.svc.llmBreakerSnapshot()
				_, _ = fx.svc.GetAIUnavailableState()
			case 4:
				_ = fx.svc.recordLLMCallFailure(fx.svc.currentAIConfig(), &aiTransportError{msg: "读取失败", wrap: context.DeadlineExceeded})
			}
		}(i)
	}
	wg.Wait()

	// 全部请求都已结束：大模型退避器一定已创建且状态自洽
	lb := fx.svc.llmBreaker(fx.svc.currentAIConfig())
	snap := lb.Snapshot()
	if snap.State != breakerClosed && snap.State != breakerOpen {
		t.Fatalf("大模型退避器状态异常：%+v", snap)
	}
	if st, _ := fx.svc.GetAIUnavailableState(); st.Unavailable && st.Scope != AIScopeLLM && st.Scope != AIScopeDecision {
		t.Fatalf("并发下不可用状态 scope 异常：%+v", st)
	}
}

// ---- 连续失败语义：成功打断计数、部分成功不熔断（复审意见 3） ----

func TestEarlyStopCountsConsecutiveFailuresOnly(t *testing.T) {
	fx := newAIFixture(t, 12)
	breaker := fx.svc.decisionBreaker(fx.store.GetAIConfig())

	// 并发批次下请求完成顺序不确定，不能靠请求编号交替来假设「失败不连续」；
	// 先直接验证熔断器语义：偶发失败之间只要有成功打断就清零，不会按累计次数熔断。
	for i := 0; i < 5; i++ {
		breaker.RequestFailed()
		if snap := breaker.Snapshot(); snap.State != breakerClosed || snap.FailureStreak != 1 {
			t.Fatalf("第 %d 次偶发失败不应熔断：%+v", i+1, snap)
		}
		breaker.RecordSuccess()
		if snap := breaker.Snapshot(); snap.State != breakerClosed || snap.FailureStreak != 0 {
			t.Fatalf("成功后应清零连续失败计数：%+v", snap)
		}
	}

	// 批量里只有 1 次偶发失败、其余全部成功：无论并发完成顺序如何，连续失败都不可能达到
	// 熔断阈值（2）或早停阈值（3），全部 12 封都应发起请求，成功分类 11 封。
	fx.stub.failAt.Store(2)
	res, err := fx.svc.AnalyzeMessagesSystemOne(context.Background(), fx.acc.ID, nil, false)
	if err != nil {
		t.Fatalf("偶发失败不应早停：%v", err)
	}
	// 结果 Map 只包含本轮新分类的邮件（其余失败邮件保持未分类）
	if len(res) != 11 {
		t.Fatalf("偶发失败时应完成 11 封新分类，实际 %d 封", len(res))
	}
	if got := fx.stub.requests.Load(); got != 12 {
		t.Fatalf("偶发失败不应早停，应请求满 12 封，实际 %d 次", got)
	}
	// 部分成功即视为服务可达：单次偶发失败最多让连续失败计数为 1，不会达到熔断阈值
	if snap := breaker.Snapshot(); snap.State != breakerClosed || snap.FailureStreak >= autoDecisionBreakerThreshold {
		t.Fatalf("偶发失败不应熔断且连续失败应低于阈值：%+v", snap)
	}

	// 连续失败达到阈值后早停，且熔断计数与熔断状态一致
	fx.stub.failAt.Store(0)
	fx.stub.failing.Store(true)
	fx.stub.requests.Store(0)
	_, err = fx.svc.AnalyzeMessagesSystemOne(context.Background(), fx.acc.ID, nil, true)
	if err == nil {
		t.Fatalf("连续网络失败应早停并返回错误")
	}
	if got := fx.stub.requests.Load(); got == 0 || got >= 12 {
		t.Fatalf("连续网络失败应早停剩余请求（并发 6 上限），不应请求满 12 封，实际请求 %d 次", got)
	}
	if snap := breaker.Snapshot(); snap.State != breakerOpen || snap.FailureStreak < autoDecisionBreakerThreshold {
		t.Fatalf("连续失败应熔断：%+v", snap)
	}
}

// 单次成功立即清零连续失败计数（含批量中途恢复的场景）
func TestBreakerSuccessResetsStreakMidBatch(t *testing.T) {
	fx := newAIFixture(t, 6)
	breaker := fx.svc.decisionBreaker(fx.store.GetAIConfig())
	// 先累计 1 次失败（未到阈值 autoDecisionBreakerThreshold=2，不会熔断）
	breaker.RecordFailure(autoDecisionBreakerThreshold)
	if snap := breaker.Snapshot(); snap.FailureStreak != 1 || snap.State != breakerClosed {
		t.Fatalf("累计 1 次失败不应熔断：%+v", snap)
	}
	// 一次成功即清零
	breaker.RecordSuccess()
	if snap := breaker.Snapshot(); snap.FailureStreak != 0 || snap.State != breakerClosed {
		t.Fatalf("单次成功应立即清零连续失败：%+v", snap)
	}

	// 反例：成功之后的部分失败不会累加历史失败（不会因为「累计」而非「连续」触发熔断）
	fx.stub.failing.Store(true)
	breaker.RecordFailure(autoDecisionBreakerThreshold)
	breaker.RecordFailure(autoDecisionBreakerThreshold)
	if snap := breaker.Snapshot(); snap.State != breakerOpen {
		t.Fatalf("前置条件：连续达到阈值应熔断：%+v", snap)
	}
	breaker.RecordSuccess()
	// 复位后只再失败 1 次（阈值 autoDecisionBreakerThreshold=2），不应熔断——若按累计（3 次）则会被误熔断
	breaker.RecordFailure(autoDecisionBreakerThreshold)
	// 复位后新的连续失败未达阈值，不应熔断，说明统计的是「连续」而不是「累计」
	if snap := breaker.Snapshot(); snap.State != breakerClosed || snap.FailureStreak != 1 {
		t.Fatalf("成功重置后新的连续失败未达阈值不应熔断：%+v", snap)
	}
}

// ---- 测试连接成功后清除熔断（复审意见 4） ----

func TestTestAIConnectionClearsBreaker(t *testing.T) {
	fx := newAIFixture(t, 2)
	breaker := fx.svc.decisionBreaker(fx.store.GetAIConfig())
	breaker.RecordFailure(autoDecisionBreakerThreshold)
	breaker.RecordFailure(autoDecisionBreakerThreshold)
	if snap := breaker.Snapshot(); snap.State != breakerOpen {
		t.Fatalf("前置条件：应已熔断：%+v", snap)
	}

	// 决策模型「测试连接」成功 → 立即解除熔断
	fx.stub.failing.Store(false)
	res, err := fx.svc.TestAIConnection(context.Background(), "decision")
	if err != nil || !res.OK {
		t.Fatalf("测试连接应成功：%+v err=%v", res, err)
	}
	if snap := breaker.Snapshot(); snap.State != breakerClosed || snap.FailureStreak != 0 {
		t.Fatalf("决策模型测试连接成功后应清除熔断：%+v", snap)
	}
	if st, _ := fx.svc.GetAIUnavailableState(); st.Unavailable {
		t.Fatalf("测试成功后不应再提示不可用：%+v", st)
	}

	// 大模型「测试连接」走真实链路：换一个会返回 chat 结果的桩，验证成功即清除退避
	fx.svc.aiBreakerMu.Lock()
	fx.svc.aiHTTPClient = nil // 走桩服务默认客户端前先清掉注入的受保护客户端
	fx.svc.aiGuardedClient = nil
	fx.svc.aiBreakerMu.Unlock()
	chatStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"deepseek-chat","choices":[{"message":{"role":"assistant","content":"连接成功"}}]}`))
	}))
	defer chatStub.Close()
	cfg := fx.svc.currentAIConfig()
	if _, err := fx.svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:           cfg.Enabled,
		DecisionEndpoint:  cfg.DecisionEndpoint,
		DecisionModel:     cfg.DecisionModel,
		LLMEndpoint:       chatStub.URL + "/v1/chat/completions",
		LLMModel:          "deepseek-chat",
		IntranetOnly:      true,
		ReplyTone:         cfg.ReplyTone,
		FollowUpHours:     cfg.FollowUpHours,
		AutoAnalyzeOnSync: true,
	}); err != nil {
		t.Fatalf("保存配置失败：%v", err)
	}
	lb := fx.svc.llmBreaker(fx.svc.currentAIConfig())
	lb.RecordFailure(1)
	if snap := lb.Snapshot(); snap.State != breakerOpen {
		t.Fatalf("前置条件：大模型应处于退避：%+v", snap)
	}
	llmRes, err := fx.svc.TestAIConnection(context.Background(), "llm")
	if err != nil || !llmRes.OK {
		t.Fatalf("大模型测试连接应成功：%+v err=%v", llmRes, err)
	}
	if snap := lb.Snapshot(); snap.State != breakerClosed || snap.FailureStreak != 0 {
		t.Fatalf("大模型测试连接成功后应清除退避：%+v", snap)
	}
}

// ---- 并发单飞 ----

func TestTriggerAutoDecisionSingleFlight(t *testing.T) {
	fx := newAIFixture(t, 2)
	release := make(chan struct{})
	var slowCalls atomic.Int64

	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slowCalls.Add(1)
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"needs_email_reply":{"type":"noul","noul":0.9}},"model":"decision-model"}`))
	}))
	defer gate.Close()
	// 决策端点指向会阻塞的桩服务
	if _, err := fx.svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:           true,
		DecisionEndpoint:  gate.URL + "/v1/systemone",
		DecisionModel:     "decision-model",
		LLMEndpoint:       fx.stub.URL + "/v1/chat/completions",
		LLMModel:          "deepseek-chat",
		IntranetOnly:      true,
		ReplyTone:         "concise",
		FollowUpHours:     48,
		AutoAnalyzeOnSync: true,
	}); err != nil {
		t.Fatalf("保存 AI 配置失败：%v", err)
	}

	// 同时触发 10 次（模拟同步 + 轮询 + push + IDLE 并发）
	for i := 0; i < 10; i++ {
		fx.svc.triggerAutoDecisionAsync(fx.acc.ID)
	}
	if !waitUntil(t, 3*time.Second, func() bool { return slowCalls.Load() > 0 }) {
		close(release)
		t.Fatalf("首个自动分流任务应发起请求")
	}
	time.Sleep(100 * time.Millisecond)
	// 单飞：其余触发被合并，绝不影响已执行的任务被重复覆盖
	if _, busy := func() (struct{}, bool) {
		ok := fx.svc.autoDecisionMu.TryLock()
		if ok {
			fx.svc.autoDecisionMu.Unlock()
		}
		return struct{}{}, !ok
	}(); !busy {
		close(release)
		t.Fatalf("第一个自动分流任务应仍在执行中（单飞锁被持有）")
	}
	close(release)
	if !waitUntil(t, 5*time.Second, func() bool {
		ok := fx.svc.autoDecisionMu.TryLock()
		if ok {
			fx.svc.autoDecisionMu.Unlock()
		}
		return ok
	}) {
		t.Fatalf("自动分流任务应在请求完成后释放单飞锁")
	}
	// 每封邮件最多只被一个在飞任务请求一次（2 封 × 1 个任务 = 2 次），重复触发已被合并
	if got := slowCalls.Load(); got > 2 {
		t.Fatalf("并发重复触发应被单飞合并，实际请求 %d 次", got)
	}
}

// ---- 非网络类失败不熔断 ----

func TestDecisionBreakerIgnoresAuthAndConfigErrors(t *testing.T) {
	fx := newAIFixture(t, 3)

	// 401（鉴权/Key 错误）：不熔断，改好配置后下一次同步立即可用
	fx.stub.failing.Store(false)
	fx.stub.status.Store(http.StatusUnauthorized)
	fx.stub.dumpBody.Store(true) // 读掉请求正文，避免客户端在写请求体时提前断开被当成网络失败
	_, _ = fx.svc.AnalyzeMessagesSystemOne(context.Background(), fx.acc.ID, nil, false)
	if snap := fx.svc.decisionBreaker(fx.store.GetAIConfig()).Snapshot(); snap.State != breakerClosed || snap.FailureStreak != 0 {
		t.Fatalf("鉴权类错误不应熔断：%+v", snap)
	}
	// 鉴权错误多次也不熔断
	_, _ = fx.svc.AnalyzeMessagesSystemOne(context.Background(), fx.acc.ID, nil, false)
	_, _ = fx.svc.AnalyzeMessagesSystemOne(context.Background(), fx.acc.ID, nil, false)
	if snap := fx.svc.decisionBreaker(fx.store.GetAIConfig()).Snapshot(); snap.State != breakerClosed {
		t.Fatalf("鉴权类错误反复出现也不应熔断：%+v", snap)
	}
	if st, _ := fx.svc.GetAIUnavailableState(); st.Unavailable {
		t.Fatalf("鉴权错误不属于「服务暂不可用」，不应提示熔断：%+v", st)
	}

	// 5xx（服务端瞬时故障）：计入熔断（一轮内 3 封连续失败即达到连续失败阈值）。
	// 前一轮已把全部邮件分流完，这里手动重算，确保确实再次请求服务。
	fx.stub.status.Store(http.StatusBadGateway)
	fx.stub.requests.Store(0)
	_, _ = fx.svc.AnalyzeMessagesSystemOne(context.Background(), fx.acc.ID, nil, true)
	snap := fx.svc.decisionBreaker(fx.store.GetAIConfig()).Snapshot()
	if fx.stub.requests.Load() == 0 {
		t.Fatalf("手动重算应再次请求决策服务")
	}
	if snap.State != breakerOpen {
		t.Fatalf("网关 5xx 连续失败应计入熔断：%+v", snap)
	}
	if st, _ := fx.svc.GetAIUnavailableState(); !st.Unavailable || st.Scope != AIScopeDecision {
		t.Fatalf("熔断后应对外暴露决策服务不可用状态：%+v", st)
	}

	// 保存配置（例如用户改了服务地址）应立即清空熔断状态
	fx.stub.failing.Store(false)
	fx.stub.status.Store(0)
	fx.stub.dumpBody.Store(false)
	cfg, _ := fx.svc.GetAIConfig()
	if _, err := fx.svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:           cfg.Enabled,
		DecisionEndpoint:  cfg.DecisionEndpoint,
		DecisionModel:     cfg.DecisionModel,
		LLMEndpoint:       cfg.LLMEndpoint,
		LLMModel:          cfg.LLMModel,
		IntranetOnly:      cfg.IntranetOnly,
		ReplyTone:         cfg.ReplyTone,
		FollowUpHours:     cfg.FollowUpHours,
		AutoAnalyzeOnSync: true,
	}); err != nil {
		t.Fatalf("保存配置失败：%v", err)
	}
	if snap := fx.svc.decisionBreaker(fx.store.GetAIConfig()).Snapshot(); snap.State != breakerClosed || snap.FailureStreak != 0 {
		t.Fatalf("保存配置后应清空熔断状态：%+v", snap)
	}
	if st, _ := fx.svc.GetAIUnavailableState(); st.Unavailable {
		t.Fatalf("保存配置后应清除不可用状态：%+v", st)
	}
}

// ---- 失败提示中性化 ----

func TestAICallFailureClassifiesNetworkErrors(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	if !isDecisionServiceUnavailable(&aiTransportError{msg: "连接失败", wrap: refused}, nil) {
		t.Fatalf("连接拒绝应判定为服务不可用")
	}
	timeout := &aiTransportError{msg: "读取超时", wrap: context.DeadlineExceeded}
	if !isDecisionServiceUnavailable(timeout, nil) {
		t.Fatalf("超时应判定为服务不可用")
	}
	if isDecisionServiceUnavailable(errors.New("已开启「仅限本机与内网」，已拦截公网域名（ai.example.com）"), nil) {
		t.Fatalf("本地隔离拦截属于配置问题，不应计为服务不可用")
	}

	fail := newAICallFailure(AIModelDecision, &aiTransportError{msg: "无法连接", wrap: refused}, nil, nil)
	msg := fail.err.Error()
	if !strings.Contains(msg, "邮件智能分类服务暂时无法连接") || strings.Contains(msg, "connection refused") || strings.Contains(msg, "dial") {
		t.Fatalf("网络不可达应折叠为中性提示且不泄露底层细节，实际：%s", msg)
	}

	se := &aiServiceError{status: http.StatusUnauthorized, kind: AIModelDecision, detail: "invalid api key"}
	if got := newAICallFailure(AIModelDecision, se, nil, nil).err.Error(); !strings.Contains(got, "HTTP 401") {
		t.Fatalf("鉴权错误应保留可排查的状态码，实际：%s", got)
	}
}

// ---- System 2 轻量退避 ----

func TestLLMBackoffAfterUnreachable(t *testing.T) {
	fx := newAIFixture(t, 1)
	// 让大模型地址指向一个已关闭的端口，模拟「阅读与写信助手」不可达
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closed.URL
	closed.Close()
	cfg, _ := fx.svc.GetAIConfig()
	if _, err := fx.svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:           true,
		DecisionEndpoint:  cfg.DecisionEndpoint,
		DecisionModel:     cfg.DecisionModel,
		LLMEndpoint:       closedURL + "/v1/chat/completions",
		LLMModel:          "deepseek-chat",
		IntranetOnly:      true,
		ReplyTone:         "concise",
		FollowUpHours:     48,
		AutoAnalyzeOnSync: true,
	}); err != nil {
		t.Fatalf("保存配置失败：%v", err)
	}

	if _, err := fx.svc.DraftWithAI(context.Background(), AIDraftInput{Mode: "expand", Instruction: "确认排期", Subject: "排期"}); err == nil {
		t.Fatalf("服务不可达时应返回错误")
	} else if !strings.Contains(err.Error(), "暂时无法连接") {
		t.Fatalf("连接失败应折叠为中性提示，实际：%s", err.Error())
	}
	if snap := fx.svc.llmBreakerSnapshot(); snap.State != breakerOpen {
		t.Fatalf("连续连接失败后大模型应进入短退避：%+v", snap)
	}
	// 退避期内不再阻塞等待：立即返回中性提示
	start := time.Now()
	if _, err := fx.svc.DraftWithAI(context.Background(), AIDraftInput{Mode: "expand", Instruction: "确认排期", Subject: "排期"}); err == nil {
		t.Fatalf("退避期内仍应返回错误")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("退避期内应直接返回而不是再次等待超时，实际耗时 %s", elapsed)
	}

	// 恢复后成功一次即清除退避
	cfg, _ = fx.svc.GetAIConfig()
	if _, err := fx.svc.SaveAIConfig(SaveAIConfigInput{
		Enabled:           true,
		DecisionEndpoint:  cfg.DecisionEndpoint,
		DecisionModel:     cfg.DecisionModel,
		LLMEndpoint:       fx.stub.URL + "/v1/chat/completions",
		LLMModel:          "deepseek-chat",
		IntranetOnly:      true,
		ReplyTone:         "concise",
		FollowUpHours:     48,
		AutoAnalyzeOnSync: true,
	}); err != nil {
		t.Fatalf("保存配置失败：%v", err)
	}
	if snap := fx.svc.llmBreakerSnapshot(); snap.State != breakerClosed {
		t.Fatalf("保存配置后应清空大模型退避：%+v", snap)
	}
}

// ---- 今日聚焦对外状态 ----

func TestTodayBriefingExposesUnavailableState(t *testing.T) {
	fx := newAIFixture(t, 4)
	fx.stub.failing.Store(true)
	// 连续两轮失败后进入熔断（一轮只算一次失败）
	for i := 0; i < 2; i++ {
		_, _ = fx.svc.AnalyzeMessagesSystemOne(context.Background(), fx.acc.ID, nil, false)
	}

	briefing, err := fx.svc.GetTodayBriefing(context.Background(), fx.acc.ID)
	if err != nil {
		t.Fatalf("获取今日聚焦失败：%v", err)
	}
	if briefing.AIUnavailable == nil || !briefing.AIUnavailable.Unavailable || briefing.AIUnavailable.Scope != AIScopeDecision {
		t.Fatalf("熔断期今日聚焦应带中性不可用状态：%+v", briefing.AIUnavailable)
	}
	raw, _ := json.Marshal(briefing.AIUnavailable)
	if strings.Contains(string(raw), "127.0.0.1") || strings.Contains(string(raw), "connection") {
		t.Fatalf("对外状态不得包含地址或底层错误：%s", raw)
	}
}
