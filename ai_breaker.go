package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/egoist/mygo"
)

// Issue #41：决策模型不可达时的熔断与退避。
//
// 自动分流入口（SyncAccount / 后台轮询 / EAS push / IMAP IDLE）每次都会调用 AnalyzeMessagesSystemOne；
// 决策服务（常见为企业内网网关）不可达时若不做失败记忆，每次同步都会再打一批必然超时的请求，
// 网关侧表现为持续重试风暴。这里为决策服务维护一个熔断器：
//   - 连续失败（超时 / 连接拒绝 / 网络不可达 / DNS 失败 / 网关 5xx/429 等）达到阈值后进入熔断；
//   - 熔断期间自动触发直接跳过，不再发起任何请求；
//   - 退避按 30s → 1m → 2m → 5m 递增并封顶 15m，每次退避到期后的首次自动尝试作为探测，成功即恢复；
//   - 手动（设置页测试连接、今日聚焦智能分类）始终可显式重试并重置熔断状态。
//
// 另外对 System 2（阅读与写信助手）只做连接类失败的轻量退避：没人手动点击时它不会自动重试，
// 因此不需要复杂熔断，只需在连续无法连接时减少无谓的 45s 超时等待，恢复连接后自动清除。

var decisionBreakerBackoffs = []time.Duration{
	30 * time.Second,
	time.Minute,
	2 * time.Minute,
	5 * time.Minute,
	15 * time.Minute, // 上限
}

// breakerClosed / breakerOpen 是熔断器的两个状态（熔断期内不发起请求，退避到期后的下一次自动尝试即为探测）。
const (
	breakerClosed = "closed"
	breakerOpen   = "open"
)

// nextBreakerBackoff 返回第 failureStreak 次连续失败后的退避时长（streak 从 1 开始）。
func nextBreakerBackoff(streak int) time.Duration {
	if streak < 1 {
		streak = 1
	}
	if streak > len(decisionBreakerBackoffs) {
		return decisionBreakerBackoffs[len(decisionBreakerBackoffs)-1]
	}
	return decisionBreakerBackoffs[streak-1]
}

// AIUnavailableScope 表示熔断/退避作用于哪一类服务。
type AIUnavailableScope string

const (
	AIScopeDecision AIUnavailableScope = "decision" // 邮件智能分类（System 1 决策模型）
	AIScopeLLM      AIUnavailableScope = "llm"      // 阅读与写信助手（System 2 大模型）
)

// AIUnavailableState 是暴露给前端的「AI 服务暂不可用」中性状态（不含任何地址、凭据或原始错误）。
type AIUnavailableState struct {
	Unavailable   bool               `json:"unavailable"`
	Scope         AIUnavailableScope `json:"scope,omitempty"`
	FailureStreak int                `json:"failureStreak,omitempty"`
	RetryAt       int64              `json:"retryAt,omitempty"`    // 毫秒时间戳；0 表示可立即重试
	RetryInSec    int                `json:"retryInSec,omitempty"` // 距下次自动重试的剩余秒数（向上取整）
}

// BreakerSnapshot 返回熔断器的只读状态副本（供测试与内部判断使用）。
type BreakerSnapshot struct {
	State         string
	FailureStreak int // 按请求发出顺序统计的「末尾连续失败次数」
	RetryAt       time.Time
}

// aiBreaker 是决策服务的熔断器（只在日志中使用熔断状态与失败次数，绝不记录地址、凭据或响应体）。
//
// 批量分流是并发执行的，因此把「失败登记 + 成功恢复 + 重置」全部放进同一把互斥锁串行处理：
// 结果一到就立即更新连续失败计数，任一成功立即清空失败记忆。
// 这样并发下不会出现「成功与失败互相覆盖」，更不会把已经整批成功的服务误判为仍不可用。
type aiBreaker struct {
	mu        sync.Mutex
	now       func() time.Time
	streak    int       // 连续失败次数（任一成功立即清零）
	open      bool      // 是否处于退避期
	retryAt   time.Time // 允许下一次自动尝试（或探测）的时间点
	lastLogAt time.Time // 最近一次输出打开/延长熔断日志的时间，防止刷屏
	logf      func(format string, args ...any)
}

func newAIBreaker() *aiBreaker {
	return &aiBreaker{now: time.Now, logf: log.Printf}
}

// closeLocked 关闭熔断并清空失败记忆（调用方持有 b.mu），返回之前是否处于退避期。
func (b *aiBreaker) closeLocked() bool {
	wasOpen := b.open
	b.open = false
	b.streak = 0
	b.retryAt = time.Time{}
	b.lastLogAt = time.Time{}
	return wasOpen
}

// openLocked 按当前连续失败次数打开熔断并设置退避（调用方持有 b.mu），返回本次退避时长。
func (b *aiBreaker) openLocked(threshold int) time.Duration {
	// 第 threshold 次连续失败 = 第 1 档退避（30s），之后每多一次失败延长一档
	backoff := nextBreakerBackoff(max(b.streak-threshold+1, 1))
	b.open = true
	b.retryAt = b.now().Add(backoff)
	return backoff
}

// RecordSuccess 记录一次成功：成功一次即清除熔断状态并清空失败记忆。
func (b *aiBreaker) RecordSuccess() {
	if b == nil {
		return
	}
	b.mu.Lock()
	wasOpen := b.closeLocked()
	b.mu.Unlock()
	if wasOpen && b.logf != nil {
		b.logf("ai breaker: 连接已恢复，熔断已解除")
	}
}

// RecordFailure 记录一次失败：达到阈值后进入熔断，并按连续失败次数指数退避。
// 返回 true 表示本次失败触发了新的熔断（首次进入或退避被延长），用于去重日志。
func (b *aiBreaker) RecordFailure(threshold int) bool {
	if b == nil {
		return false
	}
	if threshold < 1 {
		threshold = 1
	}
	b.mu.Lock()
	b.streak++
	if b.streak < threshold {
		b.mu.Unlock()
		return false
	}
	backoff := b.openLocked(threshold)
	shouldLog, streak := b.markLogLocked()
	b.mu.Unlock()
	if shouldLog && b.logf != nil {
		b.logf("ai breaker: 连续失败 %d 次，已暂停自动重试 %s 后再次尝试", streak, backoff)
	}
	return true
}

// markLogLocked 判断是否需要输出熔断日志（同一窗口内最多 10 分钟一条，避免同步/推送频繁触发时刷屏）。
func (b *aiBreaker) markLogLocked() (bool, int) {
	shouldLog := b.lastLogAt.IsZero() || b.now().Sub(b.lastLogAt) >= 10*time.Minute
	if shouldLog {
		b.lastLogAt = b.now()
	}
	return shouldLog, b.streak
}

// RequestFailed 并发批次中一次请求失败（调用方在请求返回时立即调用，线程安全）。
// 连续失败次数达到阈值即进入 / 延长熔断；同一退避窗口内的日志限频。
func (b *aiBreaker) RequestFailed() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.streak++
	if b.streak < autoDecisionBreakerThreshold {
		b.mu.Unlock()
		return
	}
	backoff := b.openLocked(autoDecisionBreakerThreshold)
	shouldLog, streak := b.markLogLocked()
	b.mu.Unlock()
	if shouldLog && b.logf != nil {
		b.logf("ai breaker: 连续失败 %d 次，已暂停自动重试 %s 后再次尝试", streak, backoff)
	}
}

// BatchFailed 整轮批量没有任何成功时记一次失败（含熔断后仍放开的手动批次）：
// 连续失败直接推进到阈值，保证「刚刚整批都连不上」时立即退避，而不是继续自动重试。
func (b *aiBreaker) BatchFailed() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.streak++
	if b.streak < autoDecisionBreakerThreshold {
		b.streak = autoDecisionBreakerThreshold
		b.mu.Unlock()
		return
	}
	backoff := b.openLocked(autoDecisionBreakerThreshold)
	shouldLog, streak := b.markLogLocked()
	b.mu.Unlock()
	if shouldLog && b.logf != nil {
		b.logf("ai breaker: 连续失败 %d 次，已暂停自动重试 %s 后再次尝试", streak, backoff)
	}
}

// AllowAuto 判断当前是否允许发起请求：未熔断时放行；熔断期内只有退避到期后的首次尝试作为探测放行。
func (b *aiBreaker) AllowAuto() bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.open {
		return true
	}
	return !b.now().Before(b.retryAt)
}

// Reset 手动重试：清空失败记忆与熔断状态，立即允许下一次请求。
func (b *aiBreaker) Reset() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.open = false
	b.streak = 0
	b.retryAt = time.Time{}
	b.lastLogAt = time.Time{}
	b.mu.Unlock()
}

// Snapshot 返回熔断器的只读快照。
func (b *aiBreaker) Snapshot() BreakerSnapshot {
	if b == nil {
		return BreakerSnapshot{State: breakerClosed}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	snap := BreakerSnapshot{State: breakerClosed, FailureStreak: b.streak}
	if b.open {
		snap.State = breakerOpen
		snap.RetryAt = b.retryAt
	}
	return snap
}

// ---- 进程内关联：故障状态与当前 AI 配置对应 ----

// breakerNow 返回对外展示用的当前时间（熔断器内部的时间判定使用各自注入的 now，便于测试）。
func (s *MailService) breakerNow() time.Time {
	return time.Now()
}

// breakerConfigFingerprint 标识故障状态对应的决策服务配置：地址或模型变化后旧故障状态不再适用。
func breakerConfigFingerprint(cfg AIConfig) string {
	return cfg.DecisionEndpoint + "|" + cfg.DecisionModel
}

// ensureBreakerFor 在决策端点被修改后丢弃旧的故障状态（换了地址就该立即重试）。
// 调用方需已持有 aiBreakerMu。
func (s *MailService) ensureBreakerFor(cfg AIConfig) {
	fp := breakerConfigFingerprint(cfg)
	if s.aiBreaker != nil && s.aiBreakerKey != "" && s.aiBreakerKey != fp {
		s.aiBreaker.Reset()
	}
	s.aiBreakerKey = fp
}

func (s *MailService) breakerLocked(cfg AIConfig) *aiBreaker {
	s.aiBreakerMu.Lock()
	defer s.aiBreakerMu.Unlock()
	s.ensureBreakerFor(cfg)
	if s.aiBreaker == nil {
		s.aiBreaker = newAIBreaker()
	}
	return s.aiBreaker
}

// decisionBreaker 返回当前配置对应的决策服务熔断器。
func (s *MailService) decisionBreaker(cfg AIConfig) *aiBreaker {
	return s.breakerLocked(cfg)
}

// ---- 归纳失败原因 ----

// isTransientNetworkErr 判断是否为网络连通类错误（超时 / 连接拒绝 / 不可达 / DNS 失败 / 连接被重置 / 响应被截断）。
func isTransientNetworkErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var opErr *net.OpError
	return errors.As(err, &opErr)
}

// isDecisionServiceUnavailable 判断一次决策模型调用失败是否应计入熔断：
// 连接超时/拒绝/不可达、网关 5xx、429（限流）与 408（请求超时）等瞬时故障计入；
// 本地配置或鉴权错误（如 400/401/403/404）不熔断，以便用户改完配置后下一次同步即可生效。
func isDecisionServiceUnavailable(callErr, innerErr error) bool {
	if callErr == nil {
		return false
	}
	var hc *aiTransportError
	if errors.As(callErr, &hc) {
		// HTTP 层失败：拨号/读取失败都属于瞬时故障；纯内网隔离拦截等本地策略错误不算服务不可用
		return isTransientNetworkErr(hc.Unwrap())
	}
	var se *aiServiceError
	if errors.As(callErr, &se) {
		return se.status >= 500 || se.status == http.StatusTooManyRequests || se.status == http.StatusRequestTimeout
	}
	if innerErr != nil {
		return isTransientNetworkErr(innerErr)
	}
	return isTransientNetworkErr(callErr)
}

// aiTransportError 标记 HTTP 层失败（连接不可达、读取响应失败），并通过 Unwrap 保留原始错误。
type aiTransportError struct {
	msg  string
	wrap error
}

func (e *aiTransportError) Error() string { return e.msg }
func (e *aiTransportError) Unwrap() error { return e.wrap }

// aiServiceError 标记服务端返回的非 2xx 状态码（消息只保留状态码与简短原因，便于用户排查配置）。
type aiServiceError struct {
	status int
	kind   AIModelKind
	detail string
}

func (e *aiServiceError) Error() string {
	label := aiModelLabel(e.kind)
	if e.detail != "" {
		return fmt.Sprintf("「%s」服务返回错误（HTTP %d）：%s", label, e.status, e.detail)
	}
	return fmt.Sprintf("「%s」服务返回异常状态（HTTP %d）", label, e.status)
}

// aiCallFailure 是一次模型调用的失败摘要：只用它决定熔断与日志，不把原始错误拼进批量结果。
type aiCallFailure struct {
	unavailable bool // 是否属于「服务暂不可用」（计入熔断/退避）
	err         error
}

// newAICallFailure 归纳模型调用失败。
func newAICallFailure(kind AIModelKind, callErr, innerErr, guardErr error) aiCallFailure {
	if callErr == nil {
		return aiCallFailure{}
	}
	return aiCallFailure{
		unavailable: isDecisionServiceUnavailable(callErr, innerErr),
		err:         aiFailureMessage(kind, callErr, guardErr),
	}
}

// aiFailureMessage 生成面向用户的失败提示；纯网络不可达统一显示为中性的一句提示，
// 而不是把 dial tcp / connection refused 等底层细节逐封展示给用户。
func aiFailureMessage(kind AIModelKind, callErr, guardErr error) error {
	label := aiModelLabel(kind)
	if guardErr != nil {
		return guardErr
	}
	var se *aiServiceError
	if errors.As(callErr, &se) {
		return errors.New(se.Error())
	}
	var fe *aiTransportError
	if errors.As(callErr, &fe) {
		if isTransientNetworkErr(fe.Unwrap()) {
			return errors.New(aiUnavailableMessage(kind))
		}
		return errors.New(fe.Error())
	}
	return errors.New(fmt.Sprintf("「%s」请求失败，请稍后重试", label))
}

// aiUnavailableMessage 是服务暂不可用时的中性提示（不包含地址、凭据或底层网络细节）。
func aiUnavailableMessage(kind AIModelKind) string {
	switch kind {
	case AIModelDecision:
		return "邮件智能分类服务暂时无法连接，已暂停自动重试，稍后自动恢复"
	default:
		return "AI 助手暂时无法连接，请稍后重试"
	}
}

// ---- 暴露给前端的聚合状态 ----

// autoDecisionGate 判断自动触发是否应被跳过；被跳过时返回当前的中性不可用状态。
func (s *MailService) autoDecisionGate(cfg AIConfig) (allow bool, blocker *AIUnavailableState) {
	if s.decisionBreaker(cfg).AllowAuto() {
		return true, nil
	}
	st := s.unavailableState(cfg)
	return false, st
}

// unavailableState 汇总当前 AI 服务可用性；决策服务熔断优先（它阻塞自动分流），其次是大模型退避。
func (s *MailService) unavailableState(cfg AIConfig) *AIUnavailableState {
	if !cfg.Enabled {
		return nil
	}
	if snap := s.decisionBreaker(cfg).Snapshot(); snap.State == breakerOpen {
		return stateFromBreaker(AIScopeDecision, snap, s.breakerNow())
	}
	if snap := s.llmBreakerSnapshot(); snap.State == breakerOpen {
		return stateFromBreaker(AIScopeLLM, snap, s.breakerNow())
	}
	return nil
}

func stateFromBreaker(scope AIUnavailableScope, snap BreakerSnapshot, now time.Time) *AIUnavailableState {
	st := &AIUnavailableState{Unavailable: true, Scope: scope, FailureStreak: snap.FailureStreak}
	if !snap.RetryAt.IsZero() {
		st.RetryAt = snap.RetryAt.UnixMilli()
		remain := snap.RetryAt.Sub(now)
		if remain < 0 {
			remain = 0
		}
		// 向上取整到秒，避免「1 秒」反复显示为 0 秒却仍不可重试
		st.RetryInSec = int((remain + time.Second - 1) / time.Second)
	}
	return st
}

// currentAIConfig 读取当前 AI 配置；读不到时返回默认配置（仅用于熔断状态判定，不影响真实请求）。
func (s *MailService) currentAIConfig() AIConfig {
	store, err := s.ensureStore()
	if err != nil {
		return defaultAIConfig()
	}
	return store.GetAIConfig()
}

// currentUnavailableState 按当前配置读取 AI 服务可用性状态。
func (s *MailService) currentUnavailableState() *AIUnavailableState {
	return s.unavailableState(s.currentAIConfig())
}

// ---- System 2（大模型）的轻量连接退避 ----

// llmBreakerCurrent 在持锁状态下返回大模型退避器（可能为 nil，表示尚未发起过请求）。
func (s *MailService) llmBreakerCurrent() *aiBreaker {
	s.aiBreakerMu.Lock()
	defer s.aiBreakerMu.Unlock()
	return s.aiLLMBreaker
}

// llmBreakerSnapshot 返回大模型退避状态。
func (s *MailService) llmBreakerSnapshot() BreakerSnapshot {
	b := s.llmBreakerCurrent()
	if b == nil {
		return BreakerSnapshot{State: breakerClosed}
	}
	return b.Snapshot()
}

// allowLLMCall 判断是否允许发起大模型请求：连续连接失败后进入短退避，退避期内直接返回中性提示，
// 避免每次打开邮件都白等 45 秒超时。手动「测试连接」不经过此判断，成功一次即恢复。
func (s *MailService) allowLLMCall(cfg AIConfig) error {
	// 统一经 llmBreaker() 取值：它内部持锁并负责惰性创建与地址变更后的失效
	if s.llmBreaker(cfg).AllowAuto() {
		return nil
	}
	return errors.New(aiUnavailableMessage(AIModelLLM))
}

// recordLLMCallFailure 在连接类失败时计入退避；返回的错误已转换为中性提示（鉴权/配置错误原样保留原因）。
func (s *MailService) recordLLMCallFailure(cfg AIConfig, callErr error) error {
	fail := newAICallFailure(AIModelLLM, callErr, nil, nil)
	if fail.unavailable {
		if s.llmBreaker(cfg).RecordFailure(1) {
			s.emitAIUnavailableState()
		}
	}
	return fail.err
}

// llmBreaker 返回大模型退避器，地址变化时自动失效旧状态。
func (s *MailService) llmBreaker(cfg AIConfig) *aiBreaker {
	s.aiBreakerMu.Lock()
	defer s.aiBreakerMu.Unlock()
	if s.aiLLMBreaker != nil && s.aiLLMKey != "" && s.aiLLMKey != cfg.LLMEndpoint {
		s.aiLLMBreaker.Reset()
	}
	s.aiLLMKey = cfg.LLMEndpoint
	if s.aiLLMBreaker == nil {
		s.aiLLMBreaker = newAIBreaker()
	}
	return s.aiLLMBreaker
}

// resetAIBreakers 清空全部熔断状态（AI 配置保存后调用：用户刚改过配置，应允许立即重试）。
func (s *MailService) resetAIBreakers() {
	s.aiBreakerMu.Lock()
	defer s.aiBreakerMu.Unlock()
	if s.aiBreaker != nil {
		s.aiBreaker.Reset()
	}
	if s.aiLLMBreaker != nil {
		s.aiLLMBreaker.Reset()
	}
}

// ---- 可用性状态向 UI 广播 ----

// AIUnavailableChanged 在「AI 服务暂不可用 / 已恢复」状态翻转时通知前端刷新中性提示（设置页与今日聚焦共用）。
var AIUnavailableChanged = mygo.NewEvent[*AIUnavailableState]("ai:unavailable")

// emitAIUnavailableState 在状态翻转（正常 ↔ 不可用或不可用服务切换）时广播一次，其余情况静默，避免每次同步刷 UI。
func (s *MailService) emitAIUnavailableState() {
	st := s.currentUnavailableState()
	scope := ""
	if st != nil {
		scope = string(st.Scope)
	}
	s.aiBreakerMu.Lock()
	changed := s.autoUnavailable != (st != nil) || s.autoUnavailableScope != scope
	s.autoUnavailable = st != nil
	s.autoUnavailableScope = scope
	s.aiBreakerMu.Unlock()
	if changed {
		_ = AIUnavailableChanged.Broadcast(st)
	}
}

// GetAIUnavailableState 返回当前 AI 服务可用性（供设置页 / 今日聚焦渲染中性提示与手动重试入口）。
func (s *MailService) GetAIUnavailableState() (AIUnavailableState, error) {
	if st := s.currentUnavailableState(); st != nil {
		return *st, nil
	}
	return AIUnavailableState{}, nil
}

// RetryAIDecision 手动重试：先重置熔断与失败记忆，再以手动模式（穿透熔断）对最近 80 封未分类收件箱邮件重新分流。
func (s *MailService) RetryAIDecision(ctx context.Context, accountID string) (map[string]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.decisionBreaker(s.currentAIConfig()).Reset()
	res, err := s.AnalyzeMessagesSystemOne(ctx, accountID, nil, true)
	s.emitAIUnavailableState()
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, errors.New("重试已被取消，请稍后再试")
		}
		return nil, fmt.Errorf("重新连接「邮件智能分类」服务失败：%s", aiUnavailableMessage(AIModelDecision))
	}
	out := make(map[string]string, len(res))
	for id, meta := range res {
		out[id] = meta.IntentLabel
	}
	if len(res) > 0 {
		_ = MailUpdated.Broadcast("ai-decision")
	}
	return out, nil
}

// recordLLMCallSuccess 大模型请求成功一次即清除退避状态（仅当之前确实退避过时广播恢复）。
func (s *MailService) recordLLMCallSuccess() {
	lb := s.llmBreakerCurrent()
	if lb == nil || lb.Snapshot().State != breakerOpen {
		return
	}
	lb.RecordSuccess()
	s.emitAIUnavailableState()
}
