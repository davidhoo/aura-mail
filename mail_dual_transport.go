package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	ewsProbeTimeout = 3 * time.Second
	easFallbackTTL  = 60 * time.Second
)

// ewsFallbackState 记录单个双通道账号的实时网络路由状态（纯内存，不落盘）。
type ewsFallbackState struct {
	useEASUntil     time.Time
	activeTransport string // "ews" | "eas"
}

func (s *MailService) getTransportState(accountID string) (active string, useEAS bool) {
	s.transportMu.RLock()
	defer s.transportMu.RUnlock()
	if s.transportState == nil {
		return "", false
	}
	st, ok := s.transportState[accountID]
	if !ok || st == nil {
		return "", false
	}
	return st.activeTransport, time.Now().Before(st.useEASUntil)
}

func (s *MailService) markTransportActive(accountID, transport string, fallbackTTL time.Duration) {
	s.transportMu.Lock()
	defer s.transportMu.Unlock()
	if s.transportState == nil {
		s.transportState = make(map[string]*ewsFallbackState)
	}
	st, ok := s.transportState[accountID]
	if !ok || st == nil {
		st = &ewsFallbackState{}
		s.transportState[accountID] = st
	}
	st.activeTransport = transport
	if transport == "eas" && fallbackTTL > 0 {
		st.useEASUntil = time.Now().Add(fallbackTTL)
	} else if transport == "ews" {
		st.useEASUntil = time.Time{}
	}
}

func (s *MailService) clearTransportState(accountID string) {
	s.transportMu.Lock()
	defer s.transportMu.Unlock()
	delete(s.transportState, accountID)
}

// isNetworkUnreachableError 判断错误是否属于内网不可达 / DNS 失败 / 连接超时，严格排除 401/403 鉴权与协议业务错误。
func isNetworkUnreachableError(err error) bool {
	if err == nil {
		return false
	}
	// 已收到 EWS HTTP/SOAP 明确响应，不属于网络不可达（由服务端错误回退逻辑单独处理）
	if asEWSRequestError(err) != nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	// 明确排除 HTTP 401/403 鉴权或密码错误，避免账号锁死
	if strings.Contains(msg, "401") || strings.Contains(msg, "403") || strings.Contains(msg, "认证") || strings.Contains(msg, "密码") || strings.Contains(msg, "unauthorized") {
		return false
	}
	for _, kw := range []string{
		"no such host",
		"connection refused",
		"i/o timeout",
		"deadline exceeded",
		"network is unreachable",
		"no route to host",
		"host is down",
		"dial tcp",
		"tls handshake timeout",
		"connection reset by peer",
		"eof",
	} {
		if strings.Contains(msg, kw) {
			return true
		}
	}
	return false
}

// hasEASFallback 判断该账号是否已配置外网免 VPN ActiveSync 备用通道。
func hasEASFallback(acc Account) bool {
	return acc.Provider == ProviderExchangeEWS && strings.TrimSpace(acc.EASFallbackEndpoint) != ""
}

// shouldUseDualMessageStore 判断本次同步是否应走稳定本地键 + 内容指纹/Message-ID 合并的邮件入库路径。
// 纯 EAS 账号与走 EAS 通道的 EWS 账号均不得把易变的 ServerId 当作邮件本地主键。
func shouldUseDualMessageStore(acc Account, viaEAS bool) bool {
	return acc.Provider == ProviderExchangeEAS || viaEAS || hasEASFallback(acc)
}

// ensureEASSecretReady 确保双通道账号的钥匙串凭据中包含固定的 iPad DeviceId 与协议版本。
func (s *MailService) ensureEASSecretReady(acc Account, secret AccountSecret) AccountSecret {
	changed := false
	if strings.TrimSpace(secret.DeviceID) == "" {
		secret.DeviceID = generateEASDeviceID()
		changed = true
	}
	if strings.TrimSpace(secret.ProtocolVersion) == "" {
		secret.ProtocolVersion = "14.1"
		changed = true
	}
	if strings.TrimSpace(secret.Username) == "" {
		secret.Username = acc.Username
		if secret.Username == "" {
			secret.Username = acc.Email
		}
		changed = true
	}
	if changed {
		_ = s.creds.SaveAccountSecret(acc.ID, secret)
	}
	return secret
}

func easEndpointForAccount(acc Account) string {
	if acc.Provider == ProviderExchangeEAS {
		return acc.Endpoint
	}
	return strings.TrimSpace(acc.EASFallbackEndpoint)
}

func easFolderRemoteID(f Folder) string {
	if strings.TrimSpace(f.EASRemoteID) != "" {
		return strings.TrimSpace(f.EASRemoteID)
	}
	if strings.HasPrefix(f.RemoteID, "eas:") {
		return strings.TrimPrefix(f.RemoteID, "eas:")
	}
	return strings.TrimSpace(f.RemoteID)
}

func easMessageRemoteID(m MessageSummary) string {
	if strings.TrimSpace(m.EASRemoteID) != "" {
		return strings.TrimSpace(m.EASRemoteID)
	}
	rid := strings.TrimSpace(m.RemoteID)
	if strings.HasPrefix(rid, "eas:") {
		raw := strings.TrimPrefix(rid, "eas:")
		// 仅兼容早期形如 eas:17:1 的旧记录，新稳定指纹 eas:<24位hex> 不含冒号不可当作 ServerId
		if strings.Contains(raw, ":") {
			return raw
		}
		return ""
	}
	// 纯 EAS 账号的短 ServerId（如 5:1001），区别于 EWS 长 Base64 ItemId
	if strings.Contains(rid, ":") && !strings.Contains(rid, "=") && len(rid) < 64 {
		return rid
	}
	return ""
}

// effectiveConversationGUID 返回邮件归一化后的 16 字节 ConversationGUID（优先已入库字段，其次从原始 ConversationId 提取）。
func effectiveConversationGUID(convGUID, convID string) string {
	if g := strings.ToLower(strings.TrimSpace(convGUID)); g != "" {
		return g
	}
	return extractConversationGUID(convID)
}

// easOwnershipStatus 表示一次 EAS 正文响应与本地邮件摘要的归属校验结果。
type easOwnershipStatus int

const (
	easOwnershipUnknown easOwnershipStatus = iota
	easOwnershipMatched
	easOwnershipMismatch
)

// fetchedBodyHasIdentityMetadata 判断正文响应是否携带可用于归属校验的邮件身份字段。
func fetchedBodyHasIdentityMetadata(res RemoteBodyResult) bool {
	return normalizeMessageID(res.InternetMessageID) != "" ||
		strings.TrimSpace(res.Subject) != "" ||
		strings.TrimSpace(res.SenderEmail) != "" ||
		res.ReceivedAt > 0 ||
		strings.TrimSpace(res.ConversationID) != ""
}

// checkFetchedBodyOwnership 校验按协议 ID 取回的正文/附件是否确实属于 summary 对应的邮件。
// 不单独信任协议 ID（EAS ServerId / EWS ItemId / IMAP UID）：
// 1) 双方都有 RFC 5322 Message-ID 时优先比对（规范化去尖括号与空白）；
// 2) 缺失/不一致时再比对标题、发件人、时间与会话 GUID 内容指纹；
// 3) 缺省身份字段时退化为摘要预览比对；仍无法判断返回 Unknown 交由调用方刷新映射或走 Search LongId 复核。
func checkFetchedBodyOwnership(summary MessageSummary, res RemoteBodyResult, trustedBySearch bool) easOwnershipStatus {
	sumMID := normalizeMessageID(summary.InternetMessageID)
	resMID := normalizeMessageID(res.InternetMessageID)
	if sumMID != "" && resMID != "" && sumMID != resMID {
		return easOwnershipMismatch
	}
	// 弱身份匹配（非双方 Message-ID 一致）且缺少有效身份元数据时，仍必须先拦截明确有效收件人地址冲突，
	// 防止换号后缺身份元数据的正文响应借 preview/unknown 分支污染缓存（纯展示名扩展不受影响）。
	if sumMID == "" || resMID == "" {
		emailConflict := (addressListHasEmail(summary.To) && addressListHasEmail(res.To) && recipientListsConflict(summary.To, res.To)) ||
			(addressListHasEmail(summary.Cc) && addressListHasEmail(res.Cc) && recipientListsConflict(summary.Cc, res.Cc))
		if emailConflict {
			return easOwnershipMismatch
		}
	}
	if !fetchedBodyHasIdentityMetadata(res) {
		if textContainsBodyPreview(res.BodyText, res.BodyHTML, summary.BodyPreview) {
			return easOwnershipMatched
		}
		if trustedBySearch {
			return easOwnershipMatched
		}
		return easOwnershipUnknown
	}

	sumSubject := strings.TrimSpace(summary.Subject)
	resSubject := strings.TrimSpace(res.Subject)
	if sumSubject != "" && resSubject != "" && !strings.EqualFold(sumSubject, resSubject) {
		return easOwnershipMismatch
	}
	sumSender := strings.ToLower(strings.TrimSpace(summary.SenderEmail))
	resSender := strings.ToLower(strings.TrimSpace(res.SenderEmail))
	if sumSender != "" && resSender != "" && sumSender != resSender {
		return easOwnershipMismatch
	}
	timeComparable := summary.ReceivedAt > 0 && res.ReceivedAt > 0
	timeDiff := absInt64(summary.ReceivedAt - res.ReceivedAt)
	if timeComparable && timeDiff > 5000 {
		return easOwnershipMismatch
	}
	sumGUID := effectiveConversationGUID(summary.ConversationGUID, summary.ConversationID)
	resGUID := extractConversationGUID(res.ConversationID)
	if sumGUID != "" && resGUID != "" && sumGUID != resGUID {
		return easOwnershipMismatch
	}

	if sumMID != "" && resMID != "" && sumMID == resMID {
		return easOwnershipMatched
	}
	subjectEqual := sumSubject != "" && resSubject != "" && strings.EqualFold(sumSubject, resSubject)
	senderEqual := sumSender != "" && resSender != "" && sumSender == resSender
	if sumGUID != "" && resGUID != "" && sumGUID == resGUID {
		if !timeComparable || timeDiff <= 5000 {
			return easOwnershipMatched
		}
	}
	if timeComparable && timeDiff <= 5000 && (senderEqual || subjectEqual) {
		return easOwnershipMatched
	}
	if subjectEqual && senderEqual {
		return easOwnershipMatched
	}
	if textContainsBodyPreview(res.BodyText, res.BodyHTML, summary.BodyPreview) {
		return easOwnershipMatched
	}
	if trustedBySearch {
		return easOwnershipMatched
	}
	return easOwnershipUnknown
}

// easSummaryMatchesFingerprint 按与 UpsertMessageSummariesDual 一致的规则判断两条摘要是否同一封邮件：
// 双方都有 RFC 5322 Message-ID 时优先按规范化 Message-ID 比对；缺失时退回内容指纹。
func easSummaryMatchesFingerprint(candidate, summary MessageSummary) bool {
	if recipientListsConflict(candidate.To, summary.To) || recipientListsConflict(candidate.Cc, summary.Cc) {
		return false
	}
	candSubj := strings.TrimSpace(candidate.Subject)
	sumSubj := strings.TrimSpace(summary.Subject)
	if candSubj != "" && sumSubj != "" && !strings.EqualFold(candSubj, sumSubj) {
		return false
	}
	candSender := strings.TrimSpace(candidate.SenderEmail)
	sumSender := strings.TrimSpace(summary.SenderEmail)
	if candSender != "" && sumSender != "" && !strings.EqualFold(candSender, sumSender) {
		return false
	}
	if candidate.ReceivedAt > 0 && summary.ReceivedAt > 0 && absInt64(candidate.ReceivedAt-summary.ReceivedAt) > 5000 {
		return false
	}
	candGUID := effectiveConversationGUID(candidate.ConversationGUID, candidate.ConversationID)
	sumGUID := effectiveConversationGUID(summary.ConversationGUID, summary.ConversationID)
	if candGUID != "" && sumGUID != "" && candGUID != sumGUID {
		return false
	}
	candMID := normalizeMessageID(candidate.InternetMessageID)
	sumMID := normalizeMessageID(summary.InternetMessageID)
	if candMID != "" && sumMID != "" {
		return candMID == sumMID
	}
	if candGUID != "" && sumGUID != "" && candGUID == sumGUID {
		return true
	}
	return absInt64(candidate.ReceivedAt-summary.ReceivedAt) <= 3000 &&
		strings.EqualFold(candSender, sumSender) &&
		strings.EqualFold(candSubj, sumSubj)
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// withEASWriteHint 在 EAS 写回失败错误上附加「本地状态已更新、服务器未同步」的提示，
// 让用户明确知道本次操作在本地生效、只是服务器暂时没接受，而不是以为已经同步成功。
func withEASWriteHint(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w（本地已更新，暂未同步到服务器）", err)
}

// probeEWSReachable 通过轻量 TCP 拨号（不发认证、不走系统代理）快速检测内网 EWS 端口是否已恢复可达（例如刚连上公司 VPN）。
func probeEWSReachable(rawEndpoint string) bool {
	u, err := url.Parse(strings.TrimSpace(rawEndpoint))
	if err != nil || u.Host == "" {
		return false
	}
	addr := u.Host
	if _, _, splitErr := net.SplitHostPort(addr); splitErr != nil {
		if strings.EqualFold(u.Scheme, "http") {
			addr += ":80"
		} else {
			addr += ":443"
		}
	}
	conn, dialErr := net.DialTimeout("tcp", addr, 1200*time.Millisecond)
	if dialErr != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func isLikelyEASAttachmentID(remoteID string) bool {
	id := strings.TrimSpace(remoteID)
	if id == "" || len(id) >= 160 {
		return false
	}
	// EAS FileReference 典型格式为 "17:8:0" 或 URL 编码的 "17%3A8%3A0"；EWS AttachmentId 则是较长的 Base64 字符串（常含 "=" 或无冒号）
	if strings.Contains(id, ":") || strings.Contains(strings.ToLower(id), "%3a") {
		return !strings.HasSuffix(id, "==")
	}
	return false
}

// errEASOnlyTarget 是写操作 EWS 闭包返回的哨兵错误：目标邮件/目录系外网 EAS 通道收取（remote_id 以 "eas:" 开头），
// EWS 本地判定不可处理、未发起任何网络写请求；runEWSDualWrite 应安全地改走 EAS，而不是把它当成成功/失败短路。
var errEASOnlyTarget = errors.New("该目标仅可通过外网 ActiveSync 通道操作")

// runEWSDualWrite 为双通道 EWS 账号执行「内网优先 EWS -> 不可达快速熔断切 EAS」调度，专供写操作使用。
// 与只读操作的 runEWSDual 不同：写操作绝不用短探测超时包裹，也不会在超时 / 网络错误后自动切换通道重试，
// 因为此时服务端可能已经受理请求，重试会导致重复投递（重复发信 / 重复移动等）。
// 仅当明确的「连接建立前不可达」错误（拨号/解析失败）或「目标仅 EAS 通道可达」（EWS 未发起任何写请求）才自动切 EAS，
// 其余结果未知一律直接返回错误。
func (s *MailService) runEWSDualWrite(
	ctx context.Context,
	acc Account,
	ewsFn func(c context.Context) error,
	easFn func(c context.Context) error,
) (bool, error) {
	if !hasEASFallback(acc) {
		err := ewsFn(ctx)
		if err == nil {
			s.markTransportActive(acc.ID, "ews", 0)
		}
		return false, err
	}

	_, useEAS := s.getTransportState(acc.ID)
	if useEAS {
		if err := easFn(ctx); err == nil {
			return true, nil
		} else if isDefiniteNetUnreachableError(err) {
			// 仅在明确连接建立前不可达时尝试一次内网 EWS；超时等结果未知错误绝不重试
			ewsErr := ewsFn(ctx)
			if ewsErr == nil {
				s.markTransportActive(acc.ID, "ews", 0)
				return false, nil
			}
			// EWS 已真正发起并可能部分成功时，返回 EWS 的实际结果与通道标记
			if !isDefiniteNetUnreachableError(ewsErr) {
				s.markTransportActive(acc.ID, "ews", 0)
				return false, ewsErr
			}
			return true, err
		} else {
			return true, err
		}
	}

	// 内网优先尝试 EWS：写操作使用调用方完整超时，绝不用短探测超时
	ewsErr := ewsFn(ctx)
	if ewsErr == nil {
		s.markTransportActive(acc.ID, "ews", 0)
		return false, nil
	}
	if errors.Is(ewsErr, errEASOnlyTarget) {
		// 目标系外网 EAS 收取：EWS 闭包已在本地判定不可处理、未发起任何网络写请求，安全改走 EAS
		s.markTransportActive(acc.ID, "eas", easFallbackTTL)
		if easErr := easFn(ctx); easErr != nil {
			return true, easErr
		}
		return true, nil
	}
	// 仅当明确连接建立前不可达（非超时）才熔断切 EAS；超时等结果未知错误直接返回，避免重复投递
	if !isDefiniteNetUnreachableError(ewsErr) {
		return false, ewsErr
	}
	s.markTransportActive(acc.ID, "eas", easFallbackTTL)
	if easErr := easFn(ctx); easErr != nil {
		return true, easErr
	}
	return true, nil
}

// isDefiniteNetUnreachableError 判断错误是否属于「连接建立前明确不可达」（DNS 解析失败 / 连接被拒 / 无路由），
// 这类失败可以安全重试另一通道；超时等结果未知的错误不在此列，重试可能重复投递。
func isDefiniteNetUnreachableError(err error) bool {
	var unconfirmed *easMoveUnconfirmed
	if errors.As(err, &unconfirmed) {
		return false
	}
	if err == nil {
		return false
	}
	// 已收到 EWS HTTP/SOAP 明确响应，写操作直接报错，绝不重试另一通道
	if asEWSRequestError(err) != nil {
		return false
	}
	// 超时属于结果未知，绝不视为可安全重试
	if errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return false
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, kw := range []string{
		"no such host",
		"connection refused",
		"network is unreachable",
		"no route to host",
		"host is down",
	} {
		if strings.Contains(msg, kw) {
			return true
		}
	}
	return false
}

// dualReadFallbackError 保留原始 EWS 错误（含 HTTP 状态码/SOAP Fault/ResponseCode）并附加 EAS 备用通道失败原因，
// 两者均可通过 errors.Is/As 追溯，便于排查同时不记录任何邮件正文或敏感数据。
type dualReadFallbackError struct {
	ewsErr error
	easErr error
}

func (e *dualReadFallbackError) Error() string {
	return fmt.Sprintf("%s；回退 EAS 备用通道也失败：%s", e.ewsErr.Error(), e.easErr.Error())
}

func (e *dualReadFallbackError) Unwrap() []error {
	return []error{e.ewsErr, e.easErr}
}

func newDualReadFallbackError(ewsErr, easErr error) error {
	if ewsErr == nil {
		return easErr
	}
	if easErr == nil {
		return ewsErr
	}
	return &dualReadFallbackError{ewsErr: ewsErr, easErr: easErr}
}

// writeEWSReadFallbackDiagLog 记录双通道读操作 EWS 服务端错误回退 EAS 的安全诊断信息。
// 仅写入操作名、HTTP/SOAP/Exchange 状态码与清洗截断后的简短原因，绝不写入正文、附件或凭据。
func writeEWSReadFallbackDiagLog(accountID string, ewsErr error, easOK bool) {
	info := asEWSRequestError(ewsErr)
	if info == nil {
		return
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return
	}
	logPath := filepath.Join(home, "Library", "Application Support", "Aura Mail", "ews_diag.log")
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	outcome := "eas_ok"
	if !easOK {
		outcome = "eas_failed"
	}
	_, _ = fmt.Fprintf(f, "[%s] kind=ews_read_fallback account=%s op=%s action=%s http=%d soap_fault=%q response_code=%q reason=%q outcome=%s\n",
		time.Now().Format(time.RFC3339), accountID, info.Operation, info.Action, info.HTTPStatus,
		info.SOAPFaultCode, info.ResponseCode, cleanEWSErrorReason(info.Reason), outcome)
}

// runEWSDual 为双通道 EWS 账号执行「内网优先 EWS -> 不可达快速熔断切 EAS / 服务端错误只读回退 EAS」调度。
// 读操作天然幂等：EWS 返回 HTTP 5xx / SOAP Fault 等可回退服务端错误时仅对本次操作尝试一次 EAS，
// 不改写网络熔断窗口（避免单封异常邮件把所有内网同步流量切到 EAS）；网络不可达时仍按原逻辑熔断切换。
// 返回 viaEAS 表示最终实际完成本次操作的通道。
func (s *MailService) runEWSDual(
	ctx context.Context,
	acc Account,
	ewsFn func(c context.Context) error,
	easFn func(c context.Context) error,
) (bool, error) {
	if !hasEASFallback(acc) {
		err := ewsFn(ctx)
		if err == nil {
			s.markTransportActive(acc.ID, "ews", 0)
		}
		return false, err
	}

	_, useEAS := s.getTransportState(acc.ID)
	if useEAS {
		if err := easFn(ctx); err == nil {
			// 注意：此处严禁续期 easFallbackTTL！让窗口按期自然到期，从而在用户连上公司 VPN 后自动探测并切回内网 EWS
			return true, nil
		} else if isNetworkUnreachableError(err) {
			// 外网不可达时尝试一次内网 EWS（比如刚切回公司内网或连上内网 Wi-Fi）
			probeCtx, cancel := context.WithTimeout(ctx, ewsProbeTimeout)
			ewsErr := ewsFn(probeCtx)
			cancel()
			if ewsErr == nil {
				s.markTransportActive(acc.ID, "ews", 0)
				return false, nil
			}
			return true, err
		} else {
			return true, err
		}
	}

	// 内网优先尝试 EWS（使用短探测超时避免在公司外白白卡顿 20 秒）
	probeCtx, cancel := context.WithTimeout(ctx, ewsProbeTimeout)
	ewsErr := ewsFn(probeCtx)
	cancel()
	if ewsErr == nil {
		s.markTransportActive(acc.ID, "ews", 0)
		return false, nil
	}
	if ewsInfo := asEWSRequestError(ewsErr); ewsInfo != nil && ewsInfo.canFallbackToEAS() {
		// EWS 可达但该读请求返回服务端错误（如单封异常邮件 GetItem 500）：只读操作回退 EAS 一次
		easErr := easFn(ctx)
		writeEWSReadFallbackDiagLog(acc.ID, ewsErr, easErr == nil)
		if easErr != nil {
			return true, newDualReadFallbackError(ewsErr, easErr)
		}
		return true, nil
	}
	if !isNetworkUnreachableError(ewsErr) {
		return false, ewsErr
	}

	// 命中内网不可达：立即熔断并透明切换至免 VPN EAS 备用通道
	s.markTransportActive(acc.ID, "eas", easFallbackTTL)
	if easErr := easFn(ctx); easErr != nil {
		return true, newDualReadFallbackError(ewsErr, easErr)
	}
	return true, nil
}

// ConfigureAccountEASFallback 为已有自建 Exchange EWS 账号测试并绑定外网免 VPN ActiveSync 备用通道（共享同一账号凭据与本地缓存）。
func (s *MailService) ConfigureAccountEASFallback(ctx context.Context, input ConfigureEASFallbackInput) (Account, error) {
	store, err := s.ensureStore()
	if err != nil {
		return Account{}, err
	}
	acc, err := store.GetAccount(input.AccountID)
	if err != nil {
		return Account{}, err
	}
	if acc.Provider != ProviderExchangeEWS {
		return Account{}, errors.New("仅自建 Exchange (EWS) 账号支持绑定免 VPN ActiveSync 备用通道")
	}
	endpoint, err := normalizeEASEndpoint(input.EASEndpoint)
	if err != nil {
		return Account{}, err
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return Account{}, fmt.Errorf("读取账号钥匙串凭据失败：%w", err)
	}
	username := strings.TrimSpace(secret.Username)
	if username == "" {
		username = strings.TrimSpace(acc.Username)
	}
	if username == "" {
		username = acc.Email
	}
	if strings.TrimSpace(secret.Password) == "" {
		return Account{}, errors.New("当前账号缺少密码凭据，请先更新密码后再绑定免 VPN 通道")
	}

	client := s.getEASClient()
	protocolVer, err := client.Options(ctx, endpoint, username, secret.Password)
	if err != nil {
		return Account{}, err
	}

	// 若之前已有固定 iPad DeviceID 则继续沿用，避免重复触发激活确认邮件
	deviceID := strings.TrimSpace(secret.DeviceID)
	if deviceID == "" {
		deviceID = generateEASDeviceID()
	}
	prov, err := client.Provision(ctx, endpoint, username, secret.Password, deviceID, protocolVer)
	if err != nil {
		return Account{}, err
	}

	secret.DeviceID = deviceID
	secret.ProtocolVersion = protocolVer
	if prov.PolicyKey != "" {
		secret.PolicyKey = prov.PolicyKey
	}
	if err := s.creds.SaveAccountSecret(acc.ID, secret); err != nil {
		return Account{}, err
	}

	updated, err := store.UpdateAccountEASFallback(acc.ID, endpoint)
	if err != nil {
		return Account{}, err
	}
	if prov.Quarantined {
		_ = store.UpdateAccountSyncStatus(acc.ID, "idle", "已绑定免 VPN 备用通道并提交 iPad 设备接入申请，请前往邮箱确认「移动设备激活邮件」，确认后在公司外即可免 VPN 自动切换收发信", 0)
		updated, _ = store.GetAccount(acc.ID)
	}
	return s.decorateAccountTransport(updated), nil
}

// ClearAccountEASFallback 解绑指定 EWS 账号的外网免 VPN ActiveSync 备用通道。
func (s *MailService) ClearAccountEASFallback(accountID string) (Account, error) {
	store, err := s.ensureStore()
	if err != nil {
		return Account{}, err
	}
	s.clearTransportState(accountID)
	acc, err := store.UpdateAccountEASFallback(accountID, "")
	if err != nil {
		return Account{}, err
	}
	return s.decorateAccountTransport(acc), nil
}

func (s *MailService) decorateAccountTransport(acc Account) Account {
	if !hasEASFallback(acc) {
		return acc
	}
	active, useEAS := s.getTransportState(acc.ID)
	if useEAS {
		acc.ActiveTransport = "eas"
	} else if active != "" {
		acc.ActiveTransport = active
	} else {
		acc.ActiveTransport = "ews"
	}
	return acc
}

// mergeDuplicateEASAccountsOnce 一次性无痛迁移：若本机存在同邮箱的「独立 EWS 主账号 + 独立 EAS 账号」，
// 自动将已激活放行的 EAS DeviceID/PolicyKey 与备用地址合并至主 EWS 账号，并移除重复临时 EAS 账号，用户无需重新激活。
func (s *MailService) mergeDuplicateEASAccountsOnce(store *MailStore) {
	if store == nil || s.creds == nil {
		return
	}
	var done string
	if err := store.db.QueryRow(`SELECT value FROM app_meta WHERE key = 'migration_v3_merge_ews_eas'`).Scan(&done); err == nil && done == "1" {
		return
	}

	accounts, err := store.ListAccounts()
	if err != nil || len(accounts) < 2 {
		_, _ = store.db.Exec(`INSERT OR REPLACE INTO app_meta (key, value) VALUES ('migration_v3_merge_ews_eas', '1')`)
		return
	}

	ewsByEmail := make(map[string]Account)
	for _, a := range accounts {
		if a.Provider == ProviderExchangeEWS {
			ewsByEmail[strings.ToLower(strings.TrimSpace(a.Email))] = a
		}
	}

	for _, easAcc := range accounts {
		if easAcc.Provider != ProviderExchangeEAS {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(easAcc.Email))
		ewsAcc, ok := ewsByEmail[key]
		if !ok || strings.TrimSpace(ewsAcc.EASFallbackEndpoint) != "" {
			continue
		}
		easSecret, easErr := s.creds.LoadAccountSecret(easAcc.ID)
		ewsSecret, ewsErr := s.creds.LoadAccountSecret(ewsAcc.ID)
		if easErr != nil || ewsErr != nil {
			continue
		}
		// 将已被企业服务器放行的固定 iPad DeviceID / PolicyKey 合并到主 EWS 账号钥匙串中
		if strings.TrimSpace(easSecret.DeviceID) != "" {
			ewsSecret.DeviceID = easSecret.DeviceID
		}
		if strings.TrimSpace(easSecret.PolicyKey) != "" {
			ewsSecret.PolicyKey = easSecret.PolicyKey
		}
		if strings.TrimSpace(easSecret.ProtocolVersion) != "" {
			ewsSecret.ProtocolVersion = easSecret.ProtocolVersion
		}
		if err := s.creds.SaveAccountSecret(ewsAcc.ID, ewsSecret); err != nil {
			continue
		}
		if _, err := store.UpdateAccountEASFallback(ewsAcc.ID, easAcc.Endpoint); err != nil {
			continue
		}
		// 移除重复的临时独立 EAS 账号（仅本地缓存与独立凭据条目，绝不碰服务器）
		_ = s.creds.DeleteAccountSecret(easAcc.ID)
		_ = store.DeleteAccountLocal(easAcc.ID)
	}

	_, _ = store.db.Exec(`INSERT OR REPLACE INTO app_meta (key, value) VALUES ('migration_v3_merge_ews_eas', '1')`)
}
