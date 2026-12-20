// 本文件承载 MailService 的显式写操作（发送、回复、转发、软删除、已读回写）与文件夹移动/批处理。

package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/egoist/mygo"
	"github.com/emersion/go-imap/v2"
)

// ---- 显式写操作（发送、回复、安全软删除、同步已读） ----

// PickAttachments 打开 macOS 原生文件选择面板选取待发送邮件的本地附件。
func (s *MailService) PickAttachments(ctx context.Context) ([]OutgoingAttachment, error) {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Parent:   mygo.CallerWindow(ctx),
		Title:    "选择邮件附件",
		Multiple: true,
	})
	if err != nil {
		return nil, err
	}
	return s.InspectLocalFiles(paths)
}

// InspectLocalFiles 读取本地文件元信息并校验单文件与总大小上限。
func (s *MailService) InspectLocalFiles(paths []string) ([]OutgoingAttachment, error) {
	result := make([]OutgoingAttachment, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		info, err := os.Stat(p)
		if err != nil {
			return nil, fmt.Errorf("无法读取文件 %s：%w", filepath.Base(p), err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("暂不支持直接附加文件夹：%s", info.Name())
		}
		if info.Size() > maxSingleAttachmentBytes {
			return nil, fmt.Errorf("附件「%s」超过单个 20 MB 上限", info.Name())
		}
		ct := mime.TypeByExtension(filepath.Ext(info.Name()))
		if ct == "" {
			ct = "application/octet-stream"
		}
		result = append(result, OutgoingAttachment{
			Path:        p,
			Name:        info.Name(),
			SizeBytes:   info.Size(),
			ContentType: ct,
		})
	}
	return result, nil
}

// SavePastedImage 将前端粘贴或插入的 Base64 图片安全落盘至本地缓存目录，用于撰写内联图预览与发信附件上传。
func (s *MailService) SavePastedImage(base64Data, mimeType string) (OutgoingAttachment, error) {
	store, err := s.ensureStore()
	if err != nil {
		return OutgoingAttachment{}, err
	}
	raw := strings.TrimSpace(base64Data)
	ct := strings.ToLower(strings.TrimSpace(mimeType))
	if strings.HasPrefix(raw, "data:") {
		if comma := strings.Index(raw, ","); comma > 0 {
			header := raw[5:comma]
			if semi := strings.Index(header, ";"); semi > 0 {
				if ct == "" {
					ct = strings.ToLower(strings.TrimSpace(header[:semi]))
				}
			}
			raw = raw[comma+1:]
		}
	}
	ext := ".png"
	switch ct {
	case "image/png", "":
		ct = "image/png"
		ext = ".png"
	case "image/jpeg", "image/jpg":
		ct = "image/jpeg"
		ext = ".jpg"
	case "image/gif":
		ext = ".gif"
	case "image/webp":
		ext = ".webp"
	default:
		return OutgoingAttachment{}, fmt.Errorf("不支持的图片格式：%s（仅支持 PNG/JPEG/GIF/WebP）", ct)
	}
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return OutgoingAttachment{}, fmt.Errorf("解析粘贴图片数据失败：%w", err)
	}
	if len(data) == 0 {
		return OutgoingAttachment{}, errors.New("粘贴的图片内容为空")
	}
	if int64(len(data)) > maxPastedImageBytes {
		return OutgoingAttachment{}, errors.New("单张插入图片不能超过 10 MB")
	}

	pastedDir := filepath.Join(filepath.Dir(store.attachmentDir), "pasted_images")
	if err := os.MkdirAll(pastedDir, 0o700); err != nil {
		return OutgoingAttachment{}, fmt.Errorf("创建粘贴图片目录失败：%w", err)
	}
	name := fmt.Sprintf("screenshot-%d%s", time.Now().UnixNano(), ext)
	fullPath := filepath.Join(pastedDir, name)
	if err := os.WriteFile(fullPath, data, 0o600); err != nil {
		return OutgoingAttachment{}, fmt.Errorf("保存粘贴图片失败：%w", err)
	}
	return OutgoingAttachment{
		Path:        fullPath,
		Name:        name,
		SizeBytes:   int64(len(data)),
		ContentType: ct,
	}, nil
}

func loadOutgoingAttachmentsWithInline(paths []string, inlines []InlineAttachmentInput) ([]outgoingFilePayload, error) {
	if len(paths) == 0 && len(inlines) == 0 {
		return nil, nil
	}
	var total int64
	out := make([]outgoingFilePayload, 0, len(paths)+len(inlines))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		info, err := os.Stat(p)
		if err != nil {
			return nil, fmt.Errorf("读取附件失败（%s）：%w", filepath.Base(p), err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("不能附加文件夹：%s", info.Name())
		}
		if info.Size() > maxSingleAttachmentBytes {
			return nil, fmt.Errorf("附件「%s」超过 20 MB 限制", info.Name())
		}
		total += info.Size()
		if total > maxTotalAttachmentBytes {
			return nil, errors.New("所有附件总大小超过 25 MB 限制")
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("读取附件内容失败（%s）：%w", info.Name(), err)
		}
		ct := mime.TypeByExtension(filepath.Ext(info.Name()))
		if ct == "" {
			ct = "application/octet-stream"
		}
		out = append(out, outgoingFilePayload{
			Name:        info.Name(),
			ContentType: ct,
			Data:        data,
		})
	}
	for _, inl := range inlines {
		p := strings.TrimSpace(inl.Path)
		cid := strings.TrimSpace(inl.ContentID)
		if p == "" || cid == "" {
			continue
		}
		info, err := os.Stat(p)
		if err != nil {
			return nil, fmt.Errorf("读取内联图片失败（%s）：%w", filepath.Base(p), err)
		}
		if info.IsDir() {
			continue
		}
		if info.Size() > maxPastedImageBytes {
			return nil, fmt.Errorf("内联图片「%s」超过 10 MB 限制", info.Name())
		}
		total += info.Size()
		if total > maxTotalAttachmentBytes {
			return nil, errors.New("附件与内联图片总大小超过 25 MB 限制")
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("读取内联图片内容失败（%s）：%w", info.Name(), err)
		}
		name := strings.TrimSpace(inl.Name)
		if name == "" {
			name = info.Name()
		}
		ct := strings.TrimSpace(inl.ContentType)
		if ct == "" {
			ct = mime.TypeByExtension(filepath.Ext(name))
		}
		if ct == "" {
			ct = "image/png"
		}
		out = append(out, outgoingFilePayload{
			Name:        name,
			ContentType: ct,
			Data:        data,
			IsInline:    true,
			ContentID:   cid,
		})
	}
	return out, nil
}

// resolveDraftAttachmentPayloads 按需取回续写服务器草稿时保留的附件字节。
// 仅当草稿中记录的附件（DraftAttachmentRef）尚未被前端新附件覆盖时才补入，保证续写发送不丢附件。
func (s *MailService) resolveDraftAttachmentPayloads(ctx context.Context, store *MailStore, draftID string, existing []outgoingFilePayload) ([]outgoingFilePayload, error) {
	id := strings.TrimSpace(draftID)
	if id == "" {
		return existing, nil
	}
	draft, err := store.GetLocalDraft(id)
	if err != nil || len(draft.Attachments) == 0 {
		return existing, nil
	}
	// 前端新添加的同名附件优先，避免重复
	present := make(map[string]struct{}, len(existing))
	for _, f := range existing {
		present[strings.ToLower(strings.TrimSpace(f.Name))] = struct{}{}
	}
	out := existing
	for _, ref := range draft.Attachments {
		name := strings.TrimSpace(ref.Name)
		if _, ok := present[strings.ToLower(name)]; ok {
			continue
		}
		// 明确检测到草稿附件引用缺失时，绝不能静默丢附件外发：返回错误中止发送，提醒用户重试
		if strings.TrimSpace(ref.MessageID) == "" || strings.TrimSpace(ref.RemoteID) == "" {
			return nil, fmt.Errorf("草稿附件「%s」缺少可用的服务器信息，无法取回附件，请先移除该附件后重试", name)
		}
		atts, lErr := store.ListAttachments(ref.MessageID)
		if lErr != nil {
			return nil, fmt.Errorf("读取草稿附件「%s」的本地记录失败：%w", name, lErr)
		}
		attID := ""
		for _, a := range atts {
			if strings.EqualFold(strings.TrimSpace(a.RemoteID), strings.TrimSpace(ref.RemoteID)) || strings.EqualFold(strings.TrimSpace(a.Name), name) {
				attID = a.ID
				break
			}
		}
		if attID == "" {
			return nil, fmt.Errorf("草稿附件「%s」在本地记录中不存在，无法取回附件，请先同步后重试", name)
		}
		downloaded, dErr := s.DownloadAttachment(ctx, attID)
		if dErr != nil || strings.TrimSpace(downloaded.LocalPath) == "" {
			return nil, fmt.Errorf("拉取草稿附件「%s」失败：%v，请检查网络后重试（为避免漏发附件，已中止发送）", name, dErr)
		}
		data, rErr := os.ReadFile(downloaded.LocalPath)
		if rErr != nil {
			return nil, fmt.Errorf("读取草稿附件「%s」失败：%w，请重试", name, rErr)
		}
		ct := strings.TrimSpace(downloaded.ContentType)
		if ct == "" {
			ct = strings.TrimSpace(ref.ContentType)
		}
		if ct == "" {
			ct = mime.TypeByExtension(filepath.Ext(name))
		}
		out = append(out, outgoingFilePayload{
			Name:        name,
			ContentType: ct,
			Data:        data,
		})
		present[strings.ToLower(name)] = struct{}{}
	}
	return out, nil
}

// SendMail 由用户在界面显式触发发送新邮件（支持 Markdown 渲染 HTML、内联截图、抄送、密送与附件），并自动保存副本到服务器「已发送邮件」。
func (s *MailService) SendMail(ctx context.Context, input SendMailInput) error {
	store, err := s.ensureStore()
	if err != nil {
		return err
	}
	acc, err := store.GetAccount(input.AccountID)
	if err != nil {
		return err
	}
	if acc.Paused {
		return errors.New("该账号当前已暂停使用，请在「设置 → 账号与发件人」恢复后再发信")
	}
	if acc.ReadOnlyMode {
		return errors.New("该账号当前开启了「只读保护模式」，请在「设置 → 账号与发件人」关闭只读保护后再发信")
	}
	attachments, err := loadOutgoingAttachmentsWithInline(input.AttachmentPaths, input.InlineAttachments)
	if err != nil {
		return err
	}
	attachments, err = s.resolveDraftAttachmentPayloads(ctx, store, input.DraftID, attachments)
	if err != nil {
		return err
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return err
	}
	switch acc.Provider {
	case ProviderExchangeGraph:
		err = s.graphClient.SendMessage(ctx, acc.Endpoint, secret.AccessToken, acc.DisplayName, acc.Email, input.To, input.Cc, input.Bcc, input.Subject, input.Body, input.BodyHTML, attachments)
	case ProviderExchangeEWS:
		_, err = s.runEWSDualWrite(ctx, acc,
			func(c context.Context) error {
				return s.ewsClient.SendMessage(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, acc.DisplayName, acc.Email, input.To, input.Cc, input.Bcc, input.Subject, input.Body, input.BodyHTML, attachments, input.Importance)
			},
			func(c context.Context) error {
				easSecret := s.ensureEASSecretReady(acc, secret)
				return s.getEASClient().SendMessage(c, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, acc.DisplayName, acc.Email, input.To, input.Cc, input.Bcc, input.Subject, input.Body, input.BodyHTML, attachments, s.makeEASPolicyUpdater(acc.ID, easSecret), input.Importance)
			},
		)
	case ProviderExchangeEAS:
		err = s.getEASClient().SendMessage(ctx, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, acc.DisplayName, acc.Email, input.To, input.Cc, input.Bcc, input.Subject, input.Body, input.BodyHTML, attachments, s.makeEASPolicyUpdater(acc.ID, secret), input.Importance)
	case ProviderIMAP:
		err = s.sendIMAPMail(ctx, acc, secret, input, attachments)
	default:
		err = fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}
	if err != nil {
		return err
	}
	s.cleanupDraftAfterSend(ctx, store, acc, secret, input.DraftID)
	return nil
}

// ReplyMail 由用户在界面显式触发回复或回复全部邮件（支持 HTML 正文、内联截图、密送与附件），保留原邮件会话线程。
func (s *MailService) ReplyMail(ctx context.Context, input ReplyMailInput) error {
	store, err := s.ensureStore()
	if err != nil {
		return err
	}
	summary, err := store.GetMessageSummary(input.MessageID)
	if err != nil {
		return fmt.Errorf("未找到待回复的原邮件：%w", err)
	}
	accountID := input.AccountID
	if accountID == "" {
		accountID = summary.AccountID
	}
	acc, err := store.GetAccount(accountID)
	if err != nil {
		return err
	}
	if acc.Paused {
		return errors.New("该账号当前已暂停使用，请在「设置 → 账号与发件人」恢复后再回复")
	}
	if acc.ReadOnlyMode {
		return errors.New("该账号当前开启了「只读保护模式」，请在「设置 → 账号与发件人」关闭只读保护后再回复")
	}
	attachments, err := loadOutgoingAttachmentsWithInline(input.AttachmentPaths, input.InlineAttachments)
	if err != nil {
		return err
	}
	attachments, err = s.resolveDraftAttachmentPayloads(ctx, store, input.DraftID, attachments)
	if err != nil {
		return err
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return err
	}
	switch acc.Provider {
	case ProviderExchangeGraph:
		err = s.graphClient.ReplyMessage(ctx, acc.Endpoint, secret.AccessToken, summary.RemoteID, input.ReplyAll, input.To, input.Cc, input.Bcc, input.Body, input.BodyHTML, attachments)
	case ProviderExchangeEWS:
		_, err = s.runEWSDualWrite(ctx, acc,
			func(c context.Context) error {
				if strings.HasPrefix(summary.RemoteID, "eas:") {
					return errEASOnlyTarget
				}
				return s.ewsClient.ReplyMessage(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, summary.RemoteID, input.ReplyAll, input.To, input.Cc, input.Bcc, input.Body, input.BodyHTML, attachments)
			},
			func(c context.Context) error {
				easSecret := s.ensureEASSecretReady(acc, secret)
				folder, easMsgID, resolveErr := s.resolveEASMessageTarget(c, store, acc, easSecret, summary)
				if resolveErr != nil {
					return resolveErr
				}
				replyTo, replyCc := buildEASReplyRecipients(acc.Email, summary, input.ReplyAll, input.To, input.Cc)
				replySubject := strings.TrimSpace(input.Subject)
				if replySubject == "" {
					replySubject = ensureSubjectPrefix(summary.Subject, "Re: ")
				}
				return s.getEASClient().ReplyMessage(c, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, easFolderRemoteID(folder), easMsgID, acc.DisplayName, acc.Email, replyTo, replyCc, input.Bcc, replySubject, input.Body, input.BodyHTML, attachments, s.makeEASPolicyUpdater(acc.ID, easSecret))
			},
		)
	case ProviderExchangeEAS:
		folder, fErr := store.GetFolder(summary.FolderID)
		if fErr != nil {
			err = fmt.Errorf("未找到原邮件所属目录：%w", fErr)
			break
		}
		replyTo, replyCc := buildEASReplyRecipients(acc.Email, summary, input.ReplyAll, input.To, input.Cc)
		replySubject := strings.TrimSpace(input.Subject)
		if replySubject == "" {
			replySubject = ensureSubjectPrefix(summary.Subject, "Re: ")
		}
		easMsgID := easMessageRemoteID(summary)
		if easMsgID == "" {
			err = errors.New("该邮件缺少外网通道索引，请先同步账号后重试")
			break
		}
		err = s.getEASClient().ReplyMessage(ctx, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, easFolderRemoteID(folder), easMsgID, acc.DisplayName, acc.Email, replyTo, replyCc, input.Bcc, replySubject, input.Body, input.BodyHTML, attachments, s.makeEASPolicyUpdater(acc.ID, secret))
	case ProviderIMAP:
		err = s.replyIMAPMail(ctx, store, acc, secret, summary, input, attachments)
	default:
		err = fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}
	if err != nil {
		return err
	}
	verb := "replied"
	if input.ReplyAll {
		verb = "replied_all"
	}
	_ = store.MarkMessageLastVerb(summary.ID, verb)
	s.cleanupDraftAfterSend(ctx, store, acc, secret, input.DraftID)
	return nil
}

// ForwardMail 由用户在界面显式触发转发邮件（原生保留原邮件正文与原附件，支持 HTML 转发说明、内联截图、新附件与密送）。
func (s *MailService) ForwardMail(ctx context.Context, input ForwardMailInput) error {
	store, err := s.ensureStore()
	if err != nil {
		return err
	}
	summary, err := store.GetMessageSummary(input.MessageID)
	if err != nil {
		return fmt.Errorf("未找到待转发的原邮件：%w", err)
	}
	accountID := input.AccountID
	if accountID == "" {
		accountID = summary.AccountID
	}
	acc, err := store.GetAccount(accountID)
	if err != nil {
		return err
	}
	if acc.Paused {
		return errors.New("该账号当前已暂停使用，请在「设置 → 账号与发件人」恢复后再转发")
	}
	if acc.ReadOnlyMode {
		return errors.New("该账号当前开启了「只读保护模式」，请在「设置 → 账号与发件人」关闭只读保护后再转发")
	}
	attachments, err := loadOutgoingAttachmentsWithInline(input.AttachmentPaths, input.InlineAttachments)
	if err != nil {
		return err
	}
	attachments, err = s.resolveDraftAttachmentPayloads(ctx, store, input.DraftID, attachments)
	if err != nil {
		return err
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return err
	}
	switch acc.Provider {
	case ProviderExchangeGraph:
		err = s.graphClient.ForwardMessage(ctx, acc.Endpoint, secret.AccessToken, summary.RemoteID, input.To, input.Cc, input.Bcc, input.Body, input.BodyHTML, attachments)
	case ProviderExchangeEWS:
		_, err = s.runEWSDualWrite(ctx, acc,
			func(c context.Context) error {
				if strings.HasPrefix(summary.RemoteID, "eas:") {
					return errEASOnlyTarget
				}
				return s.ewsClient.ForwardMessage(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, summary.RemoteID, input.To, input.Cc, input.Bcc, input.Body, input.BodyHTML, attachments)
			},
			func(c context.Context) error {
				easSecret := s.ensureEASSecretReady(acc, secret)
				folder, easMsgID, resolveErr := s.resolveEASMessageTarget(c, store, acc, easSecret, summary)
				if resolveErr != nil {
					return resolveErr
				}
				fwdSubject := ensureSubjectPrefix(summary.Subject, "Fwd: ")
				return s.getEASClient().ForwardMessage(c, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, easFolderRemoteID(folder), easMsgID, acc.DisplayName, acc.Email, input.To, input.Cc, input.Bcc, fwdSubject, input.Body, input.BodyHTML, attachments, s.makeEASPolicyUpdater(acc.ID, easSecret))
			},
		)
	case ProviderExchangeEAS:
		folder, fErr := store.GetFolder(summary.FolderID)
		if fErr != nil {
			err = fmt.Errorf("未找到原邮件所属目录：%w", fErr)
			break
		}
		fwdSubject := ensureSubjectPrefix(summary.Subject, "Fwd: ")
		easMsgID := easMessageRemoteID(summary)
		if easMsgID == "" {
			err = errors.New("该邮件缺少外网通道索引，请先同步账号后重试")
			break
		}
		err = s.getEASClient().ForwardMessage(ctx, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, easFolderRemoteID(folder), easMsgID, acc.DisplayName, acc.Email, input.To, input.Cc, input.Bcc, fwdSubject, input.Body, input.BodyHTML, attachments, s.makeEASPolicyUpdater(acc.ID, secret))
	case ProviderIMAP:
		err = s.forwardIMAPMail(ctx, store, acc, secret, summary, input, attachments)
	default:
		err = fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}
	if err != nil {
		return err
	}
	_ = store.MarkMessageLastVerb(summary.ID, "forwarded")
	s.cleanupDraftAfterSend(ctx, store, acc, secret, input.DraftID)
	return nil
}

// DeleteMessage 安全软删除：将服务器邮件移入「已删除邮件（废纸篓）」，绝不执行不可逆硬删除。
func (s *MailService) DeleteMessage(ctx context.Context, messageID string) error {
	store, err := s.ensureStore()
	if err != nil {
		return err
	}
	summary, err := store.GetMessageSummary(messageID)
	if err != nil {
		return err
	}
	acc, err := store.GetAccount(summary.AccountID)
	if err != nil {
		return err
	}
	if acc.Paused {
		return errors.New("该账号当前已暂停使用，请在「设置 → 账号与发件人」恢复后再删除")
	}
	if acc.ReadOnlyMode {
		return errors.New("该账号当前开启了「只读保护模式」，请在「设置 → 账号与登录」关闭只读保护后再删除")
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return err
	}
	switch acc.Provider {
	case ProviderExchangeGraph:
		err = s.graphClient.MoveToDeletedItems(ctx, acc.Endpoint, secret.AccessToken, summary.RemoteID)
	case ProviderExchangeEWS:
		_, err = s.runEWSDualWrite(ctx, acc,
			func(c context.Context) error {
				if strings.HasPrefix(summary.RemoteID, "eas:") {
					return errEASOnlyTarget
				}
				return s.ewsClient.MoveToDeletedItems(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, summary.RemoteID)
			},
			func(c context.Context) error {
				easSecret := s.ensureEASSecretReady(acc, secret)
				srcFolder, easMsgID, resolveErr := s.resolveEASMessageTarget(c, store, acc, easSecret, summary)
				if resolveErr != nil {
					return resolveErr
				}
				deletedEASID := s.findDeletedFolderRemoteID(store, acc.ID, true)
				if deletedEASID == "" {
					return errors.New("未找到服务器「已删除邮件」文件夹，请先同步目录后再删除")
				}
				srcEASID := easFolderRemoteID(srcFolder)
				if srcEASID == deletedEASID {
					return nil
				}
				_, mErr := s.getEASClient().MoveMessages(c, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, []struct{ SrcMsgID, SrcFldID string }{
					{SrcMsgID: easMsgID, SrcFldID: srcEASID},
				}, deletedEASID, s.makeEASPolicyUpdater(acc.ID, easSecret))
				return mErr
			},
		)
	case ProviderExchangeEAS:
		srcFolder, fErr := store.GetFolder(summary.FolderID)
		if fErr != nil {
			err = fmt.Errorf("未找到原邮件所属目录：%w", fErr)
			break
		}
		deletedRemoteID := s.findDeletedFolderRemoteID(store, acc.ID, true)
		if deletedRemoteID == "" {
			err = errors.New("未找到服务器「已删除邮件」文件夹，为防止不可逆删除已中止操作")
			break
		}
		easMsgID := easMessageRemoteID(summary)
		if easMsgID == "" {
			err = errors.New("该邮件缺少外网通道索引，为防止不可逆删除已中止操作，请先同步账号后重试")
			break
		}
		if srcEASID := easFolderRemoteID(srcFolder); srcEASID != deletedRemoteID {
			_, err = s.getEASClient().MoveMessages(ctx, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, []struct{ SrcMsgID, SrcFldID string }{
				{SrcMsgID: easMsgID, SrcFldID: srcEASID},
			}, deletedRemoteID, s.makeEASPolicyUpdater(acc.ID, secret))
		}
	case ProviderIMAP:
		err = s.deleteIMAPMessage(ctx, store, acc, secret, summary)
	default:
		err = fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}
	if err != nil {
		return err
	}
	if !summary.IsRead {
		store.AdjustFolderUnreadDelta(summary.FolderID, -1)
	}
	err = store.DeleteMessageLocal(messageID)
	s.RefreshDockBadge()
	return err
}

// SetMessageRead 更新本地已读/未读状态；当账号未锁定只读保护时同步至 Exchange 服务器，并联动未读计数。
func (s *MailService) SetMessageRead(ctx context.Context, messageID string, isRead bool) error {
	store, err := s.ensureStore()
	if err != nil {
		return err
	}
	prevSummary, prevErr := store.GetMessageSummary(messageID)
	if err := store.MarkLocalRead(messageID, isRead); err != nil {
		return err
	}
	if prevErr == nil && prevSummary.IsRead != isRead && !prevSummary.LocalArchived {
		// 已归档邮件不计入收件箱未读数（归档时已扣减），避免重复扣减
		if isRead {
			store.AdjustFolderUnreadDelta(prevSummary.FolderID, -1)
		} else {
			store.AdjustFolderUnreadDelta(prevSummary.FolderID, 1)
		}
		s.RefreshDockBadge()
	}
	if prevErr != nil {
		return nil
	}
	acc, err := store.GetAccount(prevSummary.AccountID)
	if err != nil {
		return err
	}
	if acc.ReadOnlyMode {
		return nil
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return fmt.Errorf("已更新本地状态，但同步至服务器失败：%w", err)
	}
	var syncErr error
	easWriteAttempted := false
	switch acc.Provider {
	case ProviderExchangeGraph:
		syncErr = s.graphClient.SetReadStatus(ctx, acc.Endpoint, secret.AccessToken, prevSummary.RemoteID, isRead)
	case ProviderExchangeEWS:
		_, syncErr = s.runEWSDualWrite(ctx, acc,
			func(c context.Context) error {
				if strings.HasPrefix(prevSummary.RemoteID, "eas:") {
					// 该邮件系外网 EAS 通道收取，EWS 无法处理（未发起任何写请求），交由调度改走 EAS
					return errEASOnlyTarget
				}
				return s.ewsClient.SetReadStatus(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, prevSummary.RemoteID, isRead)
			},
			func(c context.Context) error {
				easWriteAttempted = true
				easSecret := s.ensureEASSecretReady(acc, secret)
				folder, easMsgID, resolveErr := s.resolveEASMessageTarget(c, store, acc, easSecret, prevSummary)
				if resolveErr != nil {
					return resolveErr
				}
				_, wErr := s.easItemWriteWithSelfHealResult(c, store, acc, easSecret, folder, prevSummary, easMsgID, func(cc context.Context, fldID, syncKey, msgID string, updater func(string)) (string, error) {
					return s.getEASClient().SetReadStatus(cc, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, fldID, syncKey, msgID, isRead, updater)
				})
				return wErr
			},
		)
	case ProviderExchangeEAS:
		easWriteAttempted = true
		folder, fErr := store.GetFolder(prevSummary.FolderID)
		if fErr != nil {
			syncErr = fmt.Errorf("未找到邮件所属目录：%w", fErr)
			break
		}
		easMsgID := easMessageRemoteID(prevSummary)
		if easMsgID == "" {
			syncErr = errors.New("该邮件缺少服务器索引，请先同步账号后重试")
			break
		}
		_, syncErr = s.easItemWriteWithSelfHealResult(ctx, store, acc, secret, folder, prevSummary, easMsgID, func(cc context.Context, fldID, syncKey, msgID string, updater func(string)) (string, error) {
			return s.getEASClient().SetReadStatus(cc, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, fldID, syncKey, msgID, isRead, updater)
		})
	case ProviderIMAP:
		if acc.Paused {
			return nil
		}
		if isRead {
			syncErr = s.getIMAPClient().SetFlags(ctx, imapAuthFor(acc, secret), imapRefFor(prevSummary), []imap.Flag{imap.FlagSeen}, nil)
		} else {
			syncErr = s.getIMAPClient().SetFlags(ctx, imapAuthFor(acc, secret), imapRefFor(prevSummary), nil, []imap.Flag{imap.FlagSeen})
		}
	}
	// EAS 自愈重试/补齐 ServerId 时会刷新目录快照并 upsert 服务器旧状态（此时服务器尚未被本次回写修改），
	// 可能把本地刚设置的 is_read 覆盖回旧值；这里以用户本次操作为准重新落库，保证本地与最终服务器状态一致。
	_ = store.MarkLocalRead(messageID, isRead)
	if syncErr != nil {
		if easWriteAttempted {
			return withEASWriteHint(syncErr)
		}
		return fmt.Errorf("已更新本地状态，但同步至服务器失败：%w", syncErr)
	}
	return nil
}

// ---- 文件夹管理与邮件移动 / 批处理 ----

// CreateFolder 在账号根目录或指定父文件夹下创建新目录并同步到服务器。
func (s *MailService) CreateFolder(ctx context.Context, input CreateFolderInput) (Folder, error) {
	store, err := s.ensureStore()
	if err != nil {
		return Folder{}, err
	}
	acc, err := store.GetAccount(input.AccountID)
	if err != nil {
		return Folder{}, err
	}
	if acc.ReadOnlyMode {
		return Folder{}, errors.New("该账号已开启只读保护锁，无法在服务器创建文件夹")
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return Folder{}, err
	}

	parentRemoteID := ""
	parentEASRemoteID := ""
	if strings.TrimSpace(input.ParentFolderID) != "" {
		parent, err := store.GetFolder(input.ParentFolderID)
		if err != nil {
			return Folder{}, fmt.Errorf("未找到父文件夹：%w", err)
		}
		if parent.AccountID != acc.ID {
			return Folder{}, errors.New("父文件夹与目标账号不匹配")
		}
		parentRemoteID = parent.RemoteID
		parentEASRemoteID = easFolderRemoteID(parent)
		if syntheticEWSFolderRemoteID(parentRemoteID) || syntheticEWSFolderRemoteID(parentEASRemoteID) {
			if acc.Provider != ProviderExchangeEWS || !syntheticEWSFolderRemoteID(parent.RemoteID) {
				return Folder{}, errors.New("占位父文件夹不能作为父目录发送")
			}
			resolved, rErr := s.resolvePlaceholderParentRemoteID(ctx, acc, secret, parent)
			if rErr != nil {
				return Folder{}, rErr
			}
			parentRemoteID = resolved
			if err := store.noteResolvedFolderRemoteID(parent.ID, acc.ID, resolved); err != nil {
				return Folder{}, err
			}
		}
	}

	var created Folder
	viaEAS := false
	switch acc.Provider {
	case ProviderExchangeGraph:
		created, err = s.graphClient.CreateFolder(ctx, acc.Endpoint, secret.AccessToken, acc.ID, parentRemoteID, input.DisplayName)
	case ProviderExchangeEWS:
		viaEAS, err = s.runEWSDualWrite(ctx, acc,
			func(c context.Context) error {
				var cErr error
				created, cErr = s.ewsClient.CreateFolder(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, acc.ID, parentRemoteID, input.DisplayName)
				return cErr
			},
			func(c context.Context) error {
				if err := rejectSyntheticFolderParent(parentEASRemoteID); err != nil {
					return err
				}
				easSecret := s.ensureEASSecretReady(acc, secret)
				var cErr error
				created, cErr = s.getEASClient().CreateFolder(c, acc.ID, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, parentEASRemoteID, input.DisplayName, s.makeEASPolicyUpdater(acc.ID, easSecret))
				return cErr
			},
		)
	case ProviderExchangeEAS:
		if err := rejectSyntheticFolderParent(parentEASRemoteID); err != nil {
			return Folder{}, err
		}
		created, err = s.getEASClient().CreateFolder(ctx, acc.ID, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, parentEASRemoteID, input.DisplayName, s.makeEASPolicyUpdater(acc.ID, secret))
	case ProviderIMAP:
		var mailbox string
		mailbox, err = s.getIMAPClient().CreateFolder(ctx, imapAuthFor(acc, secret), parentRemoteID, input.DisplayName)
		if err == nil {
			created = Folder{
				ID:             folderLocalID(acc.ID, mailbox),
				AccountID:      acc.ID,
				RemoteID:       mailbox,
				ParentRemoteID: parentRemoteID,
				DisplayName:    strings.TrimSpace(input.DisplayName),
				FolderType:     "custom",
			}
		}
	default:
		err = fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}
	if err != nil {
		return Folder{}, err
	}
	if hasEASFallback(acc) {
		merged, mErr := store.UpsertFoldersDual(acc.ID, []Folder{created}, viaEAS)
		if mErr != nil {
			return Folder{}, mErr
		}
		if len(merged) > 0 {
			return merged[0], nil
		}
		return created, nil
	}
	if err := store.UpsertFolders([]Folder{created}); err != nil {
		return Folder{}, err
	}
	return created, nil
}

// RenameFolder 重命名自定义文件夹并同步至服务器（禁止重命名收件箱/已发送等系统默认目录）。
func (s *MailService) RenameFolder(ctx context.Context, input RenameFolderInput) (Folder, error) {
	store, err := s.ensureStore()
	if err != nil {
		return Folder{}, err
	}
	folder, err := store.GetFolder(input.FolderID)
	if err != nil {
		return Folder{}, err
	}
	if folder.FolderType != "custom" {
		return Folder{}, errors.New("系统默认文件夹不允许重命名")
	}
	acc, err := store.GetAccount(folder.AccountID)
	if err != nil {
		return Folder{}, err
	}
	if acc.ReadOnlyMode {
		return Folder{}, errors.New("该账号已开启只读保护锁，无法重命名文件夹")
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return Folder{}, err
	}
	switch acc.Provider {
	case ProviderExchangeGraph:
		err = s.graphClient.RenameFolder(ctx, acc.Endpoint, secret.AccessToken, folder.RemoteID, input.DisplayName)
	case ProviderExchangeEWS:
		_, err = s.runEWSDualWrite(ctx, acc,
			func(c context.Context) error {
				return s.ewsClient.RenameFolder(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, folder.RemoteID, input.DisplayName)
			},
			func(c context.Context) error {
				easSecret := s.ensureEASSecretReady(acc, secret)
				fldEASID := easFolderRemoteID(folder)
				parentEASID := ""
				if folder.ParentRemoteID != "" {
					if allFolders, lErr := store.ListFolders(acc.ID); lErr == nil {
						for _, f := range allFolders {
							if f.RemoteID == folder.ParentRemoteID {
								parentEASID = easFolderRemoteID(f)
								break
							}
						}
					}
				}
				return s.getEASClient().RenameFolder(c, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, fldEASID, parentEASID, input.DisplayName, s.makeEASPolicyUpdater(acc.ID, easSecret))
			},
		)
	case ProviderExchangeEAS:
		parentEASID := ""
		if folder.ParentRemoteID != "" {
			if allFolders, lErr := store.ListFolders(acc.ID); lErr == nil {
				for _, f := range allFolders {
					if f.RemoteID == folder.ParentRemoteID {
						parentEASID = easFolderRemoteID(f)
						break
					}
				}
			}
		}
		err = s.getEASClient().RenameFolder(ctx, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, easFolderRemoteID(folder), parentEASID, input.DisplayName, s.makeEASPolicyUpdater(acc.ID, secret))
	case ProviderIMAP:
		renamed, rErr := s.renameIMAPFolder(ctx, store, acc, secret, folder, input.DisplayName)
		if rErr != nil {
			return Folder{}, rErr
		}
		return renamed, nil
	default:
		err = fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}
	if err != nil {
		return Folder{}, err
	}
	if err := store.RenameFolderLocal(folder.ID, input.DisplayName); err != nil {
		return Folder{}, err
	}
	return store.GetFolder(folder.ID)
}

// DeleteFolder 安全删除自定义文件夹（严禁删除收件箱/已发送/草稿/垃圾邮件/已删除邮件等系统目录）。
func (s *MailService) DeleteFolder(ctx context.Context, input DeleteFolderInput) error {
	store, err := s.ensureStore()
	if err != nil {
		return err
	}
	folder, err := store.GetFolder(input.FolderID)
	if err != nil {
		return err
	}
	if folder.FolderType != "custom" {
		return errors.New("系统默认文件夹受保护，禁止删除")
	}
	acc, err := store.GetAccount(folder.AccountID)
	if err != nil {
		return err
	}
	if acc.ReadOnlyMode {
		return errors.New("该账号已开启只读保护锁，无法删除文件夹")
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return err
	}
	switch acc.Provider {
	case ProviderExchangeGraph:
		err = s.graphClient.DeleteFolder(ctx, acc.Endpoint, secret.AccessToken, folder.RemoteID)
	case ProviderExchangeEWS:
		_, err = s.runEWSDualWrite(ctx, acc,
			func(c context.Context) error {
				return s.ewsClient.DeleteFolder(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, folder.RemoteID)
			},
			func(c context.Context) error {
				easSecret := s.ensureEASSecretReady(acc, secret)
				deletedEASID := s.findDeletedFolderRemoteID(store, acc.ID, true)
				return s.getEASClient().DeleteFolder(c, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, easFolderRemoteID(folder), deletedEASID, folder.DisplayName, s.makeEASPolicyUpdater(acc.ID, easSecret))
			},
		)
	case ProviderExchangeEAS:
		deletedRemoteID := s.findDeletedFolderRemoteID(store, acc.ID, true)
		err = s.getEASClient().DeleteFolder(ctx, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, easFolderRemoteID(folder), deletedRemoteID, folder.DisplayName, s.makeEASPolicyUpdater(acc.ID, secret))
	case ProviderIMAP:
		return s.deleteIMAPFolder(ctx, store, acc, secret, folder)
	default:
		err = fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}
	if err != nil {
		return err
	}
	return store.DeleteFolderLocal(folder.ID)
}

// MoveMessages 将单封或批量邮件移动到同账号下的目标文件夹（支持拖拽归类与右键移动）。
func (s *MailService) MoveMessages(ctx context.Context, input MoveMessagesInput) (int, error) {
	if len(input.MessageIDs) == 0 {
		return 0, nil
	}
	store, err := s.ensureStore()
	if err != nil {
		return 0, err
	}
	targetFolder, err := store.GetFolder(input.TargetFolderID)
	if err != nil {
		return 0, fmt.Errorf("未找到目标文件夹：%w", err)
	}
	acc, err := store.GetAccount(targetFolder.AccountID)
	if err != nil {
		return 0, err
	}
	if acc.ReadOnlyMode {
		return 0, errors.New("该账号已开启只读保护锁，无法移动服务器邮件")
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return 0, err
	}

	// 仅筛选属于同一账号且当前不在目标文件夹的邮件
	var validMsgs []MessageSummary
	for _, mid := range input.MessageIDs {
		m, gErr := store.GetMessageSummary(mid)
		if gErr != nil {
			continue
		}
		if m.AccountID != targetFolder.AccountID {
			return 0, errors.New("仅支持在同一邮箱账号内的文件夹之间移动邮件")
		}
		if m.FolderID == targetFolder.ID {
			continue
		}
		validMsgs = append(validMsgs, m)
	}
	if len(validMsgs) == 0 {
		return 0, nil
	}

	switch acc.Provider {
	case ProviderExchangeEWS:
		if syntheticEWSFolderRemoteID(targetFolder.RemoteID) {
			return 0, errors.New("目标文件夹尚未取得服务器 FolderId，请先同步目录后再移动")
		}
		var idMap map[string]string
		// 记录 EAS 闭包中动态解析出的 ServerId（老内网邮件初始 EASRemoteID 可能为空，经 resolveEASMessageTarget 补齐）
		resolvedEASIDs := make(map[string]string, len(validMsgs))
		viaEAS, mErr := s.runEWSDualWrite(ctx, acc,
			func(c context.Context) error {
				remoteIDs := make([]string, 0, len(validMsgs))
				for _, m := range validMsgs {
					if strings.HasPrefix(m.RemoteID, "eas:") {
						return errEASOnlyTarget
					}
					remoteIDs = append(remoteIDs, m.RemoteID)
				}
				var eErr error
				idMap, eErr = s.ewsClient.MoveMessages(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, remoteIDs, targetFolder.RemoteID)
				return eErr
			},
			func(c context.Context) error {
				easSecret := s.ensureEASSecretReady(acc, secret)
				targetEASID := easFolderRemoteID(targetFolder)
				if targetEASID == "" {
					return errors.New("目标文件夹缺少外网 EAS 索引，请先点击同步后再移动")
				}
				items := make([]struct{ SrcMsgID, SrcFldID string }, 0, len(validMsgs))
				for _, m := range validMsgs {
					srcFld, easMsgID, resolveErr := s.resolveEASMessageTarget(c, store, acc, easSecret, m)
					if resolveErr != nil {
						return resolveErr
					}
					resolvedEASIDs[m.ID] = easMsgID
					items = append(items, struct{ SrcMsgID, SrcFldID string }{
						SrcMsgID: easMsgID,
						SrcFldID: easFolderRemoteID(srcFld),
					})
				}
				var eErr error
				idMap, eErr = s.getEASClient().MoveMessages(c, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, items, targetEASID, s.makeEASPolicyUpdater(acc.ID, easSecret))
				return eErr
			},
		)
		if mErr != nil {
			return 0, mErr
		}
		for _, m := range validMsgs {
			key := m.RemoteID
			if viaEAS {
				// 优先用本次动态解析出的 ServerId 查映射，否则老内网邮件（初始无 EASRemoteID）会丢失新 eas_remote_id
				key = resolvedEASIDs[m.ID]
				if key == "" {
					key = easMessageRemoteID(m)
				}
			}
			newRemote := idMap[key]
			_ = store.MoveMessageLocalDual(m.ID, targetFolder.ID, newRemote, viaEAS)
			if !m.IsRead {
				store.AdjustFolderUnreadDelta(m.FolderID, -1)
				store.AdjustFolderUnreadDelta(targetFolder.ID, 1)
			}
		}
	case ProviderExchangeGraph:
		for _, m := range validMsgs {
			newRemote, mErr := s.graphClient.MoveMessage(ctx, acc.Endpoint, secret.AccessToken, m.RemoteID, targetFolder.RemoteID)
			if mErr != nil {
				return 0, mErr
			}
			_ = store.MoveMessageLocal(m.ID, targetFolder.ID, newRemote)
			if !m.IsRead {
				store.AdjustFolderUnreadDelta(m.FolderID, -1)
				store.AdjustFolderUnreadDelta(targetFolder.ID, 1)
			}
		}
	case ProviderExchangeEAS:
		targetEASID := easFolderRemoteID(targetFolder)
		if targetEASID == "" {
			return 0, errors.New("目标文件夹缺少外网 EAS 索引，请先点击同步后再移动")
		}
		items := make([]struct{ SrcMsgID, SrcFldID string }, 0, len(validMsgs))
		for _, m := range validMsgs {
			srcFld, fErr := store.GetFolder(m.FolderID)
			if fErr != nil {
				return 0, fmt.Errorf("未找到邮件所属目录：%w", fErr)
			}
			srcEASID := easFolderRemoteID(srcFld)
			easID := easMessageRemoteID(m)
			if srcEASID == "" || easID == "" {
				return 0, errors.New("部分邮件缺少外网 EAS 索引，请先点击同步账号后再移动")
			}
			items = append(items, struct{ SrcMsgID, SrcFldID string }{
				SrcMsgID: easID,
				SrcFldID: srcEASID,
			})
		}
		if len(items) == 0 {
			return 0, errors.New("没有可移动的邮件")
		}
		idMap, mErr := s.getEASClient().MoveMessages(ctx, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, items, targetEASID, s.makeEASPolicyUpdater(acc.ID, secret))
		if mErr != nil {
			return 0, mErr
		}
		for _, m := range validMsgs {
			newRemote := idMap[easMessageRemoteID(m)]
			_ = store.MoveMessageLocalDual(m.ID, targetFolder.ID, newRemote, true)
			if !m.IsRead {
				store.AdjustFolderUnreadDelta(m.FolderID, -1)
				store.AdjustFolderUnreadDelta(targetFolder.ID, 1)
			}
		}
	case ProviderIMAP:
		for _, m := range validMsgs {
			if mErr := s.moveIMAPMessage(ctx, store, acc, secret, m, targetFolder); mErr != nil {
				return 0, mErr
			}
			if !m.IsRead {
				store.AdjustFolderUnreadDelta(m.FolderID, -1)
				store.AdjustFolderUnreadDelta(targetFolder.ID, 1)
			}
		}
	default:
		return 0, fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}

	s.RefreshDockBadge()
	return len(validMsgs), nil
}

// BatchSetRead 批量标记邮件为已读或未读。
func (s *MailService) BatchSetRead(ctx context.Context, input BatchReadInput) error {
	for _, id := range input.MessageIDs {
		if err := s.SetMessageRead(ctx, id, input.IsRead); err != nil {
			return err
		}
	}
	return nil
}

// BatchDeleteMessages 批量安全软删除（逐封移入服务器「已删除邮件」）。
func (s *MailService) BatchDeleteMessages(ctx context.Context, input BatchDeleteInput) error {
	for _, id := range input.MessageIDs {
		if err := s.DeleteMessage(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// alignFoldersToStoredIDs 把本次同步看到的目录改成数据库里同一 remote id 的实际 id。
func alignFoldersToStoredIDs(stored, incoming []Folder) []Folder {
	byRemote := make(map[string]string, len(stored))
	for _, folder := range stored {
		remoteID := strings.TrimSpace(folder.RemoteID)
		if remoteID == "" || folder.ID == "" {
			continue
		}
		byRemote[remoteID] = folder.ID
	}
	out := make([]Folder, len(incoming))
	copy(out, incoming)
	for i := range out {
		if id := byRemote[strings.TrimSpace(out[i].RemoteID)]; id != "" {
			out[i].ID = id
		}
	}
	return out
}
