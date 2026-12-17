package main

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	syntheticFallbackSubject = "合成测试邮件：单封 EWS 500 回退"
	syntheticFallbackHTML    = "<html><body><p>合成正文：由 EAS 回退取回</p></body></html>"
	syntheticFallbackConvID  = "11111111111111111111111111111111"
	syntheticFallbackDateStr = "2026-12-15T10:00:00.000Z"
)

// newDualEWSReadFixture 构造双通道 EWS 账号（绑定 EAS 备用通道）与一封仅有 EWS 长 ItemId + EAS ServerId 映射的邮件，
// 模拟 Issue #24 本机库中的单封异常邮件（body_cached=0）。
func newDualEWSReadFixture(t *testing.T, ewsSrv, easSrv *httptest.Server) (*MailService, *MailStore, Account, MessageSummary) {
	t.Helper()
	store, err := openMailStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库失败：%v", err)
	}
	t.Cleanup(func() { store.Close() })

	acc := Account{
		ID:                  "acc-dual-ews-500",
		Label:               "公司 Exchange",
		Email:               "alex@example.com",
		DisplayName:         "合成用户",
		Provider:            ProviderExchangeEWS,
		Endpoint:            ewsSrv.URL + "/EWS/Exchange.asmx",
		EASFallbackEndpoint: easSrv.URL,
		AuthMode:            "basic",
	}
	if err := store.UpsertAccount(acc); err != nil {
		t.Fatalf("写入账号失败：%v", err)
	}
	creds := newCredentialStoreWithBackend(newMemorySecretBackend())
	if err := creds.SaveAccountSecret(acc.ID, AccountSecret{
		AuthMode:        "basic",
		Username:        "alex@example.com",
		Password:        "secret",
		DeviceID:        "APPLTESTDEVICE123456789012",
		ProtocolVersion: "14.1",
		PolicyKey:       "PK-1",
	}); err != nil {
		t.Fatalf("写入账号凭据失败：%v", err)
	}

	inbox := Folder{
		ID: "fld-inbox", AccountID: acc.ID,
		RemoteID:    "AAMkADcx-inbox-ews-id",
		EASRemoteID: "17",
		DisplayName: "收件箱", FolderType: "inbox",
	}
	if err := store.UpsertFolders([]Folder{inbox}); err != nil {
		t.Fatalf("写入本地目录失败：%v", err)
	}
	if _, err := store.UpsertFoldersDual(acc.ID, []Folder{
		{DisplayName: "收件箱", FolderType: "inbox", EASRemoteID: "17"},
	}, true); err != nil {
		t.Fatalf("写入 EAS 目录映射失败：%v", err)
	}
	if f, gErr := store.GetFolder(inbox.ID); gErr == nil {
		inbox = f
	}

	received := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	summary := MessageSummary{
		ID:               "msg-dual-ews-500",
		AccountID:        acc.ID,
		FolderID:         inbox.ID,
		RemoteID:         "AAMkADcx-ews-item-24",
		EASRemoteID:      "17:3",
		ConversationGUID: syntheticFallbackConvID,
		Subject:          syntheticFallbackSubject,
		SenderName:       "发件人甲",
		SenderEmail:      "sender-a@example.org",
		ReceivedAt:       received.UnixMilli(),
		HasAttachments:   false,
	}
	if err := store.UpsertMessageSummaries([]MessageSummary{summary}); err != nil {
		t.Fatalf("写入本地邮件摘要失败：%v", err)
	}

	svc := &MailService{
		store:     store,
		creds:     creds,
		ewsClient: newEWSClient(ewsSrv.Client().Transport),
		easClient: newEASClient(easSrv.Client()),
	}
	return svc, store, acc, summary
}

func syntheticFallbackEASMessage() syntheticEASMessage {
	return syntheticBodyMessage(
		"17:3",
		syntheticFallbackSubject,
		`"发件人甲" <sender-a@example.org>`,
		syntheticFallbackDateStr,
		syntheticFallbackConvID,
		syntheticFallbackHTML,
	)
}

// TestDualEWSReadServerErrorFallsBackToEAS 回归 Issue #24：
// 双通道账号取正文时 EWS GetItem 返回 HTTP 5xx / SOAP Fault / ResponseClass=Error 服务端错误，
// 只读操作应自动回退 EAS 取回正文并正常缓存，而不是整封邮件打不开；且单封异常不应把全局通道熔断到 EAS。
func TestDualEWSReadServerErrorFallsBackToEAS(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "HTTP500_SOAP_Fault",
			status: http.StatusInternalServerError,
			body: `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><s:Fault>` +
				`<faultcode>s:Server</faultcode><faultstring>合成服务器内部错误</faultstring>` +
				`</s:Fault></s:Body></s:Envelope>`,
		},
		{
			name:   "HTTP500_empty_body",
			status: http.StatusInternalServerError,
			body:   "",
		},
		{
			name:   "HTTP200_SOAP_Fault",
			status: http.StatusOK,
			body: `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><s:Fault>` +
				`<faultcode>s:Server</faultcode><faultstring>合成 SOAP 故障</faultstring>` +
				`</s:Fault></s:Body></s:Envelope>`,
		},
		{
			name:   "HTTP200_GetItem_ResponseClass_Error",
			status: http.StatusOK,
			body: `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" ` +
				`xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages">` +
				`<s:Body><m:GetItemResponse><m:ResponseMessages>` +
				`<m:GetItemResponseMessage ResponseClass="Error">` +
				`<m:MessageText>合成内部服务错误</m:MessageText>` +
				`<m:ResponseCode>ErrorInternalServerError</m:ResponseCode>` +
				`</m:GetItemResponseMessage></m:ResponseMessages></m:GetItemResponse></s:Body></s:Envelope>`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var ewsCalls atomic.Int32
			ewsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				if !strings.Contains(string(raw), "<m:GetItem") {
					http.NotFound(w, r)
					return
				}
				ewsCalls.Add(1)
				w.Header().Set("Content-Type", "text/xml; charset=utf-8")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer ewsSrv.Close()

			easCfg := &syntheticEASBodyServer{
				itemByServerID: map[string]syntheticEASMessage{
					"17:3": syntheticFallbackEASMessage(),
				},
			}
			easSrv := newSyntheticEASBodyServer(t, easCfg)

			svc, store, acc, summary := newDualEWSReadFixture(t, ewsSrv, easSrv)
			detail, err := svc.GetMessageDetail(context.Background(), summary.ID)
			if err != nil {
				t.Fatalf("EWS 服务端错误时双通道读操作应回退 EAS 成功，实际错误：%v", err)
			}
			if !detail.FetchedFromRemote || !strings.Contains(detail.BodyHTML, "由 EAS 回退取回") {
				t.Fatalf("应取回 EAS 合成正文并标记 FetchedFromRemote，实际：%+v", detail)
			}
			if got := ewsCalls.Load(); got != 1 {
				t.Fatalf("期望 EWS GetItem 尝试 1 次，实际 %d", got)
			}
			if got := easCfg.itemCalls.Load(); got != 1 {
				t.Fatalf("期望 EAS 回退拉取正文 1 次，实际 %d", got)
			}
			if _, useEAS := svc.getTransportState(acc.ID); useEAS {
				t.Fatalf("单封邮件 EWS 5xx 回退成功后不应把全局网络熔断窗口切到 EAS")
			}

			// 回退成功结果应写入本地 L2 缓存，第二次打开直接命中缓存不再访问远端
			detail2, err := svc.GetMessageDetail(context.Background(), summary.ID)
			if err != nil {
				t.Fatalf("二次打开缓存正文失败：%v", err)
			}
			if detail2.FetchedFromRemote || !strings.Contains(detail2.BodyHTML, "由 EAS 回退取回") {
				t.Fatalf("第二次打开应直接命中本地缓存，实际：%+v", detail2)
			}
			if ewsCalls.Load() != 1 || easCfg.itemCalls.Load() != 1 {
				t.Fatalf("命中缓存后不应再次访问 EWS/EAS，ews=%d eas=%d", ewsCalls.Load(), easCfg.itemCalls.Load())
			}
			stored, err := store.GetMessageSummary(summary.ID)
			if err != nil || !stored.BodyCached {
				t.Fatalf("回退取回的正文应写入缓存，实际 stored=%+v err=%v", stored, err)
			}
		})
	}
}

// TestDualEWSReadAuthOrParamErrorDoesNotFallbackToEAS 回归 Issue #24：
// 400 类认证/权限/参数错误仍按原样报错，不得触发 EAS 回退。
func TestDualEWSReadAuthOrParamErrorDoesNotFallbackToEAS(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		body       string
		wantSubstr string
	}{
		{
			name:       "HTTP400_bad_request",
			status:     http.StatusBadRequest,
			body:       `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><s:Fault><faultcode>s:Client</faultcode><faultstring>请求参数无效</faultstring></s:Fault></s:Body></s:Envelope>`,
			wantSubstr: "HTTP 400",
		},
		{
			name:       "HTTP401_unauthorized",
			status:     http.StatusUnauthorized,
			body:       "",
			wantSubstr: "HTTP 401",
		},
		{
			name:       "HTTP403_forbidden",
			status:     http.StatusForbidden,
			body:       "",
			wantSubstr: "HTTP 403",
		},
		{
			name:   "HTTP200_AccessDenied_Fault",
			status: http.StatusOK,
			body: `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><s:Fault>` +
				`<faultcode>s:Client</faultcode><faultstring>Access is denied.</faultstring>` +
				`</s:Fault></s:Body></s:Envelope>`,
			wantSubstr: "SOAP Fault",
		},
		{
			name:   "HTTP200_ErrorAccessDenied",
			status: http.StatusOK,
			body: `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" ` +
				`xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages">` +
				`<s:Body><m:GetItemResponse><m:ResponseMessages>` +
				`<m:GetItemResponseMessage ResponseClass="Error">` +
				`<m:MessageText>Access is denied.</m:MessageText>` +
				`<m:ResponseCode>ErrorAccessDenied</m:ResponseCode>` +
				`</m:GetItemResponseMessage></m:ResponseMessages></m:GetItemResponse></s:Body></s:Envelope>`,
			wantSubstr: "ErrorAccessDenied",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ewsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/xml; charset=utf-8")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer ewsSrv.Close()

			easCfg := &syntheticEASBodyServer{
				itemByServerID: map[string]syntheticEASMessage{
					"17:3": syntheticFallbackEASMessage(),
				},
			}
			easSrv := newSyntheticEASBodyServer(t, easCfg)

			svc, store, _, summary := newDualEWSReadFixture(t, ewsSrv, easSrv)
			_, err := svc.GetMessageDetail(context.Background(), summary.ID)
			if err == nil {
				t.Fatalf("认证/参数错误应原样报错，不能回退成功")
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("错误信息应包含 %q，实际：%v", tc.wantSubstr, err)
			}
			if got := easCfg.itemCalls.Load(); got != 0 {
				t.Fatalf("400 类错误不应调用 EAS 回退，实际调用 %d 次", got)
			}
			after, _ := store.GetMessageSummary(summary.ID)
			if after.BodyCached {
				t.Fatalf("失败时不应写入正文缓存")
			}
		})
	}
}

// TestDualEWSReadFallbackFailurePreservesEWSStatusAndDoesNotLeakBody 回归 Issue #24：
// EAS 回退也失败时错误须保留原始 EWS HTTP 状态码与 EAS 失败原因，且不得把 EWS/EAS 响应正文写入错误。
func TestDualEWSReadFallbackFailurePreservesEWSStatusAndDoesNotLeakBody(t *testing.T) {
	const secretMarker = "敏感正文标记-SHOULD-NOT-LEAK"
	ewsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("<html><body>" + secretMarker + "</body></html>"))
	}))
	defer ewsSrv.Close()

	var easCalls atomic.Int32
	easSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.Header().Set("MS-ASProtocolVersions", "14.1")
			w.WriteHeader(http.StatusOK)
			return
		}
		easCalls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(secretMarker))
	}))
	defer easSrv.Close()

	svc, store, _, summary := newDualEWSReadFixture(t, ewsSrv, easSrv)
	_, err := svc.GetMessageDetail(context.Background(), summary.ID)
	if err == nil {
		t.Fatalf("EWS 与 EAS 均失败时应返回错误")
	}
	msg := err.Error()
	for _, want := range []string{"HTTP 500", "EAS", "HTTP 503", "回退 EAS 备用通道也失败"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("回退失败错误应包含 %q，实际：%v", want, msg)
		}
	}
	if strings.Contains(msg, secretMarker) {
		t.Fatalf("错误信息不得包含响应正文/敏感数据，实际：%v", msg)
	}
	if easCalls.Load() == 0 {
		t.Fatalf("期望实际尝试过 EAS 回退")
	}
	after, _ := store.GetMessageSummary(summary.ID)
	if after.BodyCached {
		t.Fatalf("双通道均失败时不应写入正文缓存")
	}
}

// TestDualEWSReadAttachmentServerErrorFallsBackToEAS 回归 Issue #24：
// 附件下载等幂等读操作在 EWS GetAttachment 5xx 时同样回退 EAS 取回附件字节。
func TestDualEWSReadAttachmentServerErrorFallsBackToEAS(t *testing.T) {
	payload := []byte("synthetic-eas-attachment-bytes")
	var ewsCalls atomic.Int32
	ewsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(raw), "<m:GetAttachment>") {
			http.NotFound(w, r)
			return
		}
		ewsCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><s:Fault><faultcode>s:Server</faultcode><faultstring>合成附件服务错误</faultstring></s:Fault></s:Body></s:Envelope>`))
	}))
	defer ewsSrv.Close()

	var bodyCalls, fileCalls atomic.Int32
	easSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.Header().Set("MS-ASProtocolVersions", "14.1")
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Query().Get("Cmd") != "ItemOperations" {
			http.NotFound(w, r)
			return
		}
		rawReq, _ := io.ReadAll(r.Body)
		reqTree, _ := wbxmlDecode(rawReq)
		writeWB := func(node *wbNode) {
			b, _ := wbxmlEncode(node)
			w.Header().Set("Content-Type", "application/vnd.ms-sync.wbxml")
			_, _ = w.Write(b)
		}
		fetch := reqTree.child("Fetch")
		if ref := strings.TrimSpace(fetch.childText("FileReference")); ref != "" {
			fileCalls.Add(1)
			if ref != "17:3:0" {
				writeWB(wbElem(cpItemOperations, "ItemOperations",
					wbText(cpItemOperations, "Status", "1"),
					wbElem(cpItemOperations, "Response",
						wbElem(cpItemOperations, "Fetch", wbText(cpItemOperations, "Status", "6")),
					),
				))
				return
			}
			writeWB(wbElem(cpItemOperations, "ItemOperations",
				wbText(cpItemOperations, "Status", "1"),
				wbElem(cpItemOperations, "Response",
					wbElem(cpItemOperations, "Fetch",
						wbText(cpItemOperations, "Status", "1"),
						wbElem(cpItemOperations, "Properties",
							wbText(cpItemOperations, "Data", base64.StdEncoding.EncodeToString(payload)),
						),
					),
				),
			))
			return
		}
		bodyCalls.Add(1)
		if strings.TrimSpace(fetch.childText("ServerId")) != "17:3" {
			writeWB(wbElem(cpItemOperations, "ItemOperations",
				wbText(cpItemOperations, "Status", "1"),
				wbElem(cpItemOperations, "Response",
					wbElem(cpItemOperations, "Fetch", wbText(cpItemOperations, "Status", "6")),
				),
			))
			return
		}
		writeWB(wbElem(cpItemOperations, "ItemOperations",
			wbText(cpItemOperations, "Status", "1"),
			wbElem(cpItemOperations, "Response",
				wbElem(cpItemOperations, "Fetch",
					wbText(cpItemOperations, "Status", "1"),
					wbElem(cpItemOperations, "Properties",
						wbText(cpEmail, "Subject", syntheticFallbackSubject),
						wbText(cpEmail, "From", `"发件人甲" <sender-a@example.org>`),
						wbText(cpEmail, "DateReceived", syntheticFallbackDateStr),
						wbText(cpEmail2, "ConversationId", syntheticFallbackConvID),
						wbElem(cpAirSyncBase, "Body",
							wbText(cpAirSyncBase, "Type", "2"),
							wbText(cpAirSyncBase, "Data", syntheticFallbackHTML),
						),
						wbElem(cpAirSyncBase, "Attachments",
							wbElem(cpAirSyncBase, "Attachment",
								wbText(cpAirSyncBase, "DisplayName", "合成附件.txt"),
								wbText(cpAirSyncBase, "FileReference", "17:3:0"),
								wbText(cpAirSyncBase, "ContentType", "text/plain"),
								wbText(cpAirSyncBase, "EstimatedDataSize", strconv.Itoa(len(payload))),
							),
						),
					),
				),
			),
		))
	}))
	defer easSrv.Close()

	svc, store, _, summary := newDualEWSReadFixture(t, ewsSrv, easSrv)
	const attachmentID = "att-24-fallback"
	if err := store.UpsertAttachments(summary.ID, []AttachmentMeta{{
		ID:          attachmentID,
		MessageID:   summary.ID,
		RemoteID:    "AAMkADcx-ews-attachment-24==",
		Name:        "合成附件.txt",
		ContentType: "text/plain",
		SizeBytes:   int64(len(payload)),
	}}); err != nil {
		t.Fatalf("写入附件元信息失败：%v", err)
	}

	att, err := svc.DownloadAttachment(context.Background(), attachmentID)
	if err != nil {
		t.Fatalf("EWS 附件 5xx 时应回退 EAS 成功，实际：%v", err)
	}
	if !att.Downloaded || strings.TrimSpace(att.LocalPath) == "" {
		t.Fatalf("附件应已下载到本地：%+v", att)
	}
	content, err := os.ReadFile(att.LocalPath)
	if err != nil || string(content) != string(payload) {
		t.Fatalf("EAS 回退下载的附件字节不匹配：content=%q err=%v", string(content), err)
	}
	if ewsCalls.Load() != 1 || bodyCalls.Load() != 1 || fileCalls.Load() != 1 {
		t.Fatalf("期望 EWS 1 次 + EAS 正文刷新 1 次 + EAS 附件下载 1 次，实际 ews=%d body=%d file=%d",
			ewsCalls.Load(), bodyCalls.Load(), fileCalls.Load())
	}
}

// TestDualEWSWriteServerErrorDoesNotFallbackToEAS 回归 Issue #24：
// 写操作（发信）在 EWS 返回 5xx 时必须保持原语义直接报错，绝不自动重试 EAS 通道，避免重复投递。
func TestDualEWSWriteServerErrorDoesNotFallbackToEAS(t *testing.T) {
	ewsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("synthetic ews send failure"))
	}))
	defer ewsSrv.Close()

	var easCalls atomic.Int32
	easSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		easCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer easSrv.Close()

	svc, _, acc, _ := newDualEWSReadFixture(t, ewsSrv, easSrv)
	err := svc.SendMail(context.Background(), SendMailInput{
		AccountID: acc.ID,
		To:        []string{"recipient@example.org"},
		Subject:   "合成写操作不重试验证",
		Body:      "合成正文",
	})
	if err == nil {
		t.Fatalf("EWS 发信返回 500 应报错，不能回退 EAS 重发")
	}
	if !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("错误应保留原始 EWS 状态码，实际：%v", err)
	}
	if got := easCalls.Load(); got != 0 {
		t.Fatalf("写操作 EWS 5xx 不得自动重试 EAS 通道，实际调用 %d 次", got)
	}
}
