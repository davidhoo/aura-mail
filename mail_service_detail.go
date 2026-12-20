// 本文件承载 MailService 的 L2 正文按需拉取/LRU 缓存与 L3 附件下载/预览逻辑。

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"image/png"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/egoist/mygo"
	"golang.org/x/image/tiff"
)

// ---- L2 正文按需拉取与 LRU 缓存 ----

func addressListHasEmail(list []EmailAddress) bool {
	for _, item := range list {
		if normalizeRecipientSMTPEmail(item.Email) != "" {
			return true
		}
	}
	return false
}

func cloneAddressesNormalized(list []EmailAddress) []EmailAddress {
	if len(list) == 0 {
		return []EmailAddress{}
	}
	out := make([]EmailAddress, 0, len(list))
	for _, item := range list {
		email := normalizeRecipientSMTPEmail(item.Email)
		name := strings.TrimSpace(item.Name)
		if name == "" && email == "" {
			continue
		}
		out = append(out, EmailAddress{Name: item.Name, Email: email})
	}
	return out
}

// mergeSiblingRecipientList 按目标条目逐项补空：保留目标全部原有条目与已解析邮箱，
// 仅在顺序、长度、唯一姓名一致且无邮箱冲突时填补缺邮箱条目；目标为空时才整体采纳已解析副本。
func mergeSiblingRecipientList(target, source []EmailAddress) []EmailAddress {
	if len(source) == 0 || !addressListHasEmail(source) {
		return target
	}
	if len(target) == 0 {
		return cloneAddressesNormalized(source)
	}
	if len(target) != len(source) {
		return target
	}
	counts := make(map[string]int, len(target))
	for i := range target {
		na := strings.TrimSpace(target[i].Name)
		nb := strings.TrimSpace(source[i].Name)
		if na == "" || nb == "" || !strings.EqualFold(na, nb) {
			return target
		}
		ea := normalizeRecipientSMTPEmail(target[i].Email)
		eb := normalizeRecipientSMTPEmail(source[i].Email)
		if ea != "" && eb != "" && !strings.EqualFold(ea, eb) {
			return target
		}
		counts[strings.ToLower(na)]++
	}
	out := append([]EmailAddress(nil), target...)
	for i := range out {
		ea := normalizeRecipientSMTPEmail(out[i].Email)
		eb := normalizeRecipientSMTPEmail(source[i].Email)
		key := strings.ToLower(strings.TrimSpace(out[i].Name))
		if ea == "" && eb != "" && counts[key] == 1 {
			out[i].Email = eb
		}
	}
	return out
}

// mergeUpsertedRecipientList 用于 L1 摘要覆盖写入时保护已有有效邮箱与纯占位条目（严守 #32：空 DisplayTo 不覆盖已回填地址）。
func mergeUpsertedRecipientList(existing, incoming []EmailAddress) []EmailAddress {
	if len(incoming) == 0 && len(existing) > 0 {
		return existing
	}
	if addressListHasEmail(existing) {
		if !addressListHasEmail(incoming) {
			return existing
		}
		if len(incoming) < len(existing) && missingRecipientEmail(existing, nil) {
			return mergeSiblingRecipientList(existing, incoming)
		}
		return adoptRemoteRecipientListChecked(existing, incoming, false)
	}
	return nonNilAddresses(incoming)
}

func adoptRemoteRecipientList(local, remote []EmailAddress) []EmailAddress {
	return adoptRemoteRecipientListChecked(local, remote, false)
}

// 同一封邮件再次补拉时，仅在顺序、长度与姓名均一致且不重名时保留已知有效地址；
// 当本次远端目录查找失败或已有未解析占位与有效地址混合时，绝不通过删除条目凑成完整列表。
func adoptRemoteRecipientListChecked(local, remote []EmailAddress, lookupFailed bool) []EmailAddress {
	if len(remote) == 0 || (!addressListHasEmail(remote) && addressListHasEmail(local)) {
		return local
	}
	if lookupFailed && len(local) > 0 && len(remote) != len(local) {
		return mergeSiblingRecipientList(local, remote)
	}
	if addressListHasEmail(local) && len(remote) < len(local) && missingRecipientEmail(local, nil) {
		return mergeSiblingRecipientList(local, remote)
	}
	out := append([]EmailAddress(nil), remote...)
	if !addressListHasEmail(local) || len(local) != len(out) {
		return out
	}
	counts := make(map[string]int, len(out))
	for i, item := range out {
		na := strings.TrimSpace(item.Name)
		nb := strings.TrimSpace(local[i].Name)
		if na != nb {
			if lookupFailed {
				return local
			}
			return out
		}
		ea := normalizeRecipientSMTPEmail(item.Email)
		eb := normalizeRecipientSMTPEmail(local[i].Email)
		if ea != "" && eb != "" && !strings.EqualFold(ea, eb) {
			if lookupFailed {
				return local
			}
			return out
		}
		counts[strings.ToLower(na)]++
	}
	for i, item := range out {
		na := strings.TrimSpace(item.Name)
		ea := normalizeRecipientSMTPEmail(item.Email)
		eb := normalizeRecipientSMTPEmail(local[i].Email)
		if ea == "" && na != "" && counts[strings.ToLower(na)] == 1 && eb != "" {
			out[i].Email = eb
		}
	}
	return out
}

func columnNeedsBackfill(list []EmailAddress) bool {
	return len(list) == 0 || missingRecipientEmail(list, nil)
}

func missingRecipientEmail(to, cc []EmailAddress) bool {
	for _, list := range [][]EmailAddress{to, cc} {
		for _, r := range list {
			if isExchangeDN(r.Email) || (strings.TrimSpace(r.Name) != "" && normalizeRecipientSMTPEmail(r.Email) == "") {
				return true
			}
		}
	}
	return false
}

const recipientFetchWarning = "收件人地址获取不完整"

func applyMessageRecipients(store *MailStore, summary *MessageSummary, remote RemoteBodyResult) ([]string, string) {
	finalTo, finalCc, finalChecked, syncedIDs, err := store.ApplyMessageRecipientsTx(
		summary.ID,
		remote.To,
		remote.Cc,
		remote.RecipientLookupFailed,
	)
	if err != nil {
		summary.To = adoptRemoteRecipientListChecked(summary.To, remote.To, remote.RecipientLookupFailed)
		summary.Cc = adoptRemoteRecipientListChecked(summary.Cc, remote.Cc, remote.RecipientLookupFailed)
		return nil, "收件人地址未能保存到本机"
	}
	summary.To = finalTo
	summary.Cc = finalCc
	if !finalChecked {
		return syncedIDs, recipientFetchWarning
	}
	return syncedIDs, ""
}

func (s *MailService) healCachedRecipients(ctx context.Context, store *MailStore, summary *MessageSummary) ([]string, string) {
	var siblingIDs []string
	if columnNeedsBackfill(summary.To) || columnNeedsBackfill(summary.Cc) {
		checkedRecently, ids, err := store.HealRecipientsFromSiblings(summary)
		if err == nil {
			siblingIDs = ids
			if !missingRecipientEmail(summary.To, summary.Cc) || checkedRecently {
				return siblingIDs, ""
			}
		}
	}
	if !missingRecipientEmail(summary.To, summary.Cc) {
		if len(siblingIDs) == 0 && (addressListHasEmail(summary.To) || addressListHasEmail(summary.Cc)) {
			siblingIDs = store.ConfirmedSiblingIDs(summary.ID)
		}
		return siblingIDs, ""
	}
	if store.recipientsRecentlyChecked(summary.ID) {
		if len(siblingIDs) == 0 && (addressListHasEmail(summary.To) || addressListHasEmail(summary.Cc)) {
			siblingIDs = store.ConfirmedSiblingIDs(summary.ID)
		}
		return siblingIDs, ""
	}
	failReconcile := func() ([]string, string) {
		if healthy, ids, err := store.ReconcileFailedRecipientHeal(summary); err == nil {
			if healthy {
				return ids, ""
			}
			return ids, recipientFetchWarning
		}
		return siblingIDs, recipientFetchWarning
	}
	acc, err := store.GetAccount(summary.AccountID)
	if err != nil || acc.Paused {
		return failReconcile()
	}
	healCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	secret, err := s.resolveValidSecret(healCtx, acc)
	if err != nil {
		return failReconcile()
	}
	remote, _, err := s.fetchRemoteMessage(healCtx, store, acc, secret, *summary, true)
	if err != nil {
		return failReconcile()
	}
	return applyMessageRecipients(store, summary, remote)
}

// GetMessageDetail 获取邮件完整详情：命中本地 L2 缓存则秒开，未命中则按需拉取正文与附件清单，并解析 cid: 内嵌图片与同主题会话脉络。
func (s *MailService) GetMessageDetail(ctx context.Context, messageID string) (MessageDetail, error) {
	store, err := s.ensureStore()
	if err != nil {
		return MessageDetail{}, err
	}
	summary, err := store.GetMessageSummary(messageID)
	if err != nil {
		return MessageDetail{}, err
	}
	if aiMeta, ok, aErr := store.GetMessageAIMeta(messageID); aErr == nil && ok {
		cp := aiMeta
		summary.AI = &cp
	}
	if bodyType, bodyHTML, bodyText, ok, err := store.GetCachedBodyChecked(messageID, summary); err == nil && ok {
		syncedIDs, warning := s.healCachedRecipients(ctx, store, &summary)
		atts, _ := store.ListAttachments(messageID)
		threadMsgs, _ := store.ListConversationMessages(summary.AccountID, summary.ConversationID, summary.ID)
		summary.BodyCached = true
		if bodyType == "html" && htmlHasUnresolvedInlineImages(bodyHTML) {
			bodyHTML = s.resolveInlineCIDImages(ctx, summary, bodyHTML, atts)
		}
		return MessageDetail{
			MessageSummary:    summary,
			RecipientWarning:  warning,
			SyncedSiblingIDs:  syncedIDs,
			BodyType:          bodyType,
			BodyHTML:          bodyHTML,
			BodyText:          bodyText,
			Attachments:       atts,
			Bcc:               store.GetCachedBodyBcc(messageID),
			ThreadMessages:    threadMsgs,
			FetchedFromRemote: false,
		}, nil
	}

	acc, err := store.GetAccount(summary.AccountID)
	if err != nil {
		return MessageDetail{}, err
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return MessageDetail{}, err
	}

	remote, viaEAS, err := s.fetchRemoteMessage(ctx, store, acc, secret, summary, false)
	if err != nil {
		return MessageDetail{}, err
	}
	if !viaEAS && checkFetchedBodyOwnership(summary, remote, false) == easOwnershipMismatch {
		return MessageDetail{}, errors.New("服务器返回的邮件正文/附件与本地摘要归属不一致，已拒绝写入缓存，请刷新同步后重试")
	}
	if err := store.saveFetchedBody(summary, remote, viaEAS, acc.MaxBodyCacheMB); err != nil {
		return MessageDetail{}, err
	}
	var syncedIDs []string
	warning := ""
	if len(remote.To) > 0 || len(remote.Cc) > 0 || acc.Provider == ProviderExchangeEWS || missingRecipientEmail(summary.To, summary.Cc) {
		syncedIDs, warning = applyMessageRecipients(store, &summary, remote)
	} else if addressListHasEmail(summary.To) || addressListHasEmail(summary.Cc) {
		syncedIDs = store.ConfirmedSiblingIDs(summary.ID)
	}
	if remote.IsAutomated {
		_ = store.SetMessageAutomated(summary.ID, true)
	}
	if len(remote.Attachments) > 0 {
		_ = store.UpsertAttachments(summary.ID, remote.Attachments)
	}
	atts, _ := store.ListAttachments(summary.ID)
	threadMsgs, _ := store.ListConversationMessages(summary.AccountID, summary.ConversationID, summary.ID)
	summary.BodyCached = true
	renderedHTML := remote.BodyHTML
	if remote.BodyType == "html" && htmlHasUnresolvedInlineImages(renderedHTML) {
		renderedHTML = s.resolveInlineCIDImages(ctx, summary, renderedHTML, atts)
	}
	return MessageDetail{
		MessageSummary:    summary,
		RecipientWarning:  warning,
		SyncedSiblingIDs:  syncedIDs,
		BodyType:          remote.BodyType,
		BodyHTML:          renderedHTML,
		BodyText:          remote.BodyText,
		Attachments:       atts,
		Bcc:               remote.Bcc,
		ThreadMessages:    threadMsgs,
		FetchedFromRemote: true,
	}, nil
}

func (s *MailService) fetchRemoteMessage(
	ctx context.Context,
	store *MailStore,
	acc Account,
	secret AccountSecret,
	summary MessageSummary,
	recipientsOnly bool,
) (RemoteBodyResult, bool, error) {
	var (
		viaEAS bool
		remote RemoteBodyResult
		err    error
	)
	switch acc.Provider {
	case ProviderExchangeGraph:
		remote, err = s.graphClient.FetchMessageBody(ctx, acc.Endpoint, summary.ID, summary.RemoteID, secret.AccessToken)
	case ProviderExchangeEWS:
		viaEAS, err = s.runEWSDual(ctx, acc,
			func(c context.Context) error {
				if strings.HasPrefix(summary.RemoteID, "eas:") {
					// 刚切回内网且该邮件是外网收的，先回退走 EAS 或提示同步
					return errors.New("dial tcp fallback")
				}
				var eErr error
				if recipientsOnly {
					remote, eErr = s.ewsClient.FetchMessageRecipients(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, summary.RemoteID)
				} else {
					remote, eErr = s.ewsClient.FetchMessageBody(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, summary.ID, summary.RemoteID)
				}
				return eErr
			},
			func(c context.Context) error {
				easSecret := s.ensureEASSecretReady(acc, secret)
				var eErr error
				remote, eErr = s.fetchEASMessageBodyWithSelfHeal(c, store, acc, easSecret, summary)
				return eErr
			},
		)
	case ProviderExchangeEAS:
		viaEAS = true
		remote, err = s.fetchEASMessageBodyWithSelfHeal(ctx, store, acc, secret, summary)
	case ProviderIMAP:
		remote, err = s.getIMAPClient().FetchMessageBody(ctx, imapAuthFor(acc, secret), summary.ID, imapRefFor(summary))
	default:
		err = fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}
	return remote, viaEAS, err
}

const missingInlineImageSVG = `<svg xmlns="http://www.w3.org/2000/svg" width="178" height="60" viewBox="0 0 178 60"><rect width="178" height="60" rx="8" fill="#f4f4f5"/><g fill="none" stroke="#a1a1aa" stroke-width="1.6" stroke-linejoin="round" transform="translate(16,18)"><rect x="0.8" y="3" width="22.4" height="18" rx="2"/><circle cx="8" cy="9" r="1.8" fill="#a1a1aa" stroke="none"/><path d="M1.5 17.5l5.2-4.4 3.6 2.8 2.8-2.2 7.4 5.2"/></g><text x="50" y="36" fill="#71717a" font-size="13" font-family="-apple-system,PingFang SC,sans-serif">图片未随邮件附带</text></svg>`

var (
	missingInlineImageSrc = "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(missingInlineImageSVG))
	inlineImgTagPattern   = regexp.MustCompile(`(?i)<img\b[^>]*>`)
	inlineVMLImagePattern = regexp.MustCompile(`(?i)<v:imagedata\b[^>]*>`)
	inlineSrcAttrPattern  = regexp.MustCompile(`(?i)\bsrc\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'>]+))`)
	outlookCIDSpanPattern = regexp.MustCompile(`(?i)<span\b[^>]*\bid\s*=\s*["']cid:([^"']+)["'][^>]*>\s*&lt;\s*([^<&]+?)\s*&gt;\s*</span>`)
	cidImageAnchorPattern = regexp.MustCompile(`(?is)<a\b[^>]*\bhref\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))[^>]*>(.*?)</a>`)
	anchorTagStripPattern = regexp.MustCompile(`(?s)<[^>]*>`)
)

func htmlHasUnresolvedInlineImages(htmlBody string) bool {
	lower := strings.ToLower(htmlBody)
	return strings.Contains(lower, "cid:") || strings.Contains(lower, "file:")
}

// resolveInlineCIDImages 把正文里的 cid:、file:// 图片，以及指向图片附件的 cid 链接换成可显示的 data URI。
// TIFF 会转成 PNG。对不上附件字节的本地路径改为说明图片未随邮件附带。
func (s *MailService) resolveInlineCIDImages(ctx context.Context, _ MessageSummary, htmlBody string, atts []AttachmentMeta) string {
	if !htmlHasUnresolvedInlineImages(htmlBody) {
		return htmlBody
	}
	return applyInlineImageSources(htmlBody, s.inlineImageDataURIs(ctx, htmlBody, atts))
}

func (s *MailService) inlineImageDataURIs(ctx context.Context, htmlBody string, atts []AttachmentMeta) map[string]string {
	if len(atts) == 0 {
		return nil
	}
	lowerHTML := strings.ToLower(htmlBody)
	byKey := map[string]string{}
	clashes := map[string]struct{}{}
	for _, att := range atts {
		if att.SizeBytes > maxInlineImageBytes {
			continue
		}
		keys := inlineImageKeys(att)
		if !htmlReferencesAnyKey(lowerHTML, keys) {
			continue
		}
		data := s.readInlineAttachmentBytes(ctx, att)
		if len(data) == 0 {
			continue
		}
		ct := inlineImageContentType(att, data)
		displayCT, displayBytes := displayInlineImage(ct, data)
		if displayCT == "" || len(displayBytes) == 0 {
			continue
		}
		uri := "data:" + displayCT + ";base64," + base64.StdEncoding.EncodeToString(displayBytes)
		for _, key := range keys {
			addInlineImageKey(byKey, clashes, key, uri)
		}
	}
	return byKey
}

func (s *MailService) readInlineAttachmentBytes(ctx context.Context, att AttachmentMeta) []byte {
	if att.Downloaded && att.LocalPath != "" {
		if raw, err := os.ReadFile(att.LocalPath); err == nil && len(raw) > 0 {
			return raw
		}
	}
	if strings.TrimSpace(att.ID) == "" {
		return nil
	}
	downloaded, err := s.DownloadAttachment(ctx, att.ID)
	if err != nil || downloaded.LocalPath == "" {
		return nil
	}
	raw, err := os.ReadFile(downloaded.LocalPath)
	if err != nil {
		return nil
	}
	return raw
}

func inlineImageKeys(att AttachmentMeta) []string {
	var keys []string
	push := func(raw string) {
		raw = strings.TrimSpace(strings.Trim(raw, "<>"))
		if raw == "" {
			return
		}
		keys = append(keys, raw)
		if base := fileURLBase(raw); base != "" && !strings.EqualFold(base, raw) {
			keys = append(keys, base)
		}
		if i := strings.Index(raw, "@"); i > 0 {
			keys = append(keys, raw[:i])
		}
	}
	push(att.ContentID)
	push(att.Name)
	push(att.ContentLocation)
	return keys
}

func htmlReferencesAnyKey(lowerHTML string, keys []string) bool {
	for _, key := range keys {
		key = strings.ToLower(strings.TrimSpace(key))
		if len(key) >= 3 && strings.Contains(lowerHTML, key) {
			return true
		}
	}
	return false
}

func addInlineImageKey(dst map[string]string, clashes map[string]struct{}, key, uri string) {
	key = strings.ToLower(strings.TrimSpace(strings.Trim(key, "<>")))
	if len(key) < 3 || uri == "" {
		return
	}
	if _, clash := clashes[key]; clash {
		return
	}
	if prev, ok := dst[key]; ok && prev != uri {
		delete(dst, key)
		clashes[key] = struct{}{}
		return
	}
	dst[key] = uri
}

func inlineImageContentType(att AttachmentMeta, data []byte) string {
	ct := strings.TrimSpace(att.ContentType)
	if i := strings.Index(ct, ";"); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	if strings.HasPrefix(strings.ToLower(ct), "image/") {
		return ct
	}
	if len(data) > 0 {
		detected := http.DetectContentType(data)
		if i := strings.Index(detected, ";"); i >= 0 {
			detected = detected[:i]
		}
		if strings.HasPrefix(detected, "image/") {
			return detected
		}
	}
	for _, name := range []string{att.Name, fileURLBase(att.ContentLocation)} {
		ext := strings.ToLower(filepath.Ext(name))
		if ext == "" || ext == ".tmp" {
			continue
		}
		if guessed := mime.TypeByExtension(ext); strings.HasPrefix(guessed, "image/") {
			return guessed
		}
	}
	return ""
}

// displayInlineImage 把网页视图无法绘制的 TIFF 转成 PNG，其余可显示的图片保持原格式。
func displayInlineImage(ct string, data []byte) (string, []byte) {
	if len(data) == 0 {
		return "", nil
	}
	norm := strings.ToLower(strings.TrimSpace(ct))
	if i := strings.Index(norm, ";"); i >= 0 {
		norm = strings.TrimSpace(norm[:i])
	}
	switch norm {
	case "image/jpeg", "image/jpg", "image/pjpeg":
		return "image/jpeg", data
	case "image/tiff", "image/x-tiff", "image/tif":
		pngBytes, err := tiffToPNG(data)
		if err != nil || len(pngBytes) == 0 {
			return "", nil
		}
		return "image/png", pngBytes
	default:
		if norm == "" {
			return "", nil
		}
		return norm, data
	}
}

func tiffToPNG(data []byte) ([]byte, error) {
	img, err := tiff.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func fileURLBase(raw string) string {
	s := strings.TrimSpace(html.UnescapeString(raw))
	s = strings.ReplaceAll(s, "\\", "/")
	if strings.Contains(strings.ToLower(s), "://") {
		if u, err := url.Parse(s); err == nil && u.Path != "" {
			if unesc, err2 := url.PathUnescape(u.Path); err2 == nil && unesc != "" {
				s = unesc
			} else {
				s = u.Path
			}
		}
	}
	s = strings.TrimRight(s, "/")
	if i := strings.LastIndex(s, "/"); i >= 0 && i < len(s)-1 {
		s = s[i+1:]
	}
	if unesc, err := url.PathUnescape(s); err == nil && unesc != "" {
		s = unesc
	}
	return s
}

func lookupInlineImage(src string, byKey map[string]string) (string, bool) {
	src = strings.TrimSpace(html.UnescapeString(src))
	if src == "" {
		return "", false
	}
	low := strings.ToLower(src)
	if cid, ok := inlineCIDToken(src); ok {
		if uri, ok := byKey[strings.ToLower(cid)]; ok {
			return uri, true
		}
		if at := strings.Index(cid, "@"); at > 0 {
			if uri, ok := byKey[strings.ToLower(cid[:at])]; ok {
				return uri, true
			}
		}
		return "", false
	}
	if strings.HasPrefix(low, "file:") {
		if uri, ok := byKey[low]; ok {
			return uri, true
		}
		if base := strings.ToLower(fileURLBase(src)); base != "" {
			if uri, ok := byKey[base]; ok {
				return uri, true
			}
		}
		return "", false
	}
	if !strings.ContainsAny(src, ":/\\") {
		if uri, ok := byKey[low]; ok {
			return uri, true
		}
	}
	return "", false
}

func applyInlineImageSources(htmlBody string, byKey map[string]string) string {
	out := inlineImgTagPattern.ReplaceAllStringFunc(htmlBody, func(tag string) string {
		return rewriteInlineSrc(tag, byKey, true)
	})
	out = inlineVMLImagePattern.ReplaceAllStringFunc(out, func(tag string) string {
		return rewriteInlineSrc(tag, byKey, false)
	})
	out = cidImageAnchorPattern.ReplaceAllStringFunc(out, func(anchor string) string {
		sub := cidImageAnchorPattern.FindStringSubmatch(anchor)
		if len(sub) < 5 {
			return anchor
		}
		href := sub[1]
		if href == "" {
			href = sub[2]
		}
		if href == "" {
			href = sub[3]
		}
		uri, ok := lookupInlineImage(href, byKey)
		if !ok {
			return anchor
		}
		alt := strings.TrimSpace(html.UnescapeString(anchorTagStripPattern.ReplaceAllString(sub[4], "")))
		if alt == "" {
			alt = "图片"
		}
		return `<img src="` + uri + `" alt="` + html.EscapeString(alt) + `" style="max-width:100%;height:auto;">`
	})
	out = outlookCIDSpanPattern.ReplaceAllStringFunc(out, func(span string) string {
		sub := outlookCIDSpanPattern.FindStringSubmatch(span)
		if len(sub) < 3 {
			return span
		}
		src := missingInlineImageSrc
		if uri, ok := lookupInlineImage("cid:"+sub[1], byKey); ok {
			src = uri
		}
		alt := strings.TrimSpace(sub[2])
		if alt == "" {
			alt = "图片未随邮件附带"
		}
		return `<img src="` + src + `" alt="` + html.EscapeString(alt) + `" style="max-width:100%;height:auto;">`
	})
	return out
}

func rewriteInlineSrc(tag string, byKey map[string]string, usePlaceholder bool) string {
	return inlineSrcAttrPattern.ReplaceAllStringFunc(tag, func(attr string) string {
		sub := inlineSrcAttrPattern.FindStringSubmatch(attr)
		if len(sub) < 4 {
			return attr
		}
		src, quote := srcFromAttrMatch(sub, attr)
		if uri, ok := lookupInlineImage(src, byKey); ok {
			return "src=" + quote + uri + quote
		}
		if usePlaceholder && isUnresolvedLocalImageSrc(src) {
			return "src=" + quote + missingInlineImageSrc + quote
		}
		return attr
	})
}

func srcFromAttrMatch(sub []string, attr string) (src, quote string) {
	switch {
	case sub[1] != "":
		return sub[1], `"`
	case sub[2] != "" || strings.Contains(attr, `='`):
		return sub[2], `'`
	default:
		return sub[3], `"`
	}
}

func isUnresolvedLocalImageSrc(src string) bool {
	s := strings.TrimSpace(html.UnescapeString(src))
	low := strings.ToLower(s)
	if strings.HasPrefix(low, "file:") {
		return true
	}
	_, ok := inlineCIDToken(s)
	return ok
}

// inlineCIDToken 识别标准 cid: 以及贴在主机名后的畸形写法（https://portal.example.comcid:xxx）。
// 不把 data URI 或普通路径里偶然出现的字符当成内联引用。
func inlineCIDToken(src string) (string, bool) {
	src = strings.TrimSpace(src)
	low := strings.ToLower(src)
	if strings.HasPrefix(low, "cid:") {
		return strings.Trim(src[4:], " <>\"'"), true
	}
	if strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") {
		rest := src
		if i := strings.Index(rest, "://"); i >= 0 {
			rest = rest[i+3:]
		}
		host := rest
		if i := strings.IndexAny(host, "/?#"); i >= 0 {
			host = host[:i]
		}
		hostLow := strings.ToLower(host)
		if i := strings.Index(hostLow, "cid:"); i >= 0 {
			return strings.Trim(host[i+4:], " <>\"'"), true
		}
	}
	return "", false
}

// ---- L3 附件按需下载与系统原生预览 ----

// DownloadAttachment 按需下载单个附件到本地缓存目录并返回更新后的元信息。
func (s *MailService) DownloadAttachment(ctx context.Context, attachmentID string) (AttachmentMeta, error) {
	store, err := s.ensureStore()
	if err != nil {
		return AttachmentMeta{}, err
	}
	att, err := store.GetAttachment(attachmentID)
	if err != nil {
		return AttachmentMeta{}, err
	}
	if att.Downloaded && att.LocalPath != "" {
		return att, nil
	}
	summary, err := store.GetMessageSummary(att.MessageID)
	if err != nil {
		return AttachmentMeta{}, err
	}
	acc, err := store.GetAccount(summary.AccountID)
	if err != nil {
		return AttachmentMeta{}, err
	}
	secret, err := s.resolveValidSecret(ctx, acc)
	if err != nil {
		return AttachmentMeta{}, err
	}

	var payload []byte
	switch acc.Provider {
	case ProviderExchangeGraph:
		payload, err = s.graphClient.DownloadAttachment(ctx, acc.Endpoint, summary.RemoteID, att.RemoteID, secret.AccessToken)
	case ProviderExchangeEWS:
		if hasEASFallback(acc) && isLikelyEASAttachmentID(att.RemoteID) {
			easSecret := s.ensureEASSecretReady(acc, secret)
			payload, err = s.getEASClient().DownloadAttachment(ctx, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, att.RemoteID, s.makeEASPolicyUpdater(acc.ID, easSecret))
		} else {
			_, err = s.runEWSDual(ctx, acc,
				func(c context.Context) error {
					var eErr error
					payload, eErr = s.ewsClient.DownloadAttachment(c, acc.Endpoint, EWSAuthType(acc.AuthMode), secret.Username, secret.Password, att.RemoteID)
					return eErr
				},
				func(c context.Context) error {
					easSecret := s.ensureEASSecretReady(acc, secret)
					fileRef := att.RemoteID
					// 若当前附件记录存的是内网 EWS AttachmentId，外网下自动通过带自愈能力的 EAS ItemOperations 刷新附件 FileReference
					if !isLikelyEASAttachmentID(fileRef) {
						if bodyRes, bErr := s.fetchEASMessageBodyWithSelfHeal(c, store, acc, easSecret, summary); bErr == nil && len(bodyRes.Attachments) > 0 {
							_ = store.UpsertAttachments(summary.ID, bodyRes.Attachments)
							targetName := strings.TrimSpace(att.Name)
							var nameMatches []AttachmentMeta
							var nonInline []AttachmentMeta
							for _, ra := range bodyRes.Attachments {
								if !ra.IsInline {
									nonInline = append(nonInline, ra)
								}
								if strings.EqualFold(strings.TrimSpace(ra.Name), targetName) {
									nameMatches = append(nameMatches, ra)
								}
							}
							if len(nameMatches) == 1 {
								fileRef = nameMatches[0].RemoteID
							} else if len(nameMatches) > 1 {
								// EAS EstimatedDataSize 往往与 EWS 精确字节数略有偏差，取大小最接近者
								best := nameMatches[0]
								bestDiff := absInt64(best.SizeBytes - att.SizeBytes)
								for _, cand := range nameMatches[1:] {
									if d := absInt64(cand.SizeBytes - att.SizeBytes); d < bestDiff {
										best = cand
										bestDiff = d
									}
								}
								fileRef = best.RemoteID
							} else if len(nonInline) == 1 && !att.IsInline {
								fileRef = nonInline[0].RemoteID
							}
						}
					}
					if !isLikelyEASAttachmentID(fileRef) {
						return errors.New("未能在免 VPN 通道定位该附件，请先刷新邮件正文或连内网下载")
					}
					var eErr error
					payload, eErr = s.getEASClient().DownloadAttachment(c, easEndpointForAccount(acc), easSecret.Username, easSecret.Password, easSecret.DeviceID, easSecret.ProtocolVersion, easSecret.PolicyKey, fileRef, s.makeEASPolicyUpdater(acc.ID, easSecret))
					return eErr
				},
			)
		}
	case ProviderExchangeEAS:
		payload, err = s.getEASClient().DownloadAttachment(ctx, acc.Endpoint, secret.Username, secret.Password, secret.DeviceID, secret.ProtocolVersion, secret.PolicyKey, att.RemoteID, s.makeEASPolicyUpdater(acc.ID, secret))
	case ProviderIMAP:
		payload, err = s.getIMAPClient().DownloadAttachment(ctx, imapAuthFor(acc, secret), imapRefFor(summary), att.RemoteID)
	default:
		err = fmt.Errorf("暂不支持的协议：%s", acc.Provider)
	}
	if err != nil {
		return AttachmentMeta{}, err
	}

	localPath, err := store.SaveAttachmentFile(acc.ID, summary.ID, att.ID, att.Name, payload)
	if err != nil {
		return AttachmentMeta{}, err
	}
	att.LocalPath = localPath
	att.Downloaded = true
	return att, nil
}

// OpenAttachment 按需下载附件并用 macOS 原生方式预览/打开。
func (s *MailService) OpenAttachment(ctx context.Context, attachmentID string) (AttachmentMeta, error) {
	att, err := s.DownloadAttachment(ctx, attachmentID)
	if err != nil {
		return AttachmentMeta{}, err
	}
	if err := mygo.Shell.PreviewItem(att.LocalPath); err != nil {
		_ = mygo.Shell.OpenPath(att.LocalPath)
	}
	return att, nil
}

// RevealAttachment 在访达中定位已下载的本地附件缓存文件。
func (s *MailService) RevealAttachment(ctx context.Context, attachmentID string) (AttachmentMeta, error) {
	att, err := s.DownloadAttachment(ctx, attachmentID)
	if err != nil {
		return AttachmentMeta{}, err
	}
	mygo.Shell.ShowItemInFolder(att.LocalPath)
	return att, nil
}

// SaveAttachmentAs 按需下载附件后通过系统原生保存对话框另存到用户选定位置；返回保存路径，用户取消时返回空字符串。
func (s *MailService) SaveAttachmentAs(ctx context.Context, attachmentID string) (string, error) {
	att, err := s.DownloadAttachment(ctx, attachmentID)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(att.LocalPath) == "" {
		return "", errors.New("附件尚未下载到本地缓存")
	}
	baseName := sanitizeFileName(strings.TrimSpace(att.Name))
	if baseName == "" || baseName == "attachment.bin" {
		baseName = "attachment.bin"
	}
	defaultPath := baseName
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		defaultPath = filepath.Join(home, "Downloads", baseName)
	}
	savePath, err := mygo.Dialog.Save(mygo.SaveDialogOptions{
		Parent:            mygo.CallerWindow(ctx),
		Title:             "附件另存为",
		DefaultPath:       defaultPath,
		CreateDirectories: true,
	})
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(savePath) == "" {
		return "", nil
	}
	data, err := os.ReadFile(att.LocalPath)
	if err != nil {
		return "", fmt.Errorf("读取附件缓存失败：%w", err)
	}
	if err := os.WriteFile(savePath, data, 0o600); err != nil {
		return "", fmt.Errorf("写入附件失败：%w", err)
	}
	return savePath, nil
}
