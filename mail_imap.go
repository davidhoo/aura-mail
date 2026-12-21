package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
)

// 本文件是通用 IMAP 收信 + SMTP 发信账号在 MailService 中的接线层。
// 安全边界与 Exchange 通道一致：发信只由用户在界面显式触发；删除只做「移入已删除」，不做不可逆清除。

// imapSentCopyDelay 是发信成功后、检查「已发送」是否已有副本前的等待时间（给会自动存副本的服务器留出落盘时间）。
var imapSentCopyDelay = 2 * time.Second

const (
	imapMaxRebindLookups     = 300 // UIDVALIDITY 变化后，最多按 Message-ID 向服务器找回这么多封旧邮件
	imapSearchMaxFolders     = 6
	imapMaxQuotedInlineBytes = 3 << 20
)

func (s *MailService) initMailTransports() {
	s.imapOnce.Do(func() {
		if s.imapClient == nil {
			s.imapClient = newIMAPClient()
		}
		if s.smtpClient == nil {
			s.smtpClient = newSMTPClient()
		}
		s.imapClient.onRebind = s.rebindIMAPMessage
	})
}

func (s *MailService) getIMAPClient() *IMAPClient {
	s.initMailTransports()
	return s.imapClient
}

func (s *MailService) getSMTPClient() *SMTPClient {
	s.initMailTransports()
	return s.smtpClient
}

func (s *MailService) rebindIMAPMessage(accountID, oldRemoteID, newRemoteID string) {
	if store, err := s.ensureStore(); err == nil {
		_ = store.RebindMessageRemoteID(accountID, oldRemoteID, newRemoteID)
	}
}

func imapLoginName(acc Account, secret AccountSecret) string {
	for _, v := range []string{secret.Username, acc.Username, acc.Email} {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func imapAuthFor(acc Account, secret AccountSecret) IMAPAuth {
	auth := IMAPAuth{AccountID: acc.ID, Endpoint: acc.Endpoint, Username: imapLoginName(acc, secret), Password: secret.Password}
	if secret.AuthMode == "oauth" {
		auth.AccessToken = secret.AccessToken
		auth.Password = ""
	}
	return auth
}

func smtpAuthFor(acc Account, secret AccountSecret) SMTPAuth {
	auth := SMTPAuth{Endpoint: acc.SMTPEndpoint, Username: imapLoginName(acc, secret), Password: secret.Password}
	if secret.AuthMode == "oauth" {
		auth.AccessToken = secret.AccessToken
		auth.Password = ""
	}
	return auth
}

func imapRefFor(m MessageSummary) IMAPMessageRef {
	return IMAPMessageRef{RemoteID: m.RemoteID, InternetMessageID: m.InternetMessageID}
}

// ConnectIMAP 接入通用 IMAP 收信 + SMTP 发信邮箱。
// 收信与发信两端都验证通过才创建账号，凭据只存入 macOS 钥匙串。
func (s *MailService) ConnectIMAP(ctx context.Context, input IMAPConnectInput) (Account, error) {
	store, err := s.ensureStore()
	if err != nil {
		return Account{}, err
	}
	email := strings.TrimSpace(input.Email)
	if !strings.Contains(email, "@") {
		return Account{}, errors.New("请填写完整的邮箱地址")
	}
	if input.Password == "" {
		return Account{}, errors.New("请填写密码或客户端授权码")
	}
	imapEndpoint, err := normalizeMailServerEndpoint(input.IMAPServer, "imap")
	if err != nil {
		return Account{}, err
	}
	smtpEndpoint, err := normalizeMailServerEndpoint(input.SMTPServer, "smtp")
	if err != nil {
		return Account{}, err
	}
	username := strings.TrimSpace(input.Username)
	if username == "" {
		username = email
	}

	accID := fmt.Sprintf("acc-imap-%d", time.Now().UnixMilli())
	imapClient := s.getIMAPClient()
	// 以「登录并列出邮件夹」作为收信验证，登录后的会话直接留给随后的首次同步复用
	if _, err := imapClient.ListFolders(ctx, IMAPAuth{AccountID: accID, Endpoint: imapEndpoint, Username: username, Password: input.Password}); err != nil {
		imapClient.DropSession(accID)
		return Account{}, err
	}
	if err := s.getSMTPClient().Verify(ctx, SMTPAuth{Endpoint: smtpEndpoint, Username: username, Password: input.Password}); err != nil {
		imapClient.DropSession(accID)
		return Account{}, err
	}

	label := strings.TrimSpace(input.Label)
	if label == "" {
		label = email
	}
	displayName := strings.TrimSpace(input.DisplayName)
	if displayName == "" {
		displayName = label
	}
	windowDays := input.SyncWindowDays
	if windowDays <= 0 {
		windowDays = defaultSyncWindowDays
	}
	maxCacheMB := input.MaxBodyCacheMB
	if maxCacheMB <= 0 {
		maxCacheMB = defaultMaxBodyCacheMB
	}

	if err := s.creds.SaveAccountSecret(accID, AccountSecret{AuthMode: "password", Username: username, Password: input.Password}); err != nil {
		imapClient.DropSession(accID)
		return Account{}, err
	}
	acc := Account{
		ID:             accID,
		Label:          label,
		Email:          email,
		DisplayName:    displayName,
		Provider:       ProviderIMAP,
		Endpoint:       imapEndpoint,
		SMTPEndpoint:   smtpEndpoint,
		AuthMode:       "password",
		Username:       username,
		ColorDot:       "bg-amber-500",
		SyncWindowDays: windowDays,
		MaxBodyCacheMB: maxCacheMB,
		ReadOnlyMode:   false,
		SyncStatus:     "idle",
		CreatedAt:      time.Now().UnixMilli(),
	}
	if err := store.UpsertAccount(acc); err != nil {
		_ = s.creds.DeleteAccountSecret(accID)
		imapClient.DropSession(accID)
		return Account{}, err
	}
	_, _ = s.SyncAccount(ctx, accID)
	return store.GetAccount(accID)
}

// ---- 收信：邮件夹分页同步与本地对账 ----

// syncIMAPFolderPage 同步 IMAP 邮件夹的一页，并把本地状态与服务器对齐。
// beforeUID 为 0 表示最新一页（同时回收服务器上已消失的邮件、对齐已读 / 星标与未读数）。
// 返回的 Messages 只含本地尚不存在的新邮件，由调用方落库。
func (s *MailService) syncIMAPFolderPage(ctx context.Context, store *MailStore, acc Account, secret AccountSecret, folder Folder, beforeUID uint32, pageSize int) (RemoteMessagePage, error) {
	unlock := s.lockIMAPAccount(acc.ID)
	page, changed, err := s.syncIMAPFolderPageLocked(ctx, store, acc, secret, folder, beforeUID, pageSize, nil)
	unlock()
	// 释放 IMAP 账号锁后再广播，避免 hook 重入自锁（P3-3）
	if err == nil && changed {
		s.emitMailUpdated("imap-reconcile")
	}
	return page, err
}

func (s *MailService) lockIMAPAccount(accountID string) func() {
	s.imapSyncMu.Lock()
	if s.imapAccountMu == nil {
		s.imapAccountMu = make(map[string]*sync.Mutex)
	}
	mu := s.imapAccountMu[accountID]
	if mu == nil {
		mu = &sync.Mutex{}
		s.imapAccountMu[accountID] = mu
	}
	s.imapSyncMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func (s *MailService) imapBackgroundContext() context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.imapBGCtx == nil {
		s.imapBGCtx, s.imapBGCancel = context.WithCancel(context.Background())
	}
	return s.imapBGCtx
}

func (s *MailService) syncIMAPFolderPageLocked(ctx context.Context, store *MailStore, acc Account, secret AccountSecret, folder Folder, beforeUID uint32, pageSize int, preloadedRefs []imapLocalRef) (RemoteMessagePage, bool, error) {
	var (
		refs []imapLocalRef
		err  error
	)
	if preloadedRefs != nil {
		refs = preloadedRefs
	} else {
		refs, err = store.ListIMAPFolderRefs(folder.ID)
		if err != nil {
			return RemoteMessagePage{}, false, err
		}
	}
	known := make(map[string]bool, len(refs))
	for _, ref := range refs {
		if ref.Source != "remote-search" {
			known[ref.RemoteID] = true
		}
	}
	auth := imapAuthFor(acc, secret)
	startedNS := time.Now().UnixNano()
	res, err := s.getIMAPClient().FetchFolderMessages(ctx, auth, folder.ID, folder.RemoteID, beforeUID, pageSize, known)
	if err != nil {
		return RemoteMessagePage{}, false, err
	}
	changed := false

	// 1) UIDVALIDITY 变化：旧 UID 全部作废。凭 Message-ID 把本地邮件改绑到新 UID，而不是清空重拉，
	//    否则星标、归档、稍后处理与 AI 决策等本地状态会随之丢失。
	var stale []imapLocalRef
	for _, ref := range refs {
		if v, _, _, ok := parseIMAPRemoteID(ref.RemoteID); !ok || v != res.UIDValidity {
			stale = append(stale, ref)
		}
	}
	if len(stale) > 0 && beforeUID > 0 {
		// 翻页加载更早邮件时遇到 UIDVALIDITY 变更，不能把新旧两套 UID 混写，提示刷新首页对账
		return RemoteMessagePage{}, false, errors.New("服务器邮件夹索引已重建，请先刷新当前文件夹后再加载更早邮件")
	}
	if len(stale) > 0 && beforeUID == 0 {
		rebound := make(map[string]string) // Message-ID → 新远端 ID
		for _, m := range res.Messages {
			if mid := normalizeMessageID(m.InternetMessageID); mid != "" {
				rebound[mid] = m.RemoteID
			}
		}
		var lookups []string
		for _, ref := range stale {
			mid := normalizeMessageID(ref.InternetMessageID)
			if mid != "" && rebound[mid] == "" && len(lookups) < imapMaxRebindLookups {
				lookups = append(lookups, mid)
			}
		}
		if len(lookups) > 0 {
			found, lErr := s.getIMAPClient().ResolveByMessageIDs(ctx, auth, folder.RemoteID, lookups)
			if lErr != nil {
				return RemoteMessagePage{}, false, lErr
			}
			for mid, remoteID := range found {
				rebound[mid] = remoteID
			}
		}
		reboundRemoteIDs := make(map[string]bool)
		for _, ref := range stale {
			newRemoteID := rebound[normalizeMessageID(ref.InternetMessageID)]
			if newRemoteID == "" || reboundRemoteIDs[newRemoteID] {
				_ = store.DeleteMessageLocalIfInFolder(ref.ID, folder.ID, ref.RemoteID)
				continue
			}
			if err := store.RebindMessageRemoteID(acc.ID, ref.RemoteID, newRemoteID); err != nil {
				return RemoteMessagePage{}, false, err
			}
			reboundRemoteIDs[newRemoteID] = true
		}
		// 已改绑的邮件本地内容完好（IMAP 邮件不可变），不必当作新邮件重新落库
		fresh := res.Messages[:0]
		for _, m := range res.Messages {
			if !reboundRemoteIDs[m.RemoteID] {
				fresh = append(fresh, m)
			}
		}
		res.Messages = fresh
		changed = true
		if refs, err = store.ListIMAPFolderRefs(folder.ID); err != nil {
			return RemoteMessagePage{}, false, err
		}
	}

	// 2) 标志对齐与消失回收：快照范围内（UID >= FromUID）不再存活的本地邮件已被其他客户端删除或移走
	states := make(map[string]folderRemoteUnreadState, len(refs))
	for _, ref := range refs {
		v, uid, _, ok := parseIMAPRemoteID(ref.RemoteID)
		if !ok || v != res.UIDValidity {
			continue
		}
		state, alive := res.Flags[uid]
		if res.UnseenKnown {
			if res.UnseenUIDs[uid] {
				state.Seen = false
				states[ref.RemoteID] = folderRemoteUnread
			} else if alive {
				state.Seen = true
				states[ref.RemoteID] = folderRemoteRead
			} else if uid >= res.FromUID {
				states[ref.RemoteID] = folderRemoteAbsent
			}
		}
		if !alive {
			if beforeUID == 0 && uid >= res.FromUID {
				// 校验 folder_id 后再删，避免源夹对账误删刚重绑到目标夹的主键行
				_ = store.DeleteMessageLocalIfInFolder(ref.ID, folder.ID, ref.RemoteID)
				changed = true
			}
			continue
		}
		readDiff := state.Seen != ref.IsRead
		// 只读保护模式下本地星标不回写服务器，因此只补星标、不让服务器状态把本地星标冲掉
		starDiff := state.Flagged != ref.Starred && (state.Flagged || !acc.ReadOnlyMode)
		if readDiff || starDiff {
			_ = store.ApplyRemoteFlags(ref.ID, folder.ID, ref.RemoteID, state.Seen, state.Flagged, !acc.ReadOnlyMode, startedNS)
			changed = true
		}
		if !sameStringSet(state.Categories, ref.Categories) {
			if _, err := store.UpdateMessageCategories(ref.ID, state.Categories); err == nil {
				changed = true
			}
		}
	}

	// 统计证据与页是否含新邮件无关。
	var countsCommitted bool
	if beforeUID == 0 && res.UnseenKnown {
		var err error
		var countChanged bool
		countsCommitted, countChanged, err = store.CommitFolderUnreadObservation(acc.ID, folder.ID, folder.RemoteID, res.Unseen, res.Total, startedNS, states)
		if err != nil {
			return RemoteMessagePage{}, changed, err
		}
		changed = changed || countChanged
	}
	stampReadObservation(res.Messages, startedNS)
	if s.restorePendingStatusWritesForFolder(store, acc.ID, folder.ID) {
		changed = true
	}
	return RemoteMessagePage{Messages: res.Messages, HasMore: res.HasMore, CountsCommitted: countsCommitted}, changed, nil
}

// imapOldestLocalUID 返回邮件夹内已正常同步的最早一封邮件的 UID，用于「加载更早邮件」。
func imapOldestLocalUID(store *MailStore, folderID string) uint32 {
	refs, err := store.ListIMAPFolderRefs(folderID)
	if err != nil {
		return 0
	}
	var maxValidity, oldest uint32
	for _, ref := range refs {
		if v, _, _, ok := parseIMAPRemoteID(ref.RemoteID); ok && ref.Source != "remote-search" && v > maxValidity {
			maxValidity = v
		}
	}
	for _, ref := range refs {
		v, uid, _, ok := parseIMAPRemoteID(ref.RemoteID)
		if !ok || ref.Source == "remote-search" || v != maxValidity {
			continue
		}
		if oldest == 0 || uid < oldest {
			oldest = uid
		}
	}
	return oldest
}

// searchIMAPRemote 依次在收件箱、已发送、归档与自定义邮件夹中做服务器端检索，凑满 limit 即止。
func (s *MailService) searchIMAPRemote(ctx context.Context, acc Account, secret AccountSecret, folders []Folder, query string, limit int) ([]MessageSummary, error) {
	rank := func(f Folder) int {
		switch f.FolderType {
		case "inbox":
			return 0
		case "sent":
			return 1
		case "archive":
			return 2
		case "custom":
			return 3
		}
		return -1 // 草稿、垃圾邮件、已删除不参与检索
	}
	var ordered []Folder
	for r := 0; r <= 3; r++ {
		for _, f := range folders {
			if rank(f) == r {
				ordered = append(ordered, f)
			}
		}
	}
	if len(ordered) > imapSearchMaxFolders {
		ordered = ordered[:imapSearchMaxFolders]
	}
	auth := imapAuthFor(acc, secret)
	var out []MessageSummary
	var firstErr error
	for _, f := range ordered {
		if len(out) >= limit || ctx.Err() != nil {
			break
		}
		list, err := s.getIMAPClient().SearchFolder(ctx, auth, f.ID, f.RemoteID, query, limit-len(out))
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		out = append(out, list...)
	}
	if len(out) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

// ---- 写操作：移动、删除、草稿 ----

func imapFolderByType(folders []Folder, folderType string) (Folder, bool) {
	for _, f := range folders {
		if f.FolderType == folderType {
			return f, true
		}
	}
	return Folder{}, false
}

// moveIMAPMessage 在服务器上移动一封邮件并同步本地归属。
// 拿不到目标邮件夹中的新 UID 时移除本地行，待目标邮件夹下次同步时重新出现。
func (s *MailService) moveIMAPMessage(ctx context.Context, store *MailStore, acc Account, secret AccountSecret, m MessageSummary, target Folder) (MoveCommitResult, error) {
	unlock := s.lockIMAPAccount(acc.ID)
	current, err := store.GetMessageSummary(m.ID)
	if err != nil || current.FolderID != m.FolderID || current.RemoteID != m.RemoteID {
		unlock()
		return MoveCommitResult{}, errors.New("邮件位置已变化，请刷新后重试")
	}
	newRemoteID, err := s.getIMAPClient().MoveMessage(ctx, imapAuthFor(acc, secret), imapRefFor(current), target.RemoteID)
	if err != nil {
		unlock()
		return MoveCommitResult{}, err
	}
	result, localErr := store.MoveAndRebindMessageLocalAtomic(acc.ID, m.ID, target.ID, newRemoteID)
	unlock()
	var reconcileErr error
	if localErr != nil || result.PendingRebind || result.Moved {
		// 不重复 MOVE；仅对账，原请求取消后也给已执行的操作一次短暂的核对机会。
		checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
		defer cancel()
		for _, folder := range []struct{ id, label string }{{m.FolderID, "源文件夹"}, {target.ID, "目标文件夹"}} {
			synced, err := s.SyncFolder(checkCtx, acc.ID, folder.id)
			if err != nil {
				reconcileErr = errors.Join(reconcileErr, fmt.Errorf("%s同步失败：%w", folder.label, err))
			} else if strings.HasSuffix(synced.Message, folderUnreadUnverifiedNote) {
				reconcileErr = errors.Join(reconcileErr, fmt.Errorf("%s未取得可确认的未读统计", folder.label))
			}
		}
		if localErr != nil || result.PendingRebind {
			s.RefreshDockBadge()
			s.emitMailUpdated("move-messages")
		}
	}
	if localErr != nil {
		return result, fmt.Errorf("服务器已移动邮件，本地更新失败；请同步核对，不要重复移动：%w", errors.Join(localErr, reconcileErr))
	}
	if reconcileErr != nil {
		return result, fmt.Errorf("服务器已完成移动，未读统计待同步核对；请同步源和目标文件夹，不要重复移动：%w", reconcileErr)
	}
	return result, nil
}

// deleteIMAPMessage 安全软删除：移入服务器「已删除」邮件夹；找不到该邮件夹时中止，绝不做不可逆清除。
func (s *MailService) deleteIMAPMessage(ctx context.Context, store *MailStore, acc Account, secret AccountSecret, m MessageSummary) error {
	folders, err := store.ListFolders(acc.ID)
	if err != nil {
		return err
	}
	trash, ok := imapFolderByType(folders, "deleted")
	if !ok {
		return errors.New("未找到服务器「已删除」邮件夹，为防止不可逆删除已中止操作")
	}
	if m.FolderID == trash.ID {
		return errors.New("这封邮件已在「已删除」邮件夹中；为防止不可逆删除，Aura Mail 不会从服务器彻底清除邮件")
	}
	_, err = s.getIMAPClient().MoveMessage(ctx, imapAuthFor(acc, secret), imapRefFor(m), trash.RemoteID)
	return err
}

// syncIMAPDraft 把本地草稿写入服务器「草稿」邮件夹（仅保存，绝不外发）。
// IMAP 邮件不可变，更新草稿只能「追加新版本 + 清除旧版本」。
func (s *MailService) syncIMAPDraft(ctx context.Context, store *MailStore, acc Account, secret AccountSecret, draft LocalDraft, bodyHTML string) (string, error) {
	if len(draft.Attachments) > 0 {
		return "", errors.New("已保存至本地草稿；这封草稿带有服务器上的原附件，IMAP 协议无法原地更新，为避免附件丢失未回写服务器，你可以直接在本机继续编辑并发送")
	}
	folders, err := store.ListFolders(acc.ID)
	if err != nil {
		return "", err
	}
	drafts, ok := imapFolderByType(folders, "drafts")
	if !ok {
		return "", errors.New("已保存至本地草稿；未找到服务器「草稿」邮件夹，请先同步账号目录")
	}
	now := time.Now()
	messageID := newOutgoingMessageID(acc.Email)
	raw := buildMIMEMessage(mimeMessageOptions{
		FromName:  acc.DisplayName,
		FromEmail: acc.Email,
		To:        splitEmailAddresses(draft.To),
		Cc:        splitEmailAddresses(draft.Cc),
		Bcc:       splitEmailAddresses(draft.Bcc),
		Subject:   draft.Subject,
		BodyText:  draft.Body,
		BodyHTML:  bodyHTML,
		MessageID: messageID,
		Date:      now,
	})
	auth := imapAuthFor(acc, secret)
	client := s.getIMAPClient()
	remoteID, err := client.AppendMessage(ctx, auth, drafts.RemoteID, raw, []imap.Flag{imap.FlagDraft, imap.FlagSeen}, now)
	if err != nil {
		return "", err
	}
	if remoteID == "" {
		// 服务器不支持 UIDPLUS，按 Message-ID 找回刚写入的草稿
		if remoteID, err = client.FindByMessageID(ctx, auth, drafts.RemoteID, messageID); err != nil {
			return "", err
		}
		if remoteID == "" {
			return "", errors.New("已保存至本地草稿；服务器暂未返回新草稿索引，为避免草稿重复堆积或误删旧草稿，请稍后重试同步")
		}
	}
	if old := strings.TrimSpace(draft.RemoteID); old != "" && old != remoteID {
		_ = client.ExpungeMessage(ctx, auth, IMAPMessageRef{RemoteID: old})
		_ = store.DeleteDraftMessageByRemoteID(acc.ID, old)
	}
	return remoteID, nil
}

// removeIMAPServerDraft 清除服务器上的一封草稿（草稿已发送或被用户丢弃）。
func (s *MailService) removeIMAPServerDraft(ctx context.Context, acc Account, secret AccountSecret, remoteID string) {
	if strings.TrimSpace(remoteID) == "" {
		return
	}
	_ = s.getIMAPClient().ExpungeMessage(ctx, imapAuthFor(acc, secret), IMAPMessageRef{RemoteID: remoteID})
}

// ---- 发信：SMTP 提交 + 引用原文 + 已发送副本 ----

// imapOutgoing 描述一封待经 SMTP 发出的邮件。
type imapOutgoing struct {
	To, Cc, Bcc []string
	Subject     string
	BodyText    string
	BodyHTML    string
	Importance  string
	Attachments []outgoingFilePayload
	InReplyTo   string
	References  string
	// 回复 / 转发成功后给原邮件打上的服务器标志（\Answered 或 $Forwarded）
	Original     *IMAPMessageRef
	OriginalFlag imap.Flag
}

// sendIMAPOutgoing 经 SMTP 提交邮件。成功后在后台补存「已发送」副本并标记原邮件，这些善后失败不影响发送结果。
func (s *MailService) sendIMAPOutgoing(ctx context.Context, acc Account, secret AccountSecret, out imapOutgoing) error {
	if strings.TrimSpace(acc.SMTPEndpoint) == "" {
		return errors.New("该账号未配置 SMTP 发信服务器，无法发信")
	}
	var recipients []string
	for _, list := range [][]string{out.To, out.Cc, out.Bcc} {
		for _, item := range list {
			recipients = append(recipients, splitEmailAddresses(item)...)
		}
	}
	if len(recipients) == 0 {
		return errors.New("请至少填写一位收件人")
	}
	opts := mimeMessageOptions{
		FromName:    acc.DisplayName,
		FromEmail:   acc.Email,
		To:          out.To,
		Cc:          out.Cc,
		Bcc:         out.Bcc,
		Subject:     out.Subject,
		BodyText:    out.BodyText,
		BodyHTML:    out.BodyHTML,
		Attachments: out.Attachments,
		Importance:  out.Importance,
		MessageID:   newOutgoingMessageID(acc.Email),
		InReplyTo:   out.InReplyTo,
		References:  out.References,
		Date:        time.Now(),
	}
	// 外发报文不带 Bcc 头，密送收件人只出现在 SMTP 信封里
	wire := opts
	wire.OmitBcc = true
	if err := s.getSMTPClient().Send(ctx, smtpAuthFor(acc, secret), acc.Email, recipients, buildMIMEMessage(wire)); err != nil {
		return err
	}
	s.imapBG.Add(1)
	go func() {
		defer s.imapBG.Done()
		s.afterIMAPSend(acc, secret, opts, out.Original, out.OriginalFlag)
	}()
	return nil
}

// smtpHostAutoSavesSent 判断服务商是否会把经 SMTP 发出的邮件自动存入「已发送」，这类服务商再 APPEND 会产生重复副本。
func smtpHostAutoSavesSent(endpoint string) bool {
	host, _, _, err := parseMailServerEndpoint(endpoint, "smtp")
	if err != nil {
		return false
	}
	host = strings.ToLower(host)
	for _, suffix := range []string{"gmail.com", "googlemail.com", "outlook.com", "office365.com", "hotmail.com", "live.com"} {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return true
		}
	}
	return false
}

func (s *MailService) afterIMAPSend(acc Account, secret AccountSecret, opts mimeMessageOptions, original *IMAPMessageRef, originalFlag imap.Flag) {
	ctx, cancel := context.WithTimeout(s.imapBackgroundContext(), 2*time.Minute)
	defer cancel()
	store, err := s.ensureStore()
	if err != nil || ctx.Err() != nil {
		return
	}
	// 写远端前确认账号未被移除或暂停，并对 OAuth 账号取最新有效令牌
	freshAcc, err := store.GetAccount(acc.ID)
	if err != nil || freshAcc.Paused {
		return
	}
	if freshSecret, sErr := s.resolveValidSecret(ctx, freshAcc); sErr == nil {
		secret = freshSecret
	}
	auth := imapAuthFor(freshAcc, secret)
	client := s.getIMAPClient()
	if original != nil && originalFlag != "" {
		_ = client.SetFlags(ctx, auth, *original, []imap.Flag{originalFlag}, nil)
	}
	folders, err := store.ListFolders(freshAcc.ID)
	if err != nil {
		return
	}
	sent, ok := imapFolderByType(folders, "sent")
	if !ok {
		return
	}
	if !sleepWithContext(ctx, imapSentCopyDelay) {
		return
	}
	// 休眠后再次核对账号仍在且未暂停，防止期间移除账号后重建会话泄漏
	freshAcc, err = store.GetAccount(acc.ID)
	if err != nil || freshAcc.Paused {
		return
	}
	if !smtpHostAutoSavesSent(freshAcc.SMTPEndpoint) {
		// 先查后存：服务器已自动存了副本就不再追加，查不清楚时宁可不存也不制造重复
		existing, fErr := client.FindByMessageID(ctx, auth, sent.RemoteID, opts.MessageID)
		if fErr != nil {
			return
		}
		if existing == "" {
			if _, aErr := client.AppendMessage(ctx, auth, sent.RemoteID, buildMIMEMessage(opts), []imap.Flag{imap.FlagSeen}, opts.Date); aErr != nil {
				return
			}
		}
	}
	if page, sErr := s.syncIMAPFolderPage(ctx, store, freshAcc, secret, sent, 0, 50); sErr == nil && len(page.Messages) > 0 {
		if store.UpsertMessageSummaries(page.Messages) == nil {
			_ = MailUpdated.Broadcast("imap-sent-copy")
		}
	}
}

// imapOriginal 是回复 / 转发时取回的原邮件内容。
type imapOriginal struct {
	BodyType    string
	HTML        string
	Text        string
	Attachments []AttachmentMeta
}

// loadIMAPOriginal 取回原邮件正文（未做 cid 内联替换的原始 HTML）与附件清单。
func (s *MailService) loadIMAPOriginal(ctx context.Context, store *MailStore, summary MessageSummary) (imapOriginal, error) {
	detail, err := s.GetMessageDetail(ctx, summary.ID)
	if err != nil {
		return imapOriginal{}, fmt.Errorf("读取原邮件内容失败，无法生成引用：%w", err)
	}
	orig := imapOriginal{BodyType: detail.BodyType, HTML: detail.BodyHTML, Text: detail.BodyText, Attachments: detail.Attachments}
	if bodyType, bodyHTML, bodyText, ok, cErr := store.GetCachedBody(summary.ID); cErr == nil && ok {
		orig.BodyType, orig.HTML, orig.Text = bodyType, bodyHTML, bodyText
	}
	return orig, nil
}

var (
	htmlBodyOpenPattern  = regexp.MustCompile(`(?is)<body[^>]*>`)
	htmlBodyClosePattern = regexp.MustCompile(`(?is)</body\s*>`)
	htmlScriptPattern    = regexp.MustCompile(`(?is)<script[^>]*>.*?</script\s*>`)
)

// quotableHTML 取出原邮件 HTML 中可嵌入引用块的片段（<body> 内部，并剔除脚本）。
func quotableHTML(orig imapOriginal) string {
	if orig.BodyType != "html" || strings.TrimSpace(orig.HTML) == "" {
		return textToSimpleHTML(orig.Text)
	}
	out := orig.HTML
	if loc := htmlBodyOpenPattern.FindStringIndex(out); loc != nil {
		out = out[loc[1]:]
		if end := htmlBodyClosePattern.FindStringIndex(out); end != nil {
			out = out[:end[0]]
		}
	}
	return htmlScriptPattern.ReplaceAllString(out, "")
}

func textToSimpleHTML(text string) string {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	return strings.ReplaceAll(htmlEscape(text), "\n", "<br>")
}

func formatQuoteAddress(name, email string) string {
	name, email = strings.TrimSpace(name), strings.TrimSpace(email)
	switch {
	case email == "":
		return name
	case name == "" || strings.EqualFold(name, email):
		return email
	}
	return fmt.Sprintf("%s <%s>", name, email)
}

func formatQuoteAddressList(list []EmailAddress) string {
	parts := make([]string, 0, len(list))
	for _, a := range list {
		if v := formatQuoteAddress(a.Name, a.Email); v != "" {
			parts = append(parts, v)
		}
	}
	return strings.Join(parts, ", ")
}

func quoteDate(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).Local().Format("2006年1月2日 15:04")
}

// composeIMAPReply 在用户正文后附上原邮件引用（Exchange 通道由服务器代劳，SMTP 需要客户端自己拼）。
func composeIMAPReply(userText, userHTML string, summary MessageSummary, orig imapOriginal) (text, html string) {
	header := fmt.Sprintf("%s，%s 写道：", quoteDate(summary.ReceivedAt), formatQuoteAddress(summary.SenderName, summary.SenderEmail))
	if strings.TrimSpace(userHTML) == "" {
		userHTML = textToSimpleHTML(userText)
	}
	var quoted strings.Builder
	for _, line := range strings.Split(strings.ReplaceAll(orig.Text, "\r\n", "\n"), "\n") {
		quoted.WriteString("> ")
		quoted.WriteString(line)
		quoted.WriteString("\n")
	}
	text = strings.TrimRight(userText, "\n") + "\n\n" + header + "\n" + quoted.String()
	html = "<div>" + userHTML + "</div>" +
		`<div style="margin:16px 0 6px;color:#6b7280;font-size:13px">` + htmlEscape(header) + "</div>" +
		`<blockquote style="margin:0 0 0 0.8ex;border-left:2px solid #d1d5db;padding-left:1ex">` + quotableHTML(orig) + "</blockquote>"
	return text, html
}

// composeIMAPForward 在用户说明后附上转发头与原邮件正文。
func composeIMAPForward(userText, userHTML string, summary MessageSummary, orig imapOriginal) (text, html string) {
	rows := [][2]string{
		{"发件人", formatQuoteAddress(summary.SenderName, summary.SenderEmail)},
		{"日期", quoteDate(summary.ReceivedAt)},
		{"主题", summary.Subject},
		{"收件人", formatQuoteAddressList(summary.To)},
		{"抄送", formatQuoteAddressList(summary.Cc)},
	}
	if strings.TrimSpace(userHTML) == "" {
		userHTML = textToSimpleHTML(userText)
	}
	var textHeader, htmlHeader strings.Builder
	textHeader.WriteString("---------- 转发的邮件 ----------\n")
	htmlHeader.WriteString("---------- 转发的邮件 ----------<br>")
	for _, row := range rows {
		if row[1] == "" {
			continue
		}
		fmt.Fprintf(&textHeader, "%s：%s\n", row[0], row[1])
		fmt.Fprintf(&htmlHeader, "%s：%s<br>", row[0], htmlEscape(row[1]))
	}
	text = strings.TrimRight(userText, "\n") + "\n\n" + textHeader.String() + "\n" + orig.Text
	html = "<div>" + userHTML + "</div>" +
		`<div style="margin:16px 0 10px;color:#6b7280;font-size:13px">` + htmlHeader.String() + "</div>" +
		"<div>" + quotableHTML(orig) + "</div>"
	return text, html
}

// originalAttachmentPayloads 取回原邮件附件字节。
// includeRegular 为 false（回复）时只带回被引用正文以 cid: 引用的内联图片；为 true（转发）时带回全部附件。
func (s *MailService) originalAttachmentPayloads(ctx context.Context, orig imapOriginal, includeRegular bool) ([]outgoingFilePayload, error) {
	lowerHTML := strings.ToLower(orig.HTML)
	var out []outgoingFilePayload
	for _, att := range orig.Attachments {
		cid := strings.Trim(strings.TrimSpace(att.ContentID), "<>")
		referenced := att.IsInline && cid != "" && strings.Contains(lowerHTML, "cid:"+strings.ToLower(cid))
		if !referenced && !includeRegular {
			continue
		}
		if referenced && !includeRegular && att.SizeBytes > imapMaxQuotedInlineBytes {
			continue
		}
		downloaded, err := s.DownloadAttachment(ctx, att.ID)
		if err != nil || strings.TrimSpace(downloaded.LocalPath) == "" {
			if !includeRegular {
				continue // 引用里的内联图取不回只影响显示，不阻断回复
			}
			return nil, fmt.Errorf("取回原邮件附件「%s」失败：%v（为避免漏发附件，已中止转发）", att.Name, err)
		}
		data, err := os.ReadFile(downloaded.LocalPath)
		if err != nil {
			if !includeRegular {
				continue
			}
			return nil, fmt.Errorf("读取原邮件附件「%s」失败：%w", att.Name, err)
		}
		payload := outgoingFilePayload{Name: att.Name, ContentType: att.ContentType, Data: data}
		if referenced {
			payload.IsInline = true
			payload.ContentID = cid
		}
		out = append(out, payload)
	}
	return out, nil
}

func outgoingPayloadBytes(list []outgoingFilePayload) int64 {
	var total int64
	for _, f := range list {
		total += int64(len(f.Data))
	}
	return total
}

func (s *MailService) sendIMAPMail(ctx context.Context, acc Account, secret AccountSecret, input SendMailInput, attachments []outgoingFilePayload) error {
	return s.sendIMAPOutgoing(ctx, acc, secret, imapOutgoing{
		To: input.To, Cc: input.Cc, Bcc: input.Bcc,
		Subject:     input.Subject,
		BodyText:    input.Body,
		BodyHTML:    input.BodyHTML,
		Importance:  input.Importance,
		Attachments: attachments,
	})
}

func (s *MailService) replyIMAPMail(ctx context.Context, store *MailStore, acc Account, secret AccountSecret, summary MessageSummary, input ReplyMailInput, attachments []outgoingFilePayload) error {
	orig, err := s.loadIMAPOriginal(ctx, store, summary)
	if err != nil {
		return err
	}
	inline, _ := s.originalAttachmentPayloads(ctx, orig, false)
	allAttachments := make([]outgoingFilePayload, 0, len(attachments)+len(inline))
	allAttachments = append(allAttachments, attachments...)
	allAttachments = append(allAttachments, inline...)
	if outgoingPayloadBytes(allAttachments) > maxTotalAttachmentBytes {
		return errors.New("回复附件与原邮件内联图片总大小超过 25 MB 限制，无法发送")
	}
	to, cc := buildEASReplyRecipients(acc.Email, summary, input.ReplyAll, input.To, input.Cc)
	subject := strings.TrimSpace(input.Subject)
	if subject == "" {
		subject = ensureSubjectPrefix(summary.Subject, "Re: ")
	}
	text, html := composeIMAPReply(input.Body, input.BodyHTML, summary, orig)

	// 会话线程头：In-Reply-To 指向原邮件，References 为「会话根 + 原邮件」
	parent := bracketMessageID(summary.InternetMessageID)
	references := parent
	if root := bracketMessageID(strings.TrimPrefix(summary.ConversationID, imapConversationToken)); strings.HasPrefix(summary.ConversationID, imapConversationToken) && root != "" && root != parent {
		references = strings.TrimSpace(root + " " + parent)
	}
	ref := imapRefFor(summary)
	return s.sendIMAPOutgoing(ctx, acc, secret, imapOutgoing{
		To: to, Cc: cc, Bcc: input.Bcc,
		Subject:      subject,
		BodyText:     text,
		BodyHTML:     html,
		Importance:   input.Importance,
		Attachments:  allAttachments,
		InReplyTo:    parent,
		References:   references,
		Original:     &ref,
		OriginalFlag: imap.FlagAnswered,
	})
}

func (s *MailService) forwardIMAPMail(ctx context.Context, store *MailStore, acc Account, secret AccountSecret, summary MessageSummary, input ForwardMailInput, attachments []outgoingFilePayload) error {
	orig, err := s.loadIMAPOriginal(ctx, store, summary)
	if err != nil {
		return err
	}
	originals, err := s.originalAttachmentPayloads(ctx, orig, true)
	if err != nil {
		return err
	}
	all := append(attachments, originals...)
	if outgoingPayloadBytes(all) > maxTotalAttachmentBytes {
		return errors.New("原邮件附件与新增附件总大小超过 25 MB 限制，无法转发")
	}
	text, html := composeIMAPForward(input.Body, input.BodyHTML, summary, orig)
	ref := imapRefFor(summary)
	return s.sendIMAPOutgoing(ctx, acc, secret, imapOutgoing{
		To: input.To, Cc: input.Cc, Bcc: input.Bcc,
		Subject:      ensureSubjectPrefix(summary.Subject, "Fwd: "),
		BodyText:     text,
		BodyHTML:     html,
		Importance:   input.Importance,
		Attachments:  all,
		References:   bracketMessageID(summary.InternetMessageID),
		Original:     &ref,
		OriginalFlag: imap.FlagForwarded,
	})
}

func imapMailboxDelim(folder Folder, folders []Folder) string {
	for _, child := range folders {
		if child.ParentRemoteID == folder.RemoteID && strings.HasPrefix(child.RemoteID, folder.RemoteID) && len(child.RemoteID) > len(folder.RemoteID) {
			return child.RemoteID[len(folder.RemoteID) : len(folder.RemoteID)+1]
		}
	}
	if folder.ParentRemoteID != "" && strings.HasPrefix(folder.RemoteID, folder.ParentRemoteID) && len(folder.RemoteID) > len(folder.ParentRemoteID) {
		return folder.RemoteID[len(folder.ParentRemoteID) : len(folder.ParentRemoteID)+1]
	}
	if strings.Contains(folder.RemoteID, "/") {
		return "/"
	}
	if strings.Contains(folder.RemoteID, ".") {
		return "."
	}
	return "/"
}

func imapRenamedMailbox(folder Folder, displayName, delim string) (string, error) {
	displayName = strings.TrimSpace(displayName)
	if displayName == "" {
		return "", errors.New("文件夹名称不能为空")
	}
	if delim != "" && strings.Contains(displayName, delim) {
		return "", fmt.Errorf("文件夹名称不能包含层级分隔符「%s」", delim)
	}
	if folder.ParentRemoteID != "" && delim != "" {
		return folder.ParentRemoteID + delim + displayName, nil
	}
	if i := strings.LastIndex(folder.RemoteID, delim); delim != "" && i >= 0 {
		return folder.RemoteID[:i+len(delim)] + displayName, nil
	}
	return displayName, nil
}

func (s *MailService) renameIMAPFolder(ctx context.Context, store *MailStore, acc Account, secret AccountSecret, folder Folder, displayName string) (Folder, error) {
	folders, err := store.ListFolders(acc.ID)
	if err != nil {
		return Folder{}, err
	}
	auth := imapAuthFor(acc, secret)
	delim, _ := s.getIMAPClient().GetMailboxDelimiter(ctx, auth, folder.RemoteID)
	if delim == "" {
		delim = imapMailboxDelim(folder, folders)
	}
	newName, err := imapRenamedMailbox(folder, displayName, delim)
	if err != nil {
		return Folder{}, err
	}
	if newName == folder.RemoteID {
		if err := store.RenameFolderLocal(folder.ID, displayName); err != nil {
			return Folder{}, err
		}
		return store.GetFolder(folder.ID)
	}
	if err := s.getIMAPClient().RenameMailboxTree(ctx, auth, folder.RemoteID, newName, delim); err != nil {
		return Folder{}, err
	}
	newRootID, err := store.RewriteIMAPMailbox(acc.ID, folder.ID, folder.RemoteID, newName, delim, strings.TrimSpace(displayName))
	if err != nil {
		return Folder{}, err
	}
	return store.GetFolder(newRootID)
}

func (s *MailService) deleteIMAPFolder(ctx context.Context, store *MailStore, acc Account, secret AccountSecret, folder Folder) error {
	folders, err := store.ListFolders(acc.ID)
	if err != nil {
		return err
	}
	trash, hasTrash := imapFolderByType(folders, "deleted")
	trashRemoteID := ""
	if hasTrash {
		trashRemoteID = trash.RemoteID
	}
	auth := imapAuthFor(acc, secret)
	client := s.getIMAPClient()
	delim, _ := client.GetMailboxDelimiter(ctx, auth, folder.RemoteID)
	if delim == "" {
		delim = imapMailboxDelim(folder, folders)
	}

	// 收集服务器实时下级子夹与本地已知子夹的并集，确保即使尚未同步的子夹也不会被遗漏
	localByRemote := make(map[string]Folder, len(folders))
	for _, f := range folders {
		localByRemote[f.RemoteID] = f
	}
	targetSet := map[string]struct{}{folder.RemoteID: {}}
	for _, item := range folders {
		if item.ID == folder.ID {
			continue
		}
		if _, changed := renameMailboxPath(item.RemoteID, folder.RemoteID, folder.RemoteID, delim); changed {
			targetSet[item.RemoteID] = struct{}{}
		}
	}
	if remoteSubs, sErr := client.ListSubmailboxes(ctx, auth, folder.RemoteID, delim); sErr == nil {
		for _, sub := range remoteSubs {
			targetSet[sub] = struct{}{}
		}
	}
	targets := make([]string, 0, len(targetSet))
	for name := range targetSet {
		targets = append(targets, name)
	}
	// 由深到浅处理，先清空并删子夹，再删父夹
	sort.Slice(targets, func(i, j int) bool { return len(targets[i]) > len(targets[j]) })

	movedAny := false
	for _, mailboxName := range targets {
		// 直接向服务器实时查出该夹全部未删邮件（含未同步到本地的邮件），全部安全搬入「已删除」后再删夹
		moved, err := client.MoveAllMailboxMessages(ctx, auth, mailboxName, trashRemoteID)
		if err != nil {
			return err
		}
		if moved > 0 {
			movedAny = true
		}
		if err := client.DeleteMailbox(ctx, auth, mailboxName); err != nil {
			return err
		}
		if localFld, exists := localByRemote[mailboxName]; exists {
			if err := store.DeleteFolderLocal(localFld.ID); err != nil {
				return err
			}
		}
	}
	// 若有邮件移入「已删除」，同步刷新废纸篓首页以保持本地列表一致
	if movedAny && hasTrash {
		if page, sErr := s.syncIMAPFolderPage(ctx, store, acc, secret, trash, 0, 50); sErr == nil && len(page.Messages) > 0 {
			_ = store.UpsertMessageSummaries(page.Messages)
		}
	}
	return nil
}

func (s *MailService) respondIMAPMeeting(ctx context.Context, acc Account, secret AccountSecret, summary MessageSummary, response, comment string) error {
	raw, err := s.getIMAPClient().FetchTextCalendar(ctx, imapAuthFor(acc, secret), imapRefFor(summary))
	if err != nil {
		return err
	}
	ev, ok := parseICalendarEvent(raw)
	if !ok || ev.OrganizerEmail == "" {
		return errors.New("这封邮件里没有可回应的会议邀请")
	}
	if method := strings.ToUpper(strings.TrimSpace(ev.Method)); method != "" && method != "REQUEST" {
		return errors.New("该日程消息不是会议邀请（可能为取消通知或他人回执），无需回应")
	}
	var partstat, prefix string
	switch strings.ToLower(strings.TrimSpace(response)) {
	case "accept", "accepted":
		partstat = "ACCEPTED"
		prefix = "接受: "
	case "tentative":
		partstat = "TENTATIVE"
		prefix = "暂定: "
	case "decline", "declined":
		partstat = "DECLINED"
		prefix = "谢绝: "
	default:
		return fmt.Errorf("不支持的会议回应类型：%s", response)
	}
	subject := prefix + ev.Summary
	if ev.Summary == "" {
		subject = prefix + summary.Subject
	}
	body := strings.TrimSpace(comment)
	if body == "" {
		body = "已回应会议邀请。"
	}
	ics := buildICalendarReply(ev, acc.DisplayName, acc.Email, partstat, comment)
	opts := mimeMessageOptions{
		FromName:       acc.DisplayName,
		FromEmail:      acc.Email,
		To:             []string{ev.OrganizerEmail},
		Subject:        subject,
		BodyText:       body,
		MessageID:      newOutgoingMessageID(acc.Email),
		Date:           time.Now(),
		CalendarICS:    ics,
		CalendarMethod: "REPLY",
	}
	wire := opts
	wire.OmitBcc = true
	if err := s.getSMTPClient().Send(ctx, smtpAuthFor(acc, secret), acc.Email, []string{ev.OrganizerEmail}, buildMIMEMessage(wire)); err != nil {
		return err
	}
	s.imapBG.Add(1)
	go func() {
		defer s.imapBG.Done()
		s.afterIMAPSend(acc, secret, opts, nil, "")
	}()
	return nil
}

func (s *MailService) syncIMAPInboxFromIdle(parentCtx context.Context, accountID string) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, 25*time.Second)
	defer cancel()

	var arrived []MessageSummary
	var reconciled bool
	ok := func() bool {
		unlock := s.lockIMAPAccount(accountID)
		defer unlock()
		store, err := s.ensureStore()
		if err != nil {
			return false
		}
		acc, err := store.GetAccount(accountID)
		if err != nil || acc.Paused {
			return false
		}
		secret, err := s.resolveValidSecret(ctx, acc)
		if err != nil {
			return false
		}
		folders, err := store.ListFolders(accountID)
		if err != nil {
			return false
		}
		inbox, ok := imapFolderByType(folders, "inbox")
		if !ok {
			return false
		}
		refs, err := store.ListIMAPFolderRefs(inbox.ID)
		if err != nil {
			return false
		}
		known := make(map[string]bool, len(refs))
		for _, ref := range refs {
			known[ref.RemoteID] = true
		}
		page, changed, err := s.syncIMAPFolderPageLocked(ctx, store, acc, secret, inbox, 0, 50, refs)
		if err != nil {
			return false
		}
		reconciled = changed
		if len(page.Messages) > 0 {
			if uErr := store.UpsertMessageSummaries(page.Messages); uErr != nil {
				return false
			}
			for _, msg := range page.Messages {
				if !known[msg.RemoteID] && !msg.IsRead {
					arrived = append(arrived, msg)
				}
			}
		}
		s.restorePendingStatusWritesForFolder(store, acc.ID, inbox.ID)
		_ = store.UpdateAccountSyncStatus(acc.ID, "idle", "", time.Now().UnixMilli())
		return true
	}()
	if !ok {
		return
	}
	// 释放 IMAP 账号锁后再顺带补写待同步状态队列并广播，避免锁序耦合
	s.flushPendingStatusWrites(ctx, accountID)
	if len(arrived) > 0 {
		s.RefreshDockBadge()
		s.emitMailUpdated("imap-idle")
		s.triggerAutoDecisionAsync(accountID)
		s.triggerAutoMenuBarOverviewAsync()
		s.notifyNewMessages(arrived, true)
	} else {
		s.RefreshDockBadge()
		if reconciled {
			s.emitMailUpdated("imap-reconcile")
		}
	}
}
