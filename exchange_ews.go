package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/go-ntlmssp"
)

// EWSClient 封装公司自建 Exchange Server (EWS SOAP/XML) 客户端。
// 安全策略：删除操作仅使用 MoveToDeletedItems 移入废纸篓，严禁使用 HardDelete 永久销毁。
type EWSClient struct {
	transport http.RoundTripper
}

func newEWSClient(transport http.RoundTripper) *EWSClient {
	return &EWSClient{transport: transport}
}

func normalizeEWSEndpoint(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("Exchange EWS 地址不能为空（例如 https://mail.company.com/EWS/Exchange.asmx）")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return "", errors.New("Exchange EWS 地址必须是合法的 HTTPS 地址")
	}
	if parsed.Path == "" || parsed.Path == "/" {
		parsed.Path = "/EWS/Exchange.asmx"
	}
	return parsed.String(), nil
}

// ewsRequestError 以结构化方式保留一次 EWS 请求失败的诊断信息。
// 仅包含操作名、HTTP 状态码、SOAP Fault/Exchange ResponseCode 与截断清洗后的简短原因，
// 绝不包含邮件正文、附件内容或凭据，便于双通道读回退失败时排查而不泄漏敏感数据。
type ewsRequestError struct {
	Operation     string
	Action        string
	HTTPStatus    int
	SOAPFaultCode string
	ResponseCode  string
	Reason        string
	retryable     bool
}

func (e *ewsRequestError) Error() string {
	if e == nil {
		return ""
	}
	var base string
	switch {
	case e.HTTPStatus >= 400:
		base = fmt.Sprintf("Exchange EWS 返回 HTTP %d", e.HTTPStatus)
	case e.SOAPFaultCode != "":
		base = "Exchange EWS SOAP Fault"
	case e.Action != "":
		base = "EWS " + e.Action + " 失败"
	default:
		base = "EWS 请求失败"
	}
	var details []string
	if e.HTTPStatus >= 400 && e.SOAPFaultCode != "" {
		details = append(details, "SOAP Fault "+e.SOAPFaultCode)
	}
	if e.Operation != "" {
		details = append(details, e.Operation)
	}
	if e.ResponseCode != "" && !strings.EqualFold(e.ResponseCode, e.SOAPFaultCode) {
		details = append(details, e.ResponseCode)
	}
	if e.Reason != "" {
		details = append(details, e.Reason)
	}
	if len(details) == 0 {
		return base
	}
	return base + "（" + strings.Join(details, "；") + "）"
}

// canFallbackToEAS 判断该错误是否属于只读、幂等双通道读操作可安全回退 EAS 的服务端错误。
func (e *ewsRequestError) canFallbackToEAS() bool {
	return e != nil && e.retryable
}

func asEWSRequestError(err error) *ewsRequestError {
	var target *ewsRequestError
	if errors.As(err, &target) {
		return target
	}
	return nil
}

// cleanEWSErrorReason 清洗并截断 EWS 错误原因，避免把长篇响应或控制字符带进错误与诊断日志。
func cleanEWSErrorReason(raw string) string {
	s := strings.Join(strings.Fields(raw), " ")
	if s == "" {
		return ""
	}
	const maxRunes = 160
	r := []rune(s)
	if len(r) > maxRunes {
		return string(r[:maxRunes]) + "…"
	}
	return s
}

// isEWSClientSideErrorCode 判断 Exchange ResponseCode / SOAP FaultCode 是否属于认证、权限或参数类客户端错误。
// 这类错误应按原样报错，不触发 EAS 回退。
func isEWSClientSideErrorCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "erroraccessdenied",
		"errorinvalidcredentials",
		"errorinvalidid",
		"errorinvalididmalformed",
		"errorinvalidrequest",
		"errorinvalidparameter",
		"errormissingemailaddress",
		"errornonexistentmailbox",
		"errorinvaliduser",
		"errorinvalidusersid",
		"errorimpersonationdenied",
		"errorimpersonateuserdenied",
		"erroraccountdisabled",
		"erroraccountislocked",
		"errorunauthorized",
		"soap:client",
		"s:client",
		"client":
		return true
	}
	return false
}

func isEWSAuthOrParamMessage(message string) bool {
	lower := strings.ToLower(message)
	for _, kw := range []string{
		"access is denied",
		"access denied",
		"unauthorized",
		"invalid credentials",
		"authentication failed",
		"认证失败",
		"密码错误",
	} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// newEWSResponseError 将 EWS 操作级 ResponseClass=Error 转为结构化错误：
// 服务端/内部错误标记为可回退，认证、权限与参数类错误保持原样报错。
func newEWSResponseError(op, action, responseClass, responseCode, messageText string) *ewsRequestError {
	code := strings.TrimSpace(responseCode)
	reason := cleanEWSErrorReason(messageText)
	retryable := responseClass == "Error" &&
		!isEWSClientSideErrorCode(code) &&
		!(code == "" && isEWSAuthOrParamMessage(reason))
	return &ewsRequestError{
		Operation:    op,
		Action:       action,
		ResponseCode: code,
		Reason:       reason,
		retryable:    retryable,
	}
}

// ewsOperationName 从 SOAP Body 中提取首个 m: 操作名（如 GetItem / GetAttachment），仅用于错误诊断。
func ewsOperationName(soapBody string) string {
	i := strings.Index(soapBody, "<m:")
	if i < 0 {
		return ""
	}
	rest := soapBody[i+3:]
	end := strings.IndexAny(rest, " >/")
	if end <= 0 {
		return ""
	}
	return rest[:end]
}

type ewsSOAPFaultInfo struct {
	Found        bool
	FaultCode    string
	FaultString  string
	ResponseCode string
}

// parseEWSSOAPFault 仅提取 SOAP Fault 的故障码、简述与可选 ResponseCode，不保留原始响应体。
func parseEWSSOAPFault(data []byte) ewsSOAPFaultInfo {
	if len(data) == 0 || (!bytes.Contains(data, []byte(":Fault")) && !bytes.Contains(data, []byte("<Fault"))) {
		return ewsSOAPFaultInfo{}
	}
	var parsed struct {
		Body struct {
			Fault struct {
				Code   string `xml:"faultcode"`
				String string `xml:"faultstring"`
				Detail struct {
					ResponseCode string `xml:"ResponseCode"`
					Message      string `xml:"Message"`
				} `xml:"detail"`
			} `xml:"Fault"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(data, &parsed); err != nil {
		return ewsSOAPFaultInfo{}
	}
	f := parsed.Body.Fault
	if strings.TrimSpace(f.Code) == "" && strings.TrimSpace(f.String) == "" {
		return ewsSOAPFaultInfo{}
	}
	reason := f.String
	if strings.TrimSpace(reason) == "" {
		reason = f.Detail.Message
	}
	return ewsSOAPFaultInfo{
		Found:        true,
		FaultCode:    cleanEWSErrorReason(f.Code),
		FaultString:  cleanEWSErrorReason(reason),
		ResponseCode: strings.TrimSpace(f.Detail.ResponseCode),
	}
}

// isEWSClientSideSOAPFault 判断 SOAP Fault 是否属于客户端认证/权限/参数错误；服务端故障才可回退 EAS。
func isEWSClientSideSOAPFault(f ewsSOAPFaultInfo) bool {
	if isEWSClientSideErrorCode(f.FaultCode) || isEWSClientSideErrorCode(f.ResponseCode) {
		return true
	}
	if isEWSAuthOrParamMessage(f.FaultString) || isEWSAuthOrParamMessage(f.FaultCode) {
		return true
	}
	return false
}

func (c *EWSClient) buildHTTPClient(authType EWSAuthType) *http.Client {
	baseTransport := c.transport
	if baseTransport == nil {
		baseTransport = &http.Transport{
			// 自建 Exchange EWS 属于公司内网/VPN 端点，显式禁用系统代理避免被本机 HTTP_PROXY 劫持导致 TLS 握手失败
			Proxy:           nil,
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		}
	}
	if authType == EWSAuthNTLM {
		return &http.Client{
			Timeout:   25 * time.Second,
			Transport: ntlmssp.Negotiator{RoundTripper: baseTransport},
		}
	}
	return &http.Client{
		Timeout:   25 * time.Second,
		Transport: baseTransport,
	}
}

func (c *EWSClient) doSOAP(ctx context.Context, endpoint string, authType EWSAuthType, username, password, soapBody string) ([]byte, error) {
	ep, err := normalizeEWSEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	op := ewsOperationName(soapBody)
	envelope := `<?xml version="1.0" encoding="utf-8"?>` +
		`<soap:Envelope xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" ` +
		`xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" ` +
		`xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types" ` +
		`xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/">` +
		`<soap:Header><t:RequestServerVersion Version="Exchange2013_SP1"/></soap:Header>` +
		`<soap:Body>` + soapBody + `</soap:Body></soap:Envelope>`

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep, bytes.NewBufferString(envelope))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "text/xml; charset=utf-8")
	req.Header.Set("Accept", "text/xml")

	switch authType {
	case EWSAuthBearer:
		if strings.TrimSpace(password) == "" {
			return nil, errors.New("Bearer Token 不能为空")
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(password))
	case EWSAuthBasic, EWSAuthNTLM:
		if strings.TrimSpace(username) == "" || password == "" {
			return nil, errors.New("用户名和密码不能为空")
		}
		req.SetBasicAuth(strings.TrimSpace(username), password)
	default:
		return nil, fmt.Errorf("不支持的 EWS 认证方式：%s", authType)
	}

	client := c.buildHTTPClient(authType)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("连接自建 Exchange EWS 失败：%w", err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, 20<<20))
	if err != nil {
		return nil, fmt.Errorf("读取 EWS 响应失败：%w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, errors.New("Exchange EWS 认证失败（HTTP 401），请检查域账号（如 DOMAIN\\user 或完整邮箱）、密码及认证方式（NTLM / Basic）")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		fault := parseEWSSOAPFault(data)
		return nil, &ewsRequestError{
			Operation:     op,
			HTTPStatus:    resp.StatusCode,
			SOAPFaultCode: fault.FaultCode,
			ResponseCode:  fault.ResponseCode,
			Reason:        fault.FaultString,
			// HTTP 5xx 属于服务端错误，只读操作可安全回退 EAS；4xx 认证/参数错误保持原样报错
			retryable: resp.StatusCode >= 500,
		}
	}
	if fault := parseEWSSOAPFault(data); fault.Found {
		return nil, &ewsRequestError{
			Operation:     op,
			SOAPFaultCode: fault.FaultCode,
			ResponseCode:  fault.ResponseCode,
			Reason:        fault.FaultString,
			retryable:     !isEWSClientSideSOAPFault(fault),
		}
	}
	return data, nil
}

// VerifyConnection 通过只读 GetFolder(inbox) 验证 EWS 连接与凭据有效性。
func (c *EWSClient) VerifyConnection(ctx context.Context, endpoint string, authType EWSAuthType, username, password string) (string, error) {
	body := `<m:GetFolder><m:FolderShape><t:BaseShape>Default</t:BaseShape></m:FolderShape><m:FolderIds><t:DistinguishedFolderId Id="inbox"/></m:FolderIds></m:GetFolder>`
	data, err := c.doSOAP(ctx, endpoint, authType, username, password, body)
	if err != nil {
		return "", err
	}
	var parsed struct {
		Body struct {
			Response struct {
				Messages struct {
					Item struct {
						ResponseClass string `xml:"ResponseClass,attr"`
						MessageText   string `xml:"MessageText"`
						Folders       struct {
							Folder []struct {
								DisplayName string `xml:"DisplayName"`
							} `xml:"Folder"`
						} `xml:"Folders"`
					} `xml:"GetFolderResponseMessage"`
				} `xml:"ResponseMessages"`
			} `xml:"GetFolderResponse"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(data, &parsed); err != nil {
		return "", fmt.Errorf("解析 EWS GetFolder 响应失败：%w", err)
	}
	msg := parsed.Body.Response.Messages.Item
	if msg.ResponseClass != "" && msg.ResponseClass != "Success" {
		return "", fmt.Errorf("EWS 验证失败：%s", msg.MessageText)
	}
	if len(msg.Folders.Folder) > 0 {
		return msg.Folders.Folder[0].DisplayName, nil
	}
	return "Inbox", nil
}

// GetDistinguishedFolder 通过 GetFolder DistinguishedFolderId 读取真实 FolderId。
// 调用方只把返回的 FolderId 写入本地目录，不能把 distinguished 名称当成 FolderId。
func (c *EWSClient) GetDistinguishedFolder(ctx context.Context, endpoint string, authType EWSAuthType, username, password, distinguishedID string) (Folder, error) {
	distinguishedID = strings.ToLower(strings.TrimSpace(distinguishedID))
	if distinguishedID == "" {
		return Folder{}, errors.New("缺少 DistinguishedFolderId")
	}
	body := fmt.Sprintf(
		`<m:GetFolder><m:FolderShape><t:BaseShape>Default</t:BaseShape></m:FolderShape><m:FolderIds><t:DistinguishedFolderId Id="%s"/></m:FolderIds></m:GetFolder>`,
		xmlEscape(distinguishedID),
	)
	data, err := c.doSOAP(ctx, endpoint, authType, username, password, body)
	if err != nil {
		return Folder{}, err
	}
	var parsed struct {
		Body struct {
			Response struct {
				Messages struct {
					Item struct {
						ResponseClass string `xml:"ResponseClass,attr"`
						ResponseCode  string `xml:"ResponseCode"`
						MessageText   string `xml:"MessageText"`
						Folders       struct {
							Folder []struct {
								FolderID struct {
									ID string `xml:"Id,attr"`
								} `xml:"FolderId"`
								DisplayName string `xml:"DisplayName"`
							} `xml:"Folder"`
						} `xml:"Folders"`
					} `xml:"GetFolderResponseMessage"`
				} `xml:"ResponseMessages"`
			} `xml:"GetFolderResponse"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(data, &parsed); err != nil {
		return Folder{}, fmt.Errorf("解析 EWS GetFolder 响应失败：%w", err)
	}
	msg := parsed.Body.Response.Messages.Item
	if msg.ResponseClass != "" && msg.ResponseClass != "Success" {
		text := strings.TrimSpace(msg.MessageText)
		if text == "" {
			text = strings.TrimSpace(msg.ResponseCode)
		}
		if text == "" {
			text = "未返回文件夹"
		}
		return Folder{}, fmt.Errorf("EWS GetFolder 失败：%s", text)
	}
	if len(msg.Folders.Folder) == 0 {
		return Folder{}, errors.New("EWS GetFolder 未返回 FolderId")
	}
	remoteID := strings.TrimSpace(msg.Folders.Folder[0].FolderID.ID)
	if remoteID == "" || syntheticEWSFolderRemoteID(remoteID) {
		return Folder{}, errors.New("EWS GetFolder 未返回可发送的 FolderId")
	}
	return Folder{
		RemoteID:    remoteID,
		DisplayName: strings.TrimSpace(msg.Folders.Folder[0].DisplayName),
	}, nil
}

// ListFolders L0：深度只读拉取 Exchange 邮件文件夹及其全部子文件夹（如收件箱下的子收件箱），并过滤非邮件系统目录。
func (c *EWSClient) ListFolders(ctx context.Context, accountID, endpoint string, authType EWSAuthType, username, password string) ([]Folder, error) {
	const (
		pageSize   = 100
		maxFolders = 500
	)

	var (
		folders []Folder
		offset  = 0
	)

	for len(folders) < maxFolders {
		body := fmt.Sprintf(
			`<m:FindFolder Traversal="Deep">`+
				`<m:FolderShape><t:BaseShape>Default</t:BaseShape><t:AdditionalProperties>`+
				`<t:FieldURI FieldURI="folder:ParentFolderId"/>`+
				`<t:FieldURI FieldURI="folder:FolderClass"/>`+
				`<t:FieldURI FieldURI="folder:ChildFolderCount"/>`+
				`</t:AdditionalProperties></m:FolderShape>`+
				`<m:IndexedPageFolderView MaxEntriesReturned="%d" Offset="%d" BasePoint="Beginning"/>`+
				`<m:ParentFolderIds><t:DistinguishedFolderId Id="msgfolderroot"/></m:ParentFolderIds>`+
				`</m:FindFolder>`,
			pageSize, offset,
		)

		data, err := c.doSOAP(ctx, endpoint, authType, username, password, body)
		if err != nil {
			return nil, err
		}
		var parsed struct {
			Body struct {
				Response struct {
					Messages struct {
						Item struct {
							ResponseClass string `xml:"ResponseClass,attr"`
							ResponseCode  string `xml:"ResponseCode"`
							MessageText   string `xml:"MessageText"`
							RootFolder    struct {
								IncludesLastItemInRange bool `xml:"IncludesLastItemInRange,attr"`
								IndexedPagingOffset     int  `xml:"IndexedPagingOffset,attr"`
								Folders                 struct {
									Folder []struct {
										FolderID struct {
											ID string `xml:"Id,attr"`
										} `xml:"FolderId"`
										ParentFolderID struct {
											ID string `xml:"Id,attr"`
										} `xml:"ParentFolderId"`
										FolderClass      string `xml:"FolderClass"`
										DisplayName      string `xml:"DisplayName"`
										TotalCount       *int   `xml:"TotalCount"`
										UnreadCount      *int   `xml:"UnreadCount"`
										ChildFolderCount int    `xml:"ChildFolderCount"`
									} `xml:"Folder"`
								} `xml:"Folders"`
							} `xml:"RootFolder"`
						} `xml:"FindFolderResponseMessage"`
					} `xml:"ResponseMessages"`
				} `xml:"FindFolderResponse"`
			} `xml:"Body"`
		}
		if err := xml.Unmarshal(data, &parsed); err != nil {
			return nil, fmt.Errorf("解析 EWS 文件夹列表失败：%w", err)
		}
		msg := parsed.Body.Response.Messages.Item
		if msg.ResponseClass != "" && msg.ResponseClass != "Success" {
			return nil, newEWSResponseError("FindFolder", "拉取文件夹", msg.ResponseClass, msg.ResponseCode, msg.MessageText)
		}

		batch := msg.RootFolder.Folders.Folder
		for _, f := range batch {
			if f.FolderID.ID == "" {
				continue
			}
			// 仅保留邮件类文件夹（空 FolderClass 或 IPF.Note*），过滤日志/注释/快速步骤/同步问题等系统杂项
			if !isMailFolderClass(f.FolderClass, f.DisplayName) {
				continue
			}
			folders = append(folders, Folder{
				ID:               folderLocalID(accountID, f.FolderID.ID),
				AccountID:        accountID,
				RemoteID:         f.FolderID.ID,
				ParentRemoteID:   f.ParentFolderID.ID,
				DisplayName:      f.DisplayName,
				FolderType:       classifyFolderName(f.DisplayName),
				UnreadCount:      optionalRemoteCount(f.UnreadCount),
				TotalCount:       optionalRemoteCount(f.TotalCount),
				ChildFolderCount: f.ChildFolderCount,
			})
		}

		if msg.RootFolder.IncludesLastItemInRange || len(batch) == 0 {
			break
		}
		nextOffset := msg.RootFolder.IndexedPagingOffset
		if nextOffset <= offset {
			nextOffset = offset + len(batch)
		}
		offset = nextOffset
	}

	// 将不在顶层的子文件夹的 folderType 规范为 custom，避免名为“收件箱/xxx”的子目录被误并入主收件箱聚合
	return normalizeFolderHierarchyTypes(folders), nil
}

func isMailFolderClass(folderClass, displayName string) bool {
	fc := strings.TrimSpace(folderClass)
	if fc != "" {
		// Exchange 邮件文件夹为 IPF.Note（或子类型 IPF.Note.xxx）；排除 IPF.Appointment / Contact / Journal / StickyNote / Configuration 等
		if !strings.HasPrefix(strings.ToUpper(fc), "IPF.NOTE") {
			return false
		}
	}
	lowerName := strings.ToLower(strings.TrimSpace(displayName))
	switch lowerName {
	case "conversation action settings", "quick step settings", "快速步骤设置",
		"sync issues", "同步问题", "conflicts", "冲突",
		"local failures", "本地故障", "server failures", "服务器故障",
		"yammer root", "yammer 根目录", "externalcontacts",
		"files", "文件", "journal", "日志", "notes", "注释", "rss feeds", "rss 源":
		return false
	}
	return true
}

func normalizeFolderHierarchyTypes(folders []Folder) []Folder {
	remoteIDs := make(map[string]struct{}, len(folders))
	for _, f := range folders {
		remoteIDs[f.RemoteID] = struct{}{}
	}
	for i := range folders {
		if folders[i].ParentRemoteID != "" {
			if _, hasParentInTree := remoteIDs[folders[i].ParentRemoteID]; hasParentInTree {
				// 它是某个已知文件夹的子目录，保持 custom 以便树状展开展示，不与顶层主收件箱混淆
				folders[i].FolderType = "custom"
			}
		}
	}
	return folders
}

func (c *EWSClient) readFolderCounts(ctx context.Context, endpoint string, auth EWSAuthType, username, password, folder string) (remoteFolderCounts, error) {
	body := `<m:GetFolder><m:FolderShape><t:BaseShape>IdOnly</t:BaseShape><t:AdditionalProperties>` +
		`<t:FieldURI FieldURI="folder:UnreadCount"/><t:FieldURI FieldURI="folder:TotalCount"/>` +
		`</t:AdditionalProperties></m:FolderShape><m:FolderIds><t:FolderId Id="` + xmlEscape(folder) + `"/></m:FolderIds></m:GetFolder>`
	data, err := c.doSOAP(ctx, endpoint, auth, username, password, body)
	if err != nil {
		return remoteFolderCounts{}, err
	}
	var raw struct {
		Results []struct {
			Class   string `xml:"ResponseClass,attr"`
			Code    string `xml:"ResponseCode"`
			Folders []struct {
				Key struct {
					ID string `xml:"Id,attr"`
				} `xml:"FolderId"`
				Unread *int `xml:"UnreadCount"`
				Total  *int `xml:"TotalCount"`
			} `xml:"Folders>Folder"`
		} `xml:"Body>GetFolderResponse>ResponseMessages>GetFolderResponseMessage"`
	}
	if err := xml.Unmarshal(data, &raw); err != nil {
		return remoteFolderCounts{}, err
	}
	if len(raw.Results) != 1 || raw.Results[0].Class != "Success" || len(raw.Results[0].Folders) != 1 {
		return remoteFolderCounts{}, errors.New("EWS 文件夹统计响应不完整")
	}
	f := raw.Results[0].Folders[0]
	if f.Key.ID != folder || f.Unread == nil || f.Total == nil {
		return remoteFolderCounts{}, errors.New("EWS 文件夹统计响应不完整")
	}
	return remoteFolderCounts{*f.Unread, *f.Total}, nil
}

func (c *EWSClient) readFolderUnreadCandidates(ctx context.Context, endpoint string, auth EWSAuthType, username, password, folder string, ids []string) (map[string]folderRemoteUnreadState, error) {
	for _, id := range ids {
		if id == "" || strings.HasPrefix(id, "eas:") {
			return nil, errors.New("候选邮件尚未取得 EWS 身份")
		}
	}
	out := make(map[string]folderRemoteUnreadState, len(ids))
	for start := 0; start < len(ids); start += 50 {
		batch := ids[start:min(start+50, len(ids))]
		var body strings.Builder
		body.WriteString(`<m:GetItem><m:ItemShape><t:BaseShape>IdOnly</t:BaseShape><t:AdditionalProperties>` +
			`<t:FieldURI FieldURI="item:ParentFolderId"/><t:FieldURI FieldURI="message:IsRead"/>` +
			`</t:AdditionalProperties></m:ItemShape><m:ItemIds>`)
		for _, id := range batch {
			body.WriteString(`<t:ItemId Id="` + xmlEscape(id) + `"/>`)
		}
		body.WriteString(`</m:ItemIds></m:GetItem>`)
		data, err := c.doSOAP(ctx, endpoint, auth, username, password, body.String())
		if err != nil {
			return nil, err
		}
		type readItem struct {
			Key struct {
				ID string `xml:"Id,attr"`
			} `xml:"ItemId"`
			Parent struct {
				ID string `xml:"Id,attr"`
			} `xml:"ParentFolderId"`
			Read *bool `xml:"IsRead"`
		}
		var raw struct {
			Results []struct {
				Class string `xml:"ResponseClass,attr"`
				Code  string `xml:"ResponseCode"`
				Items struct {
					Messages []readItem `xml:",any"`
				} `xml:"Items"`
			} `xml:"Body>GetItemResponse>ResponseMessages>GetItemResponseMessage"`
		}
		if err := xml.Unmarshal(data, &raw); err != nil {
			return nil, err
		}
		if len(raw.Results) != len(batch) {
			return nil, errors.New("EWS 批量读态响应不完整")
		}
		for i, res := range raw.Results {
			id := batch[i]
			if res.Class == "Error" && res.Code == "ErrorItemNotFound" {
				out[id] = folderRemoteAbsent
				continue
			}
			if res.Class != "Success" || len(res.Items.Messages) != 1 {
				return nil, errors.New("EWS 无法核验候选邮件读态")
			}
			m := res.Items.Messages[0]
			if m.Key.ID != id || m.Parent.ID == "" || m.Read == nil {
				return nil, errors.New("EWS 批量读态响应无法对应请求")
			}
			out[id] = remoteUnreadState(folder, m.Parent.ID, *m.Read)
		}
	}
	return out, nil
}

// FetchFolderMessages L1：按滑动时间窗与偏移分页拉取 EWS 邮件元数据（不拉正文和附件）。
func (c *EWSClient) FetchFolderMessages(
	ctx context.Context,
	accountID, folderID, folderRemoteID, endpoint string,
	authType EWSAuthType, username, password string,
	windowDays int,
	cursor string,
	pageSize int,
) (RemoteMessagePage, error) {
	if pageSize <= 0 || pageSize > 100 {
		pageSize = 50
	}
	if syntheticEWSFolderRemoteID(folderRemoteID) {
		return RemoteMessagePage{}, errors.New("拒绝把占位文件夹当作 EWS FolderId 发送")
	}
	offset := 0
	if strings.TrimSpace(cursor) != "" {
		if parsed, err := strconv.Atoi(strings.TrimSpace(cursor)); err == nil && parsed > 0 {
			offset = parsed
		}
	}

	restrictionXML := ""
	// 当未处于手动“加载更早邮件”分页时，使用滑动时间窗限制本地只同步近期邮件
	if windowDays > 0 && offset == 0 {
		cutoff := time.Now().UTC().AddDate(0, 0, -windowDays).Format(time.RFC3339)
		restrictionXML = fmt.Sprintf(
			`<m:Restriction><t:IsGreaterThanOrEqualTo>`+
				`<t:FieldURI FieldURI="item:DateTimeReceived"/>`+
				`<t:FieldURIOrConstant><t:Constant Value="%s"/></t:FieldURIOrConstant>`+
				`</t:IsGreaterThanOrEqualTo></m:Restriction>`,
			xmlEscape(cutoff),
		)
	}

	body := fmt.Sprintf(
		`<m:FindItem Traversal="Shallow">`+
			`<m:ItemShape><t:BaseShape>IdOnly</t:BaseShape><t:AdditionalProperties>`+
			`<t:FieldURI FieldURI="item:Subject"/>`+
			`<t:FieldURI FieldURI="item:DateTimeReceived"/>`+
			`<t:FieldURI FieldURI="item:HasAttachments"/>`+
			`<t:FieldURI FieldURI="item:ConversationId"/>`+
			`<t:FieldURI FieldURI="item:Preview"/>`+
			`<t:FieldURI FieldURI="item:DisplayTo"/>`+
			`<t:FieldURI FieldURI="item:Flag"/>`+
			`<t:FieldURI FieldURI="item:Importance"/>`+
			`<t:FieldURI FieldURI="item:Categories"/>`+
			`<t:FieldURI FieldURI="calendar:Start"/>`+
			`<t:FieldURI FieldURI="calendar:End"/>`+
			`<t:FieldURI FieldURI="calendar:Location"/>`+
			`<t:FieldURI FieldURI="calendar:IsAllDayEvent"/>`+
			`<t:FieldURI FieldURI="calendar:Organizer"/>`+
			`<t:FieldURI FieldURI="calendar:MyResponseType"/>`+
			`<t:ExtendedFieldURI PropertyTag="0x1081" PropertyType="Integer"/>`+
			`<t:FieldURI FieldURI="message:From"/>`+
			`<t:FieldURI FieldURI="message:IsRead"/>`+
			`<t:FieldURI FieldURI="message:InternetMessageId"/>`+
			`</t:AdditionalProperties></m:ItemShape>`+
			`<m:IndexedPageItemView MaxEntriesReturned="%d" Offset="%d" BasePoint="Beginning"/>`+
			`%s`+
			`<m:SortOrder><t:FieldOrder Order="Descending"><t:FieldURI FieldURI="item:DateTimeReceived"/></t:FieldOrder></m:SortOrder>`+
			`<m:ParentFolderIds><t:FolderId Id="%s"/></m:ParentFolderIds>`+
			`</m:FindItem>`,
		pageSize, offset, restrictionXML, xmlEscape(folderRemoteID),
	)

	data, err := c.doSOAP(ctx, endpoint, authType, username, password, body)
	if err != nil {
		return RemoteMessagePage{}, err
	}
	return parseEWSFindItemResponse(data, accountID, folderID, offset)
}

// FetchMessageBody L2：按需拉取单封 EWS 邮件完整正文与附件元信息（不包含附件内容字节）。
func (c *EWSClient) FetchMessageBody(ctx context.Context, endpoint string, authType EWSAuthType, username, password, messageID, remoteID string) (RemoteBodyResult, error) {
	return c.fetchMessageItem(ctx, endpoint, authType, username, password, messageID, remoteID, false)
}

func normalizeRecipientSMTPEmail(raw string) string {
	// 先于 TrimSpace 检查控制字符（C0/C1 含 U+0085）与零宽/格式字符（如 U+FEFF），防止被 TrimSpace 静默吞掉。
	if raw == "" || hasDisallowedAddressRune(raw) {
		return ""
	}
	v := strings.TrimSpace(raw)
	if strings.HasPrefix(strings.ToLower(v), "smtp:") {
		v = strings.TrimSpace(v[5:])
	}
	if v == "" || isExchangeDN(v) || !isValidSMTPEnvelopeAddress(v) {
		return ""
	}
	return v
}

func isExchangeDN(email string) bool {
	lower := strings.ToLower(strings.TrimSpace(email))
	return strings.HasPrefix(lower, "/o=") || strings.HasPrefix(lower, "ex:")
}

// FetchMessageRecipients 只请求收件人与抄送，复用正文请求的会议消息和地址解析。
func (c *EWSClient) FetchMessageRecipients(ctx context.Context, endpoint string, authType EWSAuthType, username, password, remoteID string) (RemoteBodyResult, error) {
	return c.fetchMessageItem(ctx, endpoint, authType, username, password, "", remoteID, true)
}

func (c *EWSClient) fetchMessageItem(ctx context.Context, endpoint string, authType EWSAuthType, username, password, messageID, remoteID string, recipientsOnly bool) (RemoteBodyResult, error) {
	fields := `<t:FieldURI FieldURI="message:ToRecipients"/><t:FieldURI FieldURI="message:CcRecipients"/>`
	bodyType := ""
	if !recipientsOnly {
		bodyType = `<t:BodyType>Best</t:BodyType>`
		fields += `<t:FieldURI FieldURI="item:Body"/>` +
			`<t:FieldURI FieldURI="item:Attachments"/>` +
			`<t:FieldURI FieldURI="item:InternetMessageHeaders"/>` +
			`<t:FieldURI FieldURI="item:Subject"/>` +
			`<t:FieldURI FieldURI="item:DateTimeReceived"/>` +
			`<t:FieldURI FieldURI="message:InternetMessageId"/>` +
			`<t:FieldURI FieldURI="message:From"/>` +
			`<t:FieldURI FieldURI="item:ConversationId"/>` +
			`<t:FieldURI FieldURI="message:BccRecipients"/>`
	}
	body := fmt.Sprintf(`<m:GetItem><m:ItemShape><t:BaseShape>IdOnly</t:BaseShape>%s`+
		`<t:AdditionalProperties>%s</t:AdditionalProperties></m:ItemShape>`+
		`<m:ItemIds><t:ItemId Id="%s"/></m:ItemIds></m:GetItem>`, bodyType, fields, xmlEscape(remoteID))

	data, err := c.doSOAP(ctx, endpoint, authType, username, password, body)
	if err != nil {
		return RemoteBodyResult{}, err
	}

	type ewsMailboxXML struct {
		RoutingType  string `xml:"RoutingType"`
		Name         string `xml:"Name"`
		EmailAddress string `xml:"EmailAddress"`
	}
	type ewsBodyItem struct {
		ItemID struct {
			ID string `xml:"Id,attr"`
		} `xml:"ItemId"`
		Subject           string `xml:"Subject"`
		InternetMessageID string `xml:"InternetMessageId"`
		DateTimeReceived  string `xml:"DateTimeReceived"`
		ConversationID    struct {
			ID string `xml:"Id,attr"`
		} `xml:"ConversationId"`
		From struct {
			Mailbox ewsMailboxXML `xml:"Mailbox"`
		} `xml:"From"`
		Body struct {
			BodyType string `xml:"BodyType,attr"`
			Content  string `xml:",chardata"`
		} `xml:"Body"`
		ToRecipients struct {
			Mailbox []ewsMailboxXML `xml:"Mailbox"`
		} `xml:"ToRecipients"`
		CcRecipients struct {
			Mailbox []ewsMailboxXML `xml:"Mailbox"`
		} `xml:"CcRecipients"`
		BccRecipients struct {
			Mailbox []ewsMailboxXML `xml:"Mailbox"`
		} `xml:"BccRecipients"`
		InternetMessageHeaders struct {
			Headers []struct {
				Name  string `xml:"HeaderName,attr"`
				Value string `xml:",chardata"`
			} `xml:"InternetMessageHeader"`
		} `xml:"InternetMessageHeaders"`
		Attachments struct {
			FileAttachment []struct {
				AttachmentID struct {
					ID string `xml:"Id,attr"`
				} `xml:"AttachmentId"`
				Name            string `xml:"Name"`
				ContentType     string `xml:"ContentType"`
				ContentID       string `xml:"ContentId"`
				ContentLocation string `xml:"ContentLocation"`
				Size            int64  `xml:"Size"`
				IsInline        bool   `xml:"IsInline"`
			} `xml:"FileAttachment"`
		} `xml:"Attachments"`
	}
	var parsed struct {
		Body struct {
			Response struct {
				Messages struct {
					Item struct {
						ResponseClass string `xml:"ResponseClass,attr"`
						ResponseCode  string `xml:"ResponseCode"`
						MessageText   string `xml:"MessageText"`
						Items         struct {
							Message             []ewsBodyItem `xml:"Message"`
							MeetingRequest      []ewsBodyItem `xml:"MeetingRequest"`
							MeetingCancellation []ewsBodyItem `xml:"MeetingCancellation"`
							MeetingResponse     []ewsBodyItem `xml:"MeetingResponse"`
						} `xml:"Items"`
					} `xml:"GetItemResponseMessage"`
				} `xml:"ResponseMessages"`
			} `xml:"GetItemResponse"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(data, &parsed); err != nil {
		return RemoteBodyResult{}, fmt.Errorf("解析 EWS 正文响应失败：%w", err)
	}
	msg := parsed.Body.Response.Messages.Item
	if msg.ResponseClass != "" && msg.ResponseClass != "Success" {
		return RemoteBodyResult{}, newEWSResponseError("GetItem", "拉取正文", msg.ResponseClass, msg.ResponseCode, msg.MessageText)
	}
	var m ewsBodyItem
	switch {
	case len(msg.Items.Message) > 0:
		m = msg.Items.Message[0]
	case len(msg.Items.MeetingRequest) > 0:
		m = msg.Items.MeetingRequest[0]
	case len(msg.Items.MeetingCancellation) > 0:
		m = msg.Items.MeetingCancellation[0]
	case len(msg.Items.MeetingResponse) > 0:
		m = msg.Items.MeetingResponse[0]
	default:
		return RemoteBodyResult{}, errors.New("未在 Exchange 服务器找到该邮件正文")
	}
	headerMap := make(map[string]string, len(m.InternetMessageHeaders.Headers))
	for _, h := range m.InternetMessageHeaders.Headers {
		k := strings.ToLower(strings.TrimSpace(h.Name))
		if k != "" && headerMap[k] == "" {
			headerMap[k] = h.Value
		}
	}
	// EX 旧式目录地址不能直接用于投递。只按完整地址查询，避免用显示名猜测同名联系人的邮箱。
	resolveCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	resolved := make(map[string]string)
	lookupFailed := false
	resolveDN := func(address string) string {
		if hasDisallowedAddressRune(address) {
			return ""
		}
		dn := strings.TrimSpace(address)
		switch lower := strings.ToLower(dn); {
		case strings.HasPrefix(lower, "ex:"):
			dn = strings.TrimSpace(dn[3:])
		case strings.HasPrefix(lower, "smtp:"):
			dn = strings.TrimSpace(dn[5:])
		}
		if dn == "" {
			return ""
		}
		// 服务器在 RoutingType="EX" 上直接返回有效 SMTP 地址时直接保留，不能因不以 /o= 开头而丢弃。
		if !isExchangeDN(dn) && isValidSMTPEnvelopeAddress(dn) {
			return dn
		}
		key := strings.ToLower(dn)
		if value, ok := resolved[key]; ok {
			return value
		}
		if !strings.HasPrefix(key, "/o=") {
			return ""
		}
		if len(resolved) >= 16 || resolveCtx.Err() != nil {
			lookupFailed = true
			return ""
		}
		matches, err := c.resolveNames(resolveCtx, endpoint, authType, username, password, "EX:"+dn, true)
		if err != nil {
			lookupFailed = true
		}
		resolved[key] = ""
		if err == nil && len(matches) == 1 {
			if valid := normalizeRecipientSMTPEmail(matches[0].Email); valid != "" {
				resolved[key] = valid
			}
		}
		return resolved[key]
	}
	convertEWSMailboxes := func(list []ewsMailboxXML, resolveEX bool) []EmailAddress {
		out := make([]EmailAddress, 0, len(list))
		for _, mb := range list {
			routingType := strings.TrimSpace(mb.RoutingType)
			rawEmail := mb.EmailAddress
			name := strings.TrimSpace(mb.Name)
			email := ""
			if !hasDisallowedAddressRune(rawEmail) {
				email = strings.TrimSpace(rawEmail)
			}
			if resolveEX {
				if hasDisallowedAddressRune(rawEmail) {
					email = ""
				} else if strings.EqualFold(routingType, "EX") || isExchangeDN(email) {
					email = resolveDN(rawEmail)
				} else {
					email = normalizeRecipientSMTPEmail(rawEmail)
				}
				if !isValidSMTPEnvelopeAddress(email) || isExchangeDN(email) {
					email = ""
				}
			}
			if name == "" && email == "" {
				continue
			}
			if name == "" {
				name = email
			}
			out = append(out, EmailAddress{Name: name, Email: email})
		}
		return out
	}
	to := convertEWSMailboxes(m.ToRecipients.Mailbox, true)
	cc := convertEWSMailboxes(m.CcRecipients.Mailbox, true)
	res := RemoteBodyResult{
		To:                    to,
		Cc:                    cc,
		Bcc:                   convertEWSMailboxes(m.BccRecipients.Mailbox, false),
		RecipientLookupFailed: lookupFailed,
		Attachments:           make([]AttachmentMeta, 0, len(m.Attachments.FileAttachment)),
		IsAutomated:           detectAutomatedByHeaders(headerMap),
		InternetMessageID:     strings.TrimSpace(m.InternetMessageID),
		Subject:               strings.TrimSpace(m.Subject),
		SenderName:            strings.TrimSpace(m.From.Mailbox.Name),
		SenderEmail:           strings.TrimSpace(m.From.Mailbox.EmailAddress),
		ReceivedAt:            parseRFC3339Millis(m.DateTimeReceived),
		ConversationID:        strings.TrimSpace(m.ConversationID.ID),
	}
	if strings.EqualFold(m.Body.BodyType, "HTML") {
		res.BodyType = "html"
		res.BodyHTML = m.Body.Content
		res.BodyText = stripHTMLToPlainText(m.Body.Content)
	} else {
		res.BodyType = "text"
		res.BodyText = m.Body.Content
	}
	for _, a := range m.Attachments.FileAttachment {
		if a.AttachmentID.ID == "" {
			continue
		}
		res.Attachments = append(res.Attachments, AttachmentMeta{
			ID:              attachmentLocalID(messageID, a.AttachmentID.ID),
			MessageID:       messageID,
			RemoteID:        a.AttachmentID.ID,
			Name:            a.Name,
			ContentType:     a.ContentType,
			SizeBytes:       a.Size,
			IsInline:        a.IsInline,
			ContentID:       a.ContentID,
			ContentLocation: a.ContentLocation,
		})
	}
	return res, nil
}

// DownloadAttachment L3：按需调用 EWS GetAttachment 下载单个文件附件。
func (c *EWSClient) DownloadAttachment(ctx context.Context, endpoint string, authType EWSAuthType, username, password, attachmentRemoteID string) ([]byte, error) {
	body := fmt.Sprintf(
		`<m:GetAttachment><m:AttachmentIds><t:AttachmentId Id="%s"/></m:AttachmentIds></m:GetAttachment>`,
		xmlEscape(attachmentRemoteID),
	)
	data, err := c.doSOAP(ctx, endpoint, authType, username, password, body)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Body struct {
			Response struct {
				Messages struct {
					Item struct {
						ResponseClass string `xml:"ResponseClass,attr"`
						ResponseCode  string `xml:"ResponseCode"`
						MessageText   string `xml:"MessageText"`
						Attachments   struct {
							FileAttachment []struct {
								Content string `xml:"Content"`
							} `xml:"FileAttachment"`
						} `xml:"Attachments"`
					} `xml:"GetAttachmentResponseMessage"`
				} `xml:"ResponseMessages"`
			} `xml:"GetAttachmentResponse"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("解析 EWS 附件响应失败：%w", err)
	}
	msg := parsed.Body.Response.Messages.Item
	if msg.ResponseClass != "" && msg.ResponseClass != "Success" {
		return nil, newEWSResponseError("GetAttachment", "下载附件", msg.ResponseClass, msg.ResponseCode, msg.MessageText)
	}
	if len(msg.Attachments.FileAttachment) == 0 || msg.Attachments.FileAttachment[0].Content == "" {
		return nil, errors.New("未返回附件文件内容")
	}
	return base64.StdEncoding.DecodeString(strings.TrimSpace(msg.Attachments.FileAttachment[0].Content))
}

// EWSSearchFolder 是一次远端检索要覆盖的已知邮件夹。
// DistinguishedID 使用 EWS DistinguishedFolderId，例如 inbox、sentitems、archive。
type EWSSearchFolder struct {
	DistinguishedID string
	FolderID        string
	Traversal       string
	Optional        bool
}

// SearchMessages 通过 EWS FindItem + QueryString 检索历史邮件。
// 调用方应至少传入收件箱和已发送。FindItem 只使用 Shallow。
// 某个夹没有自己的本地 FolderID 时，命中保持空文件夹，不借用其他夹的 id。
func (c *EWSClient) SearchMessages(ctx context.Context, accountID, endpoint string, authType EWSAuthType, username, password, query string, limit int, folders []EWSSearchFolder) ([]MessageSummary, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return []MessageSummary{}, nil
	}
	if limit <= 0 || limit > 50 {
		limit = 25
	}
	if len(folders) == 0 {
		folders = []EWSSearchFolder{{DistinguishedID: "inbox", Traversal: "Shallow"}}
	}

	var firstErr error
	seen := make(map[string]struct{})
	out := make([]MessageSummary, 0)
	for _, folder := range folders {
		if strings.TrimSpace(folder.DistinguishedID) == "" || ctx.Err() != nil {
			continue
		}
		hits, err := c.searchEWSFolder(ctx, accountID, endpoint, authType, username, password, q, limit, folder)
		if err != nil {
			if folder.Optional || ewsFolderNotFound(err) {
				continue
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		for _, item := range hits {
			if item.RemoteID == "" {
				continue
			}
			if _, ok := seen[item.RemoteID]; ok {
				continue
			}
			seen[item.RemoteID] = struct{}{}
			out = append(out, item)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ReceivedAt > out[j].ReceivedAt })
	if len(out) > limit {
		out = out[:limit]
	}
	if len(out) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

func (c *EWSClient) searchEWSFolder(ctx context.Context, accountID, endpoint string, authType EWSAuthType, username, password, query string, limit int, folder EWSSearchFolder) ([]MessageSummary, error) {
	page, err := c.findEWSByQuery(ctx, accountID, endpoint, authType, username, password, query, limit, folder.DistinguishedID, folder.FolderID)
	if err != nil {
		return nil, err
	}
	for i := range page.Messages {
		// 空字符串也要写回去，避免解析阶段残留别的夹的 id。
		page.Messages[i].FolderID = folder.FolderID
		page.Messages[i].Source = "remote-search"
		page.Messages[i].searchDistinguishedFolder = strings.TrimSpace(folder.DistinguishedID)
	}
	return page.Messages, nil
}

func (c *EWSClient) findEWSByQuery(ctx context.Context, accountID, endpoint string, authType EWSAuthType, username, password, query string, limit int, distinguishedID, folderID string) (RemoteMessagePage, error) {
	body := fmt.Sprintf(
		`<m:FindItem Traversal="Shallow">`+
			`<m:ItemShape><t:BaseShape>IdOnly</t:BaseShape><t:AdditionalProperties>`+
			`<t:FieldURI FieldURI="item:Subject"/>`+
			`<t:FieldURI FieldURI="item:DateTimeReceived"/>`+
			`<t:FieldURI FieldURI="item:HasAttachments"/>`+
			`<t:FieldURI FieldURI="item:ConversationId"/>`+
			`<t:FieldURI FieldURI="item:Preview"/>`+
			`<t:FieldURI FieldURI="item:DisplayTo"/>`+
			`<t:FieldURI FieldURI="item:Flag"/>`+
			`<t:FieldURI FieldURI="item:Importance"/>`+
			`<t:FieldURI FieldURI="item:Categories"/>`+
			`<t:FieldURI FieldURI="calendar:Start"/>`+
			`<t:FieldURI FieldURI="calendar:End"/>`+
			`<t:FieldURI FieldURI="calendar:Location"/>`+
			`<t:FieldURI FieldURI="calendar:IsAllDayEvent"/>`+
			`<t:FieldURI FieldURI="calendar:Organizer"/>`+
			`<t:FieldURI FieldURI="calendar:MyResponseType"/>`+
			`<t:ExtendedFieldURI PropertyTag="0x1081" PropertyType="Integer"/>`+
			`<t:FieldURI FieldURI="message:From"/>`+
			`<t:FieldURI FieldURI="message:IsRead"/>`+
			`<t:FieldURI FieldURI="message:InternetMessageId"/>`+
			`</t:AdditionalProperties></m:ItemShape>`+
			`<m:IndexedPageItemView MaxEntriesReturned="%d" Offset="0" BasePoint="Beginning"/>`+
			`<m:ParentFolderIds><t:DistinguishedFolderId Id="%s"/></m:ParentFolderIds>`+
			`<m:QueryString>%s</m:QueryString>`+
			`</m:FindItem>`,
		limit, xmlEscape(distinguishedID), xmlEscape(query),
	)
	data, err := c.doSOAP(ctx, endpoint, authType, username, password, body)
	if err != nil {
		return RemoteMessagePage{}, err
	}
	return parseEWSFindItemResponse(data, accountID, folderID, 0)
}

func ewsFolderNotFound(err error) bool {
	e := asEWSRequestError(err)
	if e == nil {
		return false
	}
	return strings.Contains(strings.ToLower(e.ResponseCode), "foldernotfound")
}

type ewsFindItemEntry struct {
	ItemID struct {
		ID string `xml:"Id,attr"`
	} `xml:"ItemId"`
	Subject           string `xml:"Subject"`
	DateTimeReceived  string `xml:"DateTimeReceived"`
	HasAttachments    bool   `xml:"HasAttachments"`
	IsRead            bool   `xml:"IsRead"`
	Preview           string `xml:"Preview"`
	DisplayTo         string `xml:"DisplayTo"`
	InternetMessageID string `xml:"InternetMessageId"`
	Flag              struct {
		FlagStatus string `xml:"FlagStatus"`
	} `xml:"Flag"`
	Importance string `xml:"Importance"`
	Categories struct {
		String []string `xml:"String"`
	} `xml:"Categories"`
	ExtendedProperty []struct {
		ExtendedFieldURI struct {
			PropertyTag string `xml:"PropertyTag,attr"`
		} `xml:"ExtendedFieldURI"`
		Value string `xml:"Value"`
	} `xml:"ExtendedProperty"`
	ConversationID struct {
		ID string `xml:"Id,attr"`
	} `xml:"ConversationId"`
	From struct {
		Mailbox struct {
			Name         string `xml:"Name"`
			EmailAddress string `xml:"EmailAddress"`
		} `xml:"Mailbox"`
	} `xml:"From"`
	// 会议邀请专属字段（仅 MeetingRequest / MeetingCancellation / MeetingResponse 携带）
	Start          string `xml:"Start"`
	End            string `xml:"End"`
	Location       string `xml:"Location"`
	IsAllDayEvent  bool   `xml:"IsAllDayEvent"`
	MyResponseType string `xml:"MyResponseType"`
	Organizer      struct {
		Mailbox struct {
			Name         string `xml:"Name"`
			EmailAddress string `xml:"EmailAddress"`
		} `xml:"Mailbox"`
	} `xml:"Organizer"`
}

func parseEWSFindItemResponse(data []byte, accountID, folderID string, currentOffset int) (RemoteMessagePage, error) {
	var parsed struct {
		Body struct {
			Response struct {
				Messages struct {
					Item struct {
						ResponseClass string `xml:"ResponseClass,attr"`
						ResponseCode  string `xml:"ResponseCode"`
						MessageText   string `xml:"MessageText"`
						RootFolder    struct {
							IncludesLastItemInRange bool `xml:"IncludesLastItemInRange,attr"`
							IndexedPagingOffset     int  `xml:"IndexedPagingOffset,attr"`
							Items                   struct {
								Message             []ewsFindItemEntry `xml:"Message"`
								MeetingRequest      []ewsFindItemEntry `xml:"MeetingRequest"`
								MeetingCancellation []ewsFindItemEntry `xml:"MeetingCancellation"`
								MeetingResponse     []ewsFindItemEntry `xml:"MeetingResponse"`
							} `xml:"Items"`
						} `xml:"RootFolder"`
					} `xml:"FindItemResponseMessage"`
				} `xml:"ResponseMessages"`
			} `xml:"FindItemResponse"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(data, &parsed); err != nil {
		return RemoteMessagePage{}, fmt.Errorf("解析 EWS 邮件列表失败：%w", err)
	}
	msg := parsed.Body.Response.Messages.Item
	if msg.ResponseClass != "" && msg.ResponseClass != "Success" {
		return RemoteMessagePage{}, newEWSResponseError("FindItem", "拉取邮件列表", msg.ResponseClass, msg.ResponseCode, msg.MessageText)
	}

	type taggedItem struct {
		entry       ewsFindItemEntry
		meetingType string
	}
	var allItems []taggedItem
	for _, it := range msg.RootFolder.Items.Message {
		allItems = append(allItems, taggedItem{entry: it})
	}
	for _, it := range msg.RootFolder.Items.MeetingRequest {
		allItems = append(allItems, taggedItem{entry: it, meetingType: "request"})
	}
	for _, it := range msg.RootFolder.Items.MeetingCancellation {
		allItems = append(allItems, taggedItem{entry: it, meetingType: "cancellation"})
	}
	for _, it := range msg.RootFolder.Items.MeetingResponse {
		allItems = append(allItems, taggedItem{entry: it, meetingType: "response"})
	}

	list := make([]MessageSummary, 0, len(allItems))
	for _, wrapped := range allItems {
		it := wrapped.entry
		if it.ItemID.ID == "" {
			continue
		}
		senderName := strings.TrimSpace(it.From.Mailbox.Name)
		senderEmail := strings.TrimSpace(it.From.Mailbox.EmailAddress)
		if senderName == "" && it.Organizer.Mailbox.Name != "" {
			senderName = strings.TrimSpace(it.Organizer.Mailbox.Name)
		}
		if senderEmail == "" && it.Organizer.Mailbox.EmailAddress != "" {
			senderEmail = strings.TrimSpace(it.Organizer.Mailbox.EmailAddress)
		}
		if senderName == "" {
			senderName = senderEmail
		}
		if senderName == "" {
			senderName = "未知发件人"
		}
		subject := strings.TrimSpace(it.Subject)
		if subject == "" {
			subject = "（无主题）"
		}
		toList := parseDisplayToAddresses(it.DisplayTo)
		lastVerb := ""
		for _, ep := range it.ExtendedProperty {
			tag := strings.ToLower(strings.TrimSpace(ep.ExtendedFieldURI.PropertyTag))
			if tag == "0x1081" || tag == "4225" {
				switch strings.TrimSpace(ep.Value) {
				case "102":
					lastVerb = "replied"
				case "103":
					lastVerb = "replied_all"
				case "104":
					lastVerb = "forwarded"
				}
			}
		}
		flagSt := ""
		if strings.EqualFold(it.Flag.FlagStatus, "Flagged") {
			flagSt = "flagged"
		} else if strings.EqualFold(it.Flag.FlagStatus, "Complete") {
			flagSt = "complete"
		}
		var meeting *MeetingInfo
		if wrapped.meetingType != "" {
			userResp := "none"
			switch strings.ToLower(strings.TrimSpace(it.MyResponseType)) {
			case "accept":
				userResp = "accepted"
			case "tentative":
				userResp = "tentative"
			case "decline":
				userResp = "declined"
			}
			orgName := strings.TrimSpace(it.Organizer.Mailbox.Name)
			if orgName == "" {
				orgName = senderName
			}
			orgEmail := strings.TrimSpace(it.Organizer.Mailbox.EmailAddress)
			if orgEmail == "" {
				orgEmail = senderEmail
			}
			meeting = &MeetingInfo{
				MessageType:       wrapped.meetingType,
				StartTime:         parseMeetingTimeMillis(it.Start),
				EndTime:           parseMeetingTimeMillis(it.End),
				Location:          strings.TrimSpace(it.Location),
				OrganizerName:     orgName,
				OrganizerEmail:    orgEmail,
				AllDay:            it.IsAllDayEvent,
				ResponseRequested: wrapped.meetingType == "request",
				UserResponse:      userResp,
			}
		}
		list = append(list, MessageSummary{
			ID:                messageLocalID(accountID, it.ItemID.ID),
			AccountID:         accountID,
			FolderID:          folderID,
			RemoteID:          it.ItemID.ID,
			ConversationID:    it.ConversationID.ID,
			InternetMessageID: it.InternetMessageID,
			Subject:           subject,
			SenderName:        senderName,
			SenderEmail:       senderEmail,
			To:                toList,
			ReceivedAt:        parseRFC3339Millis(it.DateTimeReceived),
			BodyPreview:       strings.TrimSpace(it.Preview),
			IsRead:            it.IsRead,
			HasAttachments:    it.HasAttachments,
			LocalStarred:      flagSt == "flagged",
			FlagStatus:        flagSt,
			Importance:        normalizeImportance(it.Importance),
			LastVerb:          lastVerb,
			Categories:        nonNilStrings(it.Categories.String),
			Meeting:           meeting,
			Source:            "local",
		})
	}

	hasMore := !msg.RootFolder.IncludesLastItemInRange && len(allItems) > 0
	nextCursor := ""
	if hasMore {
		nextOffset := msg.RootFolder.IndexedPagingOffset
		if nextOffset <= currentOffset {
			nextOffset = currentOffset + len(allItems)
		}
		nextCursor = strconv.Itoa(nextOffset)
	}
	return RemoteMessagePage{
		Messages:   list,
		NextCursor: nextCursor,
		HasMore:    hasMore,
	}, nil
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// ---- EWS 写操作（仅在账号关闭只读保护并由用户显式触发时调用） ----

func buildEWSMailboxListXML(addresses []string) string {
	var b strings.Builder
	for _, raw := range addresses {
		addr := strings.TrimSpace(raw)
		if addr == "" {
			continue
		}
		b.WriteString(`<t:Mailbox><t:EmailAddress>`)
		b.WriteString(xmlEscape(addr))
		b.WriteString(`</t:EmailAddress></t:Mailbox>`)
	}
	return b.String()
}

func parseEWSSimpleResponse(data []byte) (responseClass, responseCode, messageText string, err error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, derr := dec.Token()
		if derr == io.EOF {
			break
		}
		if derr != nil {
			return "", "", "", derr
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if strings.HasSuffix(se.Name.Local, "ResponseMessage") {
			for _, attr := range se.Attr {
				if attr.Name.Local == "ResponseClass" {
					responseClass = attr.Value
				}
			}
			var inner struct {
				MessageText  string `xml:"MessageText"`
				ResponseCode string `xml:"ResponseCode"`
			}
			if decErr := dec.DecodeElement(&inner, &se); decErr == nil {
				return responseClass, inner.ResponseCode, inner.MessageText, nil
			}
		}
	}
	return "", "", "", nil
}

func (c *EWSClient) getItemChangeKey(ctx context.Context, endpoint string, authType EWSAuthType, username, password, remoteID string) (string, error) {
	body := fmt.Sprintf(
		`<m:GetItem><m:ItemShape><t:BaseShape>IdOnly</t:BaseShape></m:ItemShape><m:ItemIds><t:ItemId Id="%s"/></m:ItemIds></m:GetItem>`,
		xmlEscape(remoteID),
	)
	data, err := c.doSOAP(ctx, endpoint, authType, username, password, body)
	if err != nil {
		return "", err
	}
	type ewsKeyItem struct {
		ItemID struct {
			ID        string `xml:"Id,attr"`
			ChangeKey string `xml:"ChangeKey,attr"`
		} `xml:"ItemId"`
	}
	var parsed struct {
		Body struct {
			Response struct {
				Messages struct {
					Item struct {
						ResponseClass string `xml:"ResponseClass,attr"`
						MessageText   string `xml:"MessageText"`
						Items         struct {
							Message             []ewsKeyItem `xml:"Message"`
							MeetingRequest      []ewsKeyItem `xml:"MeetingRequest"`
							MeetingCancellation []ewsKeyItem `xml:"MeetingCancellation"`
							MeetingResponse     []ewsKeyItem `xml:"MeetingResponse"`
						} `xml:"Items"`
					} `xml:"GetItemResponseMessage"`
				} `xml:"ResponseMessages"`
			} `xml:"GetItemResponse"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(data, &parsed); err != nil {
		return "", err
	}
	msg := parsed.Body.Response.Messages.Item
	if msg.ResponseClass != "" && msg.ResponseClass != "Success" {
		return "", fmt.Errorf("获取邮件版本失败：%s", msg.MessageText)
	}
	for _, list := range [][]ewsKeyItem{msg.Items.Message, msg.Items.MeetingRequest, msg.Items.MeetingCancellation, msg.Items.MeetingResponse} {
		if len(list) > 0 {
			return list[0].ItemID.ChangeKey, nil
		}
	}
	return "", nil
}

func parseEWSCreateItemID(data []byte) (itemID, changeKey, cls, code, msgText string, err error) {
	var parsed struct {
		Body struct {
			Response struct {
				Messages struct {
					Item struct {
						ResponseClass string `xml:"ResponseClass,attr"`
						ResponseCode  string `xml:"ResponseCode"`
						MessageText   string `xml:"MessageText"`
						Items         struct {
							Message []struct {
								ItemID struct {
									ID        string `xml:"Id,attr"`
									ChangeKey string `xml:"ChangeKey,attr"`
								} `xml:"ItemId"`
							} `xml:"Message"`
						} `xml:"Items"`
					} `xml:"CreateItemResponseMessage"`
				} `xml:"ResponseMessages"`
			} `xml:"CreateItemResponse"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(data, &parsed); err != nil {
		return "", "", "", "", "", err
	}
	msg := parsed.Body.Response.Messages.Item
	if len(msg.Items.Message) > 0 {
		itemID = msg.Items.Message[0].ItemID.ID
		changeKey = msg.Items.Message[0].ItemID.ChangeKey
	}
	return itemID, changeKey, msg.ResponseClass, msg.ResponseCode, msg.MessageText, nil
}

func (c *EWSClient) attachFilesAndSendDraft(ctx context.Context, endpoint string, authType EWSAuthType, username, password, draftID, draftChangeKey string, attachments []outgoingFilePayload) error {
	if len(attachments) > 0 {
		var attXML strings.Builder
		for _, f := range attachments {
			// 严格遵守 EWS FileAttachmentType Schema 元素顺序：Name -> ContentType -> ContentId -> IsInline -> Content
			attXML.WriteString(`<t:FileAttachment><t:Name>`)
			attXML.WriteString(xmlEscape(f.Name))
			attXML.WriteString(`</t:Name>`)
			if f.ContentType != "" {
				attXML.WriteString(`<t:ContentType>`)
				attXML.WriteString(xmlEscape(f.ContentType))
				attXML.WriteString(`</t:ContentType>`)
			}
			if strings.TrimSpace(f.ContentID) != "" {
				attXML.WriteString(`<t:ContentId>`)
				attXML.WriteString(xmlEscape(strings.TrimSpace(f.ContentID)))
				attXML.WriteString(`</t:ContentId>`)
			}
			if f.IsInline {
				attXML.WriteString(`<t:IsInline>true</t:IsInline>`)
			}
			attXML.WriteString(`<t:Content>`)
			attXML.WriteString(base64.StdEncoding.EncodeToString(f.Data))
			attXML.WriteString(`</t:Content></t:FileAttachment>`)
		}
		parentAttr := fmt.Sprintf(`Id="%s"`, xmlEscape(draftID))
		if draftChangeKey != "" {
			parentAttr += fmt.Sprintf(` ChangeKey="%s"`, xmlEscape(draftChangeKey))
		}
		createAttBody := fmt.Sprintf(
			`<m:CreateAttachment><m:ParentItemId %s/><m:Attachments>%s</m:Attachments></m:CreateAttachment>`,
			parentAttr, attXML.String(),
		)
		attResp, err := c.doSOAP(ctx, endpoint, authType, username, password, createAttBody)
		if err != nil {
			return err
		}
		cls, code, msgText, err := parseEWSSimpleResponse(attResp)
		if err != nil {
			return fmt.Errorf("解析 EWS 添加附件响应失败：%w", err)
		}
		if cls != "" && cls != "Success" {
			return fmt.Errorf("EWS 上传附件失败（%s）：%s", code, msgText)
		}
		// 附件挂上后重新获取最新 ChangeKey 再发送
		if refreshedKey, kErr := c.getItemChangeKey(ctx, endpoint, authType, username, password, draftID); kErr == nil && refreshedKey != "" {
			draftChangeKey = refreshedKey
		}
	}

	itemAttr := fmt.Sprintf(`Id="%s"`, xmlEscape(draftID))
	if draftChangeKey != "" {
		itemAttr += fmt.Sprintf(` ChangeKey="%s"`, xmlEscape(draftChangeKey))
	}
	sendBody := fmt.Sprintf(
		`<m:SendItem SaveItemToFolder="true"><m:ItemIds><t:ItemId %s/></m:ItemIds></m:SendItem>`,
		itemAttr,
	)
	sendResp, err := c.doSOAP(ctx, endpoint, authType, username, password, sendBody)
	if err != nil {
		return err
	}
	cls, code, msgText, err := parseEWSSimpleResponse(sendResp)
	if err != nil {
		return fmt.Errorf("解析 EWS 发送草稿响应失败：%w", err)
	}
	if cls != "" && cls != "Success" {
		return fmt.Errorf("EWS 发送邮件失败（%s）：%s", code, msgText)
	}
	return nil
}

// SendMessage 通过 EWS 发送新邮件（支持 HTML 正文、内联图片、抄送、密送与本地附件）并保存副本到已发送邮件。
func (c *EWSClient) SendMessage(ctx context.Context, endpoint string, authType EWSAuthType, username, password, fromName, fromEmail string, to, cc, bcc []string, subject, bodyText, bodyHTML string, attachments []outgoingFilePayload, importance ...string) error {
	toXML := buildEWSMailboxListXML(to)
	if toXML == "" {
		return errors.New("至少需要填写一个有效的收件人邮箱")
	}
	ccXML := buildEWSMailboxListXML(cc)
	bccXML := buildEWSMailboxListXML(bcc)
	disposition := "SendAndSaveCopy"
	if len(attachments) > 0 {
		disposition = "SaveOnly"
	}
	bodyType := "Text"
	bodyContent := bodyText
	if strings.TrimSpace(bodyHTML) != "" {
		bodyType = "HTML"
		bodyContent = bodyHTML
	}
	impTag := ""
	if len(importance) > 0 {
		switch strings.ToLower(strings.TrimSpace(importance[0])) {
		case "high":
			impTag = "<t:Importance>High</t:Importance>"
		case "low":
			impTag = "<t:Importance>Low</t:Importance>"
		}
	}

	buildBody := func(includeFrom bool) string {
		var sb strings.Builder
		sb.WriteString(`<m:CreateItem MessageDisposition="`)
		sb.WriteString(disposition)
		sb.WriteString(`"><m:Items><t:Message>`)
		sb.WriteString(`<t:Subject>`)
		sb.WriteString(xmlEscape(subject))
		sb.WriteString(`</t:Subject>`)
		if impTag != "" {
			sb.WriteString(impTag)
		}
		sb.WriteString(`<t:Body BodyType="`)
		sb.WriteString(bodyType)
		sb.WriteString(`">`)
		sb.WriteString(xmlEscape(bodyContent))
		sb.WriteString(`</t:Body>`)
		sb.WriteString(`<t:ToRecipients>`)
		sb.WriteString(toXML)
		sb.WriteString(`</t:ToRecipients>`)
		if ccXML != "" {
			sb.WriteString(`<t:CcRecipients>`)
			sb.WriteString(ccXML)
			sb.WriteString(`</t:CcRecipients>`)
		}
		if bccXML != "" {
			sb.WriteString(`<t:BccRecipients>`)
			sb.WriteString(bccXML)
			sb.WriteString(`</t:BccRecipients>`)
		}
		if includeFrom && strings.TrimSpace(fromName) != "" && strings.TrimSpace(fromEmail) != "" {
			sb.WriteString(`<t:From><t:Mailbox><t:Name>`)
			sb.WriteString(xmlEscape(strings.TrimSpace(fromName)))
			sb.WriteString(`</t:Name><t:EmailAddress>`)
			sb.WriteString(xmlEscape(strings.TrimSpace(fromEmail)))
			sb.WriteString(`</t:EmailAddress></t:Mailbox></t:From>`)
		}
		sb.WriteString(`</t:Message></m:Items></m:CreateItem>`)
		return sb.String()
	}

	tryFrom := strings.TrimSpace(fromName) != "" && strings.TrimSpace(fromEmail) != ""
	data, err := c.doSOAP(ctx, endpoint, authType, username, password, buildBody(tryFrom))
	if err != nil {
		return err
	}
	draftID, draftCK, cls, code, msgText, err := parseEWSCreateItemID(data)
	if err != nil {
		return fmt.Errorf("解析 EWS 发信响应失败：%w", err)
	}
	// 部分企业 Exchange 策略禁止在 CreateItem 指定自定义 From，遇到 SendAsDenied 时自动回退为服务器默认发件人重试
	if cls != "" && cls != "Success" && tryFrom && (strings.Contains(code, "SendAsDenied") || strings.Contains(strings.ToLower(msgText), "send as")) {
		data, err = c.doSOAP(ctx, endpoint, authType, username, password, buildBody(false))
		if err != nil {
			return err
		}
		draftID, draftCK, cls, code, msgText, err = parseEWSCreateItemID(data)
		if err != nil {
			return fmt.Errorf("解析 EWS 发信响应失败：%w", err)
		}
	}
	if cls != "" && cls != "Success" {
		return fmt.Errorf("EWS 发送邮件失败（%s）：%s", code, msgText)
	}
	if len(attachments) > 0 {
		if draftID == "" {
			return errors.New("EWS 未返回草稿 ID，无法附加文件")
		}
		return c.attachFilesAndSendDraft(ctx, endpoint, authType, username, password, draftID, draftCK, attachments)
	}
	return nil
}

// ReplyMessage 通过 EWS ReplyToItem / ReplyAllToItem 回复邮件（支持 HTML 正文、内联图片、密送与附件），保留原生邮件线程。
func (c *EWSClient) ReplyMessage(ctx context.Context, endpoint string, authType EWSAuthType, username, password, remoteID string, replyAll bool, to, cc, bcc []string, bodyText, bodyHTML string, attachments []outgoingFilePayload) error {
	changeKey, err := c.getItemChangeKey(ctx, endpoint, authType, username, password, remoteID)
	if err != nil {
		return err
	}

	tag := "t:ReplyToItem"
	if replyAll {
		tag = "t:ReplyAllToItem"
	}
	refAttr := fmt.Sprintf(`Id="%s"`, xmlEscape(remoteID))
	if changeKey != "" {
		refAttr += fmt.Sprintf(` ChangeKey="%s"`, xmlEscape(changeKey))
	}
	disposition := "SendAndSaveCopy"
	if len(attachments) > 0 {
		disposition = "SaveOnly"
	}
	bodyType := "Text"
	bodyContent := bodyText
	if strings.TrimSpace(bodyHTML) != "" {
		bodyType = "HTML"
		bodyContent = bodyHTML
	}

	var sb strings.Builder
	sb.WriteString(`<m:CreateItem MessageDisposition="`)
	sb.WriteString(disposition)
	sb.WriteString(`"><m:Items><`)
	sb.WriteString(tag)
	sb.WriteString(`>`)
	if toXML := buildEWSMailboxListXML(to); toXML != "" {
		sb.WriteString(`<t:ToRecipients>`)
		sb.WriteString(toXML)
		sb.WriteString(`</t:ToRecipients>`)
	}
	if ccXML := buildEWSMailboxListXML(cc); ccXML != "" {
		sb.WriteString(`<t:CcRecipients>`)
		sb.WriteString(ccXML)
		sb.WriteString(`</t:CcRecipients>`)
	}
	if bccXML := buildEWSMailboxListXML(bcc); bccXML != "" {
		sb.WriteString(`<t:BccRecipients>`)
		sb.WriteString(bccXML)
		sb.WriteString(`</t:BccRecipients>`)
	}
	sb.WriteString(`<t:ReferenceItemId `)
	sb.WriteString(refAttr)
	sb.WriteString(`/>`)
	sb.WriteString(`<t:NewBodyContent BodyType="`)
	sb.WriteString(bodyType)
	sb.WriteString(`">`)
	sb.WriteString(xmlEscape(bodyContent))
	sb.WriteString(`</t:NewBodyContent></`)
	sb.WriteString(tag)
	sb.WriteString(`></m:Items></m:CreateItem>`)

	data, err := c.doSOAP(ctx, endpoint, authType, username, password, sb.String())
	if err != nil {
		return err
	}
	draftID, draftCK, cls, code, msgText, err := parseEWSCreateItemID(data)
	if err != nil {
		return fmt.Errorf("解析 EWS 回复响应失败：%w", err)
	}
	if cls != "" && cls != "Success" {
		return fmt.Errorf("EWS 回复邮件失败（%s）：%s", code, msgText)
	}
	if len(attachments) > 0 {
		if draftID == "" {
			return errors.New("EWS 未返回回复草稿 ID，无法附加文件")
		}
		return c.attachFilesAndSendDraft(ctx, endpoint, authType, username, password, draftID, draftCK, attachments)
	}
	return nil
}

// ForwardMessage 通过 EWS ForwardItem 原生转发邮件（自动保留原邮件正文与原有附件，支持 HTML 转发说明、内联图片、追加新附件和密送）。
func (c *EWSClient) ForwardMessage(ctx context.Context, endpoint string, authType EWSAuthType, username, password, remoteID string, to, cc, bcc []string, bodyText, bodyHTML string, attachments []outgoingFilePayload) error {
	toXML := buildEWSMailboxListXML(to)
	if toXML == "" {
		return errors.New("转发邮件至少需要填写一个收件人邮箱")
	}
	changeKey, err := c.getItemChangeKey(ctx, endpoint, authType, username, password, remoteID)
	if err != nil {
		return err
	}
	refAttr := fmt.Sprintf(`Id="%s"`, xmlEscape(remoteID))
	if changeKey != "" {
		refAttr += fmt.Sprintf(` ChangeKey="%s"`, xmlEscape(changeKey))
	}
	disposition := "SendAndSaveCopy"
	if len(attachments) > 0 {
		disposition = "SaveOnly"
	}
	bodyType := "Text"
	bodyContent := bodyText
	if strings.TrimSpace(bodyHTML) != "" {
		bodyType = "HTML"
		bodyContent = bodyHTML
	}

	var sb strings.Builder
	sb.WriteString(`<m:CreateItem MessageDisposition="`)
	sb.WriteString(disposition)
	sb.WriteString(`"><m:Items><t:ForwardItem>`)
	sb.WriteString(`<t:ToRecipients>`)
	sb.WriteString(toXML)
	sb.WriteString(`</t:ToRecipients>`)
	if ccXML := buildEWSMailboxListXML(cc); ccXML != "" {
		sb.WriteString(`<t:CcRecipients>`)
		sb.WriteString(ccXML)
		sb.WriteString(`</t:CcRecipients>`)
	}
	if bccXML := buildEWSMailboxListXML(bcc); bccXML != "" {
		sb.WriteString(`<t:BccRecipients>`)
		sb.WriteString(bccXML)
		sb.WriteString(`</t:BccRecipients>`)
	}
	sb.WriteString(`<t:ReferenceItemId `)
	sb.WriteString(refAttr)
	sb.WriteString(`/>`)
	sb.WriteString(`<t:NewBodyContent BodyType="`)
	sb.WriteString(bodyType)
	sb.WriteString(`">`)
	sb.WriteString(xmlEscape(bodyContent))
	sb.WriteString(`</t:NewBodyContent></t:ForwardItem></m:Items></m:CreateItem>`)

	data, err := c.doSOAP(ctx, endpoint, authType, username, password, sb.String())
	if err != nil {
		return err
	}
	draftID, draftCK, cls, code, msgText, err := parseEWSCreateItemID(data)
	if err != nil {
		return fmt.Errorf("解析 EWS 转发响应失败：%w", err)
	}
	if cls != "" && cls != "Success" {
		return fmt.Errorf("EWS 转发邮件失败（%s）：%s", code, msgText)
	}
	if len(attachments) > 0 {
		if draftID == "" {
			return errors.New("EWS 未返回转发草稿 ID，无法附加文件")
		}
		return c.attachFilesAndSendDraft(ctx, endpoint, authType, username, password, draftID, draftCK, attachments)
	}
	return nil
}

// MoveToDeletedItems 安全软删除：调用 EWS DeleteItem(DeleteType="MoveToDeletedItems") 将邮件移入服务器「已删除邮件」文件夹。
func (c *EWSClient) MoveToDeletedItems(ctx context.Context, endpoint string, authType EWSAuthType, username, password, remoteID string) error {
	body := fmt.Sprintf(
		`<m:DeleteItem DeleteType="MoveToDeletedItems"><m:ItemIds><t:ItemId Id="%s"/></m:ItemIds></m:DeleteItem>`,
		xmlEscape(remoteID),
	)
	data, err := c.doSOAP(ctx, endpoint, authType, username, password, body)
	if err != nil {
		return err
	}
	cls, code, msgText, err := parseEWSSimpleResponse(data)
	if err != nil {
		return fmt.Errorf("解析 EWS 删除响应失败：%w", err)
	}
	if cls != "" && cls != "Success" {
		return fmt.Errorf("EWS 移入已删除邮件失败（%s）：%s", code, msgText)
	}
	return nil
}

// SetReadStatus 通过 EWS UpdateItem 将邮件已读/未读状态同步到服务器。
func (c *EWSClient) SetReadStatus(ctx context.Context, endpoint string, authType EWSAuthType, username, password, remoteID string, isRead bool) error {
	changeKey, err := c.getItemChangeKey(ctx, endpoint, authType, username, password, remoteID)
	if err != nil {
		return err
	}
	itemAttr := fmt.Sprintf(`Id="%s"`, xmlEscape(remoteID))
	if changeKey != "" {
		itemAttr += fmt.Sprintf(` ChangeKey="%s"`, xmlEscape(changeKey))
	}
	readVal := "false"
	if isRead {
		readVal = "true"
	}
	body := fmt.Sprintf(
		`<m:UpdateItem MessageDisposition="SaveOnly" ConflictResolution="AlwaysOverwrite">`+
			`<m:ItemChanges><t:ItemChange><t:ItemId %s/>`+
			`<t:Updates><t:SetItemField><t:FieldURI FieldURI="message:IsRead"/>`+
			`<t:Message><t:IsRead>%s</t:IsRead></t:Message></t:SetItemField></t:Updates>`+
			`</t:ItemChange></m:ItemChanges></m:UpdateItem>`,
		itemAttr, readVal,
	)
	data, err := c.doSOAP(ctx, endpoint, authType, username, password, body)
	if err != nil {
		return err
	}
	cls, code, msgText, err := parseEWSSimpleResponse(data)
	if err != nil {
		return fmt.Errorf("解析 EWS 已读状态响应失败：%w", err)
	}
	if cls != "" && cls != "Success" {
		return fmt.Errorf("EWS 更新已读状态失败（%s）：%s", code, msgText)
	}
	return nil
}

// SetFlagStatus 将星标/旗标状态同步到 Exchange 服务器。
func (c *EWSClient) SetFlagStatus(ctx context.Context, endpoint string, authType EWSAuthType, username, password, remoteID string, flagged bool) error {
	changeKey, err := c.getItemChangeKey(ctx, endpoint, authType, username, password, remoteID)
	if err != nil {
		return err
	}
	itemAttr := fmt.Sprintf(`Id="%s"`, xmlEscape(remoteID))
	if changeKey != "" {
		itemAttr += fmt.Sprintf(` ChangeKey="%s"`, xmlEscape(changeKey))
	}
	status := "NotFlagged"
	if flagged {
		status = "Flagged"
	}
	body := fmt.Sprintf(
		`<m:UpdateItem MessageDisposition="SaveOnly" ConflictResolution="AlwaysOverwrite">`+
			`<m:ItemChanges><t:ItemChange><t:ItemId %s/>`+
			`<t:Updates><t:SetItemField><t:FieldURI FieldURI="item:Flag"/>`+
			`<t:Message><t:Flag><t:FlagStatus>%s</t:FlagStatus></t:Flag></t:Message></t:SetItemField></t:Updates>`+
			`</t:ItemChange></m:ItemChanges></m:UpdateItem>`,
		itemAttr, status,
	)
	data, err := c.doSOAP(ctx, endpoint, authType, username, password, body)
	if err != nil {
		return err
	}
	cls, code, msgText, err := parseEWSSimpleResponse(data)
	if err != nil {
		return fmt.Errorf("解析 EWS 星标响应失败：%w", err)
	}
	if cls != "" && cls != "Success" {
		return fmt.Errorf("EWS 更新星标状态失败（%s）：%s", code, msgText)
	}
	return nil
}

// UpdateCategories 将邮件的颜色分类标签同步回 Exchange EWS 服务器。
func (c *EWSClient) UpdateCategories(ctx context.Context, endpoint string, authType EWSAuthType, username, password, remoteID string, categories []string) error {
	changeKey, err := c.getItemChangeKey(ctx, endpoint, authType, username, password, remoteID)
	if err != nil {
		return err
	}
	itemAttr := fmt.Sprintf(`Id="%s"`, xmlEscape(remoteID))
	if changeKey != "" {
		itemAttr += fmt.Sprintf(` ChangeKey="%s"`, xmlEscape(changeKey))
	}
	clean := nonNilStrings(categories)
	var updateXML string
	if len(clean) == 0 {
		updateXML = `<t:DeleteItemField><t:FieldURI FieldURI="item:Categories"/></t:DeleteItemField>`
	} else {
		var catStrs strings.Builder
		for _, name := range clean {
			catStrs.WriteString(`<t:String>`)
			catStrs.WriteString(xmlEscape(name))
			catStrs.WriteString(`</t:String>`)
		}
		updateXML = `<t:SetItemField><t:FieldURI FieldURI="item:Categories"/><t:Message><t:Categories>` + catStrs.String() + `</t:Categories></t:Message></t:SetItemField>`
	}
	body := fmt.Sprintf(
		`<m:UpdateItem MessageDisposition="SaveOnly" ConflictResolution="AlwaysOverwrite">`+
			`<m:ItemChanges><t:ItemChange><t:ItemId %s/>`+
			`<t:Updates>%s</t:Updates>`+
			`</t:ItemChange></m:ItemChanges></m:UpdateItem>`,
		itemAttr, updateXML,
	)
	data, err := c.doSOAP(ctx, endpoint, authType, username, password, body)
	if err != nil {
		return err
	}
	cls, code, msgText, err := parseEWSSimpleResponse(data)
	if err != nil {
		return fmt.Errorf("解析 EWS 分类标签响应失败：%w", err)
	}
	if cls != "" && cls != "Success" {
		return fmt.Errorf("EWS 更新分类标签失败（%s）：%s", code, msgText)
	}
	return nil
}

// mapExchangeCategoryColor 将 Exchange Master CategoryList 的 0~24 色号映射为前端语义色名。
func mapExchangeCategoryColor(code int) string {
	switch code {
	case 0, 15, 20:
		return "red"
	case 1, 16:
		return "orange"
	case 2, 17:
		return "amber"
	case 3, 18:
		return "amber"
	case 4, 19:
		return "green"
	case 5, 21:
		return "teal"
	case 6, 22:
		return "green"
	case 7, 23:
		return "blue"
	case 8, 24:
		return "purple"
	case 9, 10:
		return "pink"
	case 11, 12, 13, 14:
		return "slate"
	default:
		return "blue"
	}
}

// FetchCategoryList 通过 EWS GetUserConfiguration 拉取用户在 Outlook/OWA 定义的主分类颜色列表（CategoryList）。
func (c *EWSClient) FetchCategoryList(ctx context.Context, endpoint string, authType EWSAuthType, username, password string) ([]CategoryPreset, error) {
	body := `<m:GetUserConfiguration>` +
		`<m:UserConfigurationName Name="CategoryList"><t:DistinguishedFolderId Id="calendar"/></m:UserConfigurationName>` +
		`<m:UserConfigurationProperties>XmlData</m:UserConfigurationProperties>` +
		`</m:GetUserConfiguration>`
	data, err := c.doSOAP(ctx, endpoint, authType, username, password, body)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Body struct {
			Response struct {
				Messages struct {
					Item struct {
						ResponseClass     string `xml:"ResponseClass,attr"`
						UserConfiguration struct {
							XMLData string `xml:"XmlData"`
						} `xml:"UserConfiguration"`
					} `xml:"GetUserConfigurationResponseMessage"`
				} `xml:"ResponseMessages"`
			} `xml:"GetUserConfigurationResponse"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(data, &parsed); err != nil {
		return nil, err
	}
	xmlB64 := strings.TrimSpace(parsed.Body.Response.Messages.Item.UserConfiguration.XMLData)
	if xmlB64 == "" {
		return []CategoryPreset{}, nil
	}
	rawXML, err := base64.StdEncoding.DecodeString(xmlB64)
	if err != nil {
		return []CategoryPreset{}, nil
	}
	// 去除可能的 UTF-8 BOM
	rawXML = bytes.TrimPrefix(rawXML, []byte{0xEF, 0xBB, 0xBF})
	var catDoc struct {
		Categories []struct {
			Name  string `xml:"name,attr"`
			Color int    `xml:"color,attr"`
		} `xml:"category"`
	}
	if err := xml.Unmarshal(rawXML, &catDoc); err != nil {
		return []CategoryPreset{}, nil
	}
	out := make([]CategoryPreset, 0, len(catDoc.Categories))
	for _, item := range catDoc.Categories {
		n := strings.TrimSpace(item.Name)
		if n == "" {
			continue
		}
		out = append(out, CategoryPreset{
			Name:  n,
			Color: mapExchangeCategoryColor(item.Color),
		})
	}
	return out, nil
}

// RespondMeeting 调用 EWS CreateItem(AcceptItem / TentativelyAcceptItem / DeclineItem) 回应会议邀请并更新 Exchange 日历。
func (c *EWSClient) RespondMeeting(ctx context.Context, endpoint string, authType EWSAuthType, username, password, remoteID, response, comment string) error {
	tag := ""
	switch strings.ToLower(strings.TrimSpace(response)) {
	case "accept", "accepted":
		tag = "AcceptItem"
	case "tentative":
		tag = "TentativelyAcceptItem"
	case "decline", "declined":
		tag = "DeclineItem"
	default:
		return fmt.Errorf("不支持的会议回应类型：%s", response)
	}
	changeKey, _ := c.getItemChangeKey(ctx, endpoint, authType, username, password, remoteID)
	refAttr := fmt.Sprintf(`Id="%s"`, xmlEscape(remoteID))
	if changeKey != "" {
		refAttr += fmt.Sprintf(` ChangeKey="%s"`, xmlEscape(changeKey))
	}
	bodyXML := ""
	if strings.TrimSpace(comment) != "" {
		bodyXML = fmt.Sprintf(`<t:Body BodyType="Text">%s</t:Body>`, xmlEscape(strings.TrimSpace(comment)))
	}
	soapBody := fmt.Sprintf(
		`<m:CreateItem MessageDisposition="SendAndSaveCopy"><m:Items><t:%s><t:ReferenceItemId %s/>%s</t:%s></m:Items></m:CreateItem>`,
		tag, refAttr, bodyXML, tag,
	)
	data, err := c.doSOAP(ctx, endpoint, authType, username, password, soapBody)
	if err != nil {
		return err
	}
	cls, code, msgText, err := parseEWSSimpleResponse(data)
	if err != nil {
		return fmt.Errorf("解析 EWS 会议回应响应失败：%w", err)
	}
	if cls != "" && cls != "Success" {
		return fmt.Errorf("EWS 会议回应失败（%s）：%s", code, msgText)
	}
	return nil
}

// ResolveNames 调用 EWS ResolveNames 检索公司 Exchange AD 全局通讯录与个人联系人。
func (c *EWSClient) ResolveNames(ctx context.Context, endpoint string, authType EWSAuthType, username, password, query string) ([]ContactSuggestion, error) {
	return c.resolveNames(ctx, endpoint, authType, username, password, query, false)
}

func (c *EWSClient) resolveNames(ctx context.Context, endpoint string, authType EWSAuthType, username, password, query string, uniqueOnly bool) ([]ContactSuggestion, error) {
	q := strings.TrimSpace(query)
	if len([]rune(q)) < 2 {
		return []ContactSuggestion{}, nil
	}
	scope := "ActiveDirectoryContacts"
	if uniqueOnly {
		scope = "ActiveDirectory"
	}
	body := fmt.Sprintf(
		`<m:ResolveNames ReturnFullContactData="false" SearchScope="%s">`+
			`<m:UnresolvedEntry>%s</m:UnresolvedEntry></m:ResolveNames>`,
		scope, xmlEscape(q),
	)
	data, err := c.doSOAP(ctx, endpoint, authType, username, password, body)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Body struct {
			Response struct {
				Messages struct {
					Item struct {
						ResponseClass string `xml:"ResponseClass,attr"`
						ResponseCode  string `xml:"ResponseCode"`
						MessageText   string `xml:"MessageText"`
						ResolutionSet struct {
							Resolution []struct {
								Mailbox struct {
									Name         string `xml:"Name"`
									EmailAddress string `xml:"EmailAddress"`
									RoutingType  string `xml:"RoutingType"`
								} `xml:"Mailbox"`
							} `xml:"Resolution"`
						} `xml:"ResolutionSet"`
					} `xml:"ResolveNamesResponseMessage"`
				} `xml:"ResponseMessages"`
			} `xml:"ResolveNamesResponse"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(data, &parsed); err != nil {
		return nil, err
	}
	msg := parsed.Body.Response.Messages.Item
	// 注意：EWS ResolveNames 命中多条候选时会返回 Warning + ErrorNameResolutionMultipleResults，属于正常候选集
	if msg.ResponseClass == "Error" && msg.ResponseCode != "ErrorNameResolutionNoResults" {
		return nil, newEWSResponseError("ResolveNames", "通讯录检索", msg.ResponseClass, msg.ResponseCode, msg.MessageText)
	}
	// 多候选即使过滤后只剩一个 SMTP 地址也不能自动选中。
	if uniqueOnly && (msg.ResponseClass != "Success" || len(msg.ResolutionSet.Resolution) != 1) {
		return nil, nil
	}
	res := make([]ContactSuggestion, 0, len(msg.ResolutionSet.Resolution))
	for _, r := range msg.ResolutionSet.Resolution {
		if hasDisallowedAddressRune(r.Mailbox.EmailAddress) {
			continue
		}
		routingType := strings.TrimSpace(r.Mailbox.RoutingType)
		email := strings.TrimSpace(r.Mailbox.EmailAddress)
		if strings.HasPrefix(strings.ToLower(email), "smtp:") {
			email = strings.TrimSpace(email[5:])
		}
		if uniqueOnly && (isExchangeDN(email) || (routingType != "" && !strings.EqualFold(routingType, "SMTP"))) {
			continue
		}
		if !isValidSMTPEnvelopeAddress(email) || isExchangeDN(email) {
			continue
		}
		name := strings.TrimSpace(r.Mailbox.Name)
		if name == "" {
			name = email
		}
		res = append(res, ContactSuggestion{
			Name:   name,
			Email:  email,
			Source: "directory",
		})
	}
	return res, nil
}

// GetUserPhoto 调用 Exchange 2013+ EWS GetUserPhoto 拉取同事高清头像（无头像时返回 "", false, nil）。
func (c *EWSClient) GetUserPhoto(ctx context.Context, endpoint string, authType EWSAuthType, username, password, email string) (string, bool, error) {
	target := strings.TrimSpace(email)
	if target == "" || !strings.Contains(target, "@") {
		return "", false, nil
	}
	body := fmt.Sprintf(
		`<m:GetUserPhoto><m:Email>%s</m:Email><m:SizeRequested>HR96x96</m:SizeRequested></m:GetUserPhoto>`,
		xmlEscape(target),
	)
	data, err := c.doSOAP(ctx, endpoint, authType, username, password, body)
	if err != nil {
		return "", false, err
	}
	var parsed struct {
		Body struct {
			Response struct {
				ResponseClass string `xml:"ResponseClass,attr"`
				ResponseCode  string `xml:"ResponseCode"`
				HasChanged    bool   `xml:"HasChanged"`
				PictureData   string `xml:"PictureData"`
			} `xml:"GetUserPhotoResponse"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(data, &parsed); err != nil {
		return "", false, nil
	}
	resp := parsed.Body.Response
	if resp.ResponseClass == "Error" || strings.TrimSpace(resp.PictureData) == "" {
		return "", false, nil
	}
	raw, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(resp.PictureData))
	if decErr != nil {
		return "", false, nil
	}
	dataURL := encodeAvatarDataURL(raw)
	if dataURL == "" {
		return "", false, nil
	}
	return dataURL, true, nil
}

// LookupContactProfile 通过 EWS ResolveNames(ReturnFullContactData) + GetUserPhoto 获取同事名片与高清头像。
func (c *EWSClient) LookupContactProfile(ctx context.Context, endpoint string, authType EWSAuthType, username, password, email string) (ContactProfile, bool, error) {
	target := strings.ToLower(strings.TrimSpace(email))
	if target == "" || !strings.Contains(target, "@") {
		return ContactProfile{}, false, nil
	}
	body := fmt.Sprintf(
		`<m:ResolveNames ReturnFullContactData="true" SearchScope="ActiveDirectoryContacts">`+
			`<m:UnresolvedEntry>%s</m:UnresolvedEntry></m:ResolveNames>`,
		xmlEscape(target),
	)
	data, err := c.doSOAP(ctx, endpoint, authType, username, password, body)
	if err != nil {
		return ContactProfile{}, false, err
	}
	var parsed struct {
		Body struct {
			Response struct {
				Messages struct {
					Item struct {
						ResponseClass string `xml:"ResponseClass,attr"`
						ResponseCode  string `xml:"ResponseCode"`
						ResolutionSet struct {
							Resolution []struct {
								Mailbox struct {
									Name         string `xml:"Name"`
									EmailAddress string `xml:"EmailAddress"`
								} `xml:"Mailbox"`
								Contact struct {
									DisplayName    string `xml:"DisplayName"`
									CompanyName    string `xml:"CompanyName"`
									Department     string `xml:"Department"`
									JobTitle       string `xml:"JobTitle"`
									OfficeLocation string `xml:"OfficeLocation"`
									PhoneNumbers   struct {
										Entry []struct {
											Key   string `xml:"Key,attr"`
											Value string `xml:",chardata"`
										} `xml:"Entry"`
									} `xml:"PhoneNumbers"`
								} `xml:"Contact"`
							} `xml:"Resolution"`
						} `xml:"ResolutionSet"`
					} `xml:"ResolveNamesResponseMessage"`
				} `xml:"ResponseMessages"`
			} `xml:"ResolveNamesResponse"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(data, &parsed); err != nil {
		return ContactProfile{}, false, nil
	}

	prof := ContactProfile{
		Email:     target,
		UpdatedAt: time.Now().UnixMilli(),
	}
	found := false
	resolutions := parsed.Body.Response.Messages.Item.ResolutionSet.Resolution
	for _, r := range resolutions {
		cand := strings.ToLower(strings.TrimSpace(r.Mailbox.EmailAddress))
		if cand != target && len(resolutions) > 1 {
			continue
		}
		found = true
		prof.DisplayName = strings.TrimSpace(r.Contact.DisplayName)
		if prof.DisplayName == "" {
			prof.DisplayName = strings.TrimSpace(r.Mailbox.Name)
		}
		prof.Title = strings.TrimSpace(r.Contact.JobTitle)
		prof.Department = strings.TrimSpace(r.Contact.Department)
		prof.Company = strings.TrimSpace(r.Contact.CompanyName)
		prof.Office = strings.TrimSpace(r.Contact.OfficeLocation)
		for _, ph := range r.Contact.PhoneNumbers.Entry {
			val := strings.TrimSpace(ph.Value)
			if val == "" {
				continue
			}
			switch ph.Key {
			case "MobilePhone":
				if prof.MobilePhone == "" {
					prof.MobilePhone = val
				}
			case "BusinessPhone", "BusinessPhone2", "CompanyMainPhone":
				if prof.Phone == "" {
					prof.Phone = val
				}
			}
		}
		break
	}

	// 尝试拉取真实头像（即使 AD 未命中完整名片也尝试一次，失败不阻断名片返回）
	if dataURL, ok, pErr := c.GetUserPhoto(ctx, endpoint, authType, username, password, target); pErr == nil && ok {
		prof.AvatarDataURL = dataURL
		prof.HasPhoto = true
		found = true
	}
	return prof, found, nil
}

func parseDisplayToAddresses(raw string) []EmailAddress {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []EmailAddress{}
	}
	parts := strings.Split(raw, ";")
	res := make([]EmailAddress, 0, len(parts))
	for _, p := range parts {
		name := strings.TrimSpace(p)
		if name == "" {
			continue
		}
		res = append(res, EmailAddress{Name: name, Email: ""})
	}
	return res
}

func (c *EWSClient) getFolderChangeKey(ctx context.Context, endpoint string, authType EWSAuthType, username, password, folderRemoteID string) (string, error) {
	body := fmt.Sprintf(
		`<m:GetFolder><m:FolderShape><t:BaseShape>IdOnly</t:BaseShape></m:FolderShape><m:FolderIds><t:FolderId Id="%s"/></m:FolderIds></m:GetFolder>`,
		xmlEscape(folderRemoteID),
	)
	data, err := c.doSOAP(ctx, endpoint, authType, username, password, body)
	if err != nil {
		return "", err
	}
	var parsed struct {
		Body struct {
			Response struct {
				Messages struct {
					Item struct {
						ResponseClass string `xml:"ResponseClass,attr"`
						MessageText   string `xml:"MessageText"`
						Folders       struct {
							Folder []struct {
								FolderID struct {
									ID        string `xml:"Id,attr"`
									ChangeKey string `xml:"ChangeKey,attr"`
								} `xml:"FolderId"`
							} `xml:"Folder"`
						} `xml:"Folders"`
					} `xml:"GetFolderResponseMessage"`
				} `xml:"ResponseMessages"`
			} `xml:"GetFolderResponse"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(data, &parsed); err != nil {
		return "", err
	}
	msg := parsed.Body.Response.Messages.Item
	if msg.ResponseClass != "" && msg.ResponseClass != "Success" {
		return "", fmt.Errorf("获取文件夹版本失败：%s", msg.MessageText)
	}
	if len(msg.Folders.Folder) > 0 {
		return msg.Folders.Folder[0].FolderID.ChangeKey, nil
	}
	return "", nil
}

// CreateFolder 在根目录或指定父目录下创建新的邮件文件夹。
func (c *EWSClient) CreateFolder(ctx context.Context, endpoint string, authType EWSAuthType, username, password, accountID, parentRemoteID, displayName string) (Folder, error) {
	displayName = strings.TrimSpace(displayName)
	if displayName == "" {
		return Folder{}, errors.New("文件夹名称不能为空")
	}
	parentRemoteID = strings.TrimSpace(parentRemoteID)
	if syntheticEWSFolderRemoteID(parentRemoteID) {
		return Folder{}, errors.New("拒绝把占位文件夹当作 EWS FolderId 发送")
	}
	parentXML := `<t:DistinguishedFolderId Id="msgfolderroot"/>`
	if parentRemoteID != "" {
		parentXML = fmt.Sprintf(`<t:FolderId Id="%s"/>`, xmlEscape(parentRemoteID))
	}
	body := fmt.Sprintf(
		`<m:CreateFolder><m:ParentFolderId>%s</m:ParentFolderId>`+
			`<m:Folders><t:Folder><t:FolderClass>IPF.Note</t:FolderClass><t:DisplayName>%s</t:DisplayName></t:Folder></m:Folders>`+
			`</m:CreateFolder>`,
		parentXML, xmlEscape(displayName),
	)
	data, err := c.doSOAP(ctx, endpoint, authType, username, password, body)
	if err != nil {
		return Folder{}, err
	}
	var parsed struct {
		Body struct {
			Response struct {
				Messages struct {
					Item struct {
						ResponseClass string `xml:"ResponseClass,attr"`
						ResponseCode  string `xml:"ResponseCode"`
						MessageText   string `xml:"MessageText"`
						Folders       struct {
							Folder []struct {
								FolderID struct {
									ID string `xml:"Id,attr"`
								} `xml:"FolderId"`
							} `xml:"Folder"`
						} `xml:"Folders"`
					} `xml:"CreateFolderResponseMessage"`
				} `xml:"ResponseMessages"`
			} `xml:"CreateFolderResponse"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(data, &parsed); err != nil {
		return Folder{}, fmt.Errorf("解析 EWS 创建文件夹响应失败：%w", err)
	}
	msg := parsed.Body.Response.Messages.Item
	if msg.ResponseClass != "" && msg.ResponseClass != "Success" {
		return Folder{}, fmt.Errorf("EWS 创建文件夹失败（%s）：%s", msg.ResponseCode, msg.MessageText)
	}
	if len(msg.Folders.Folder) == 0 || msg.Folders.Folder[0].FolderID.ID == "" {
		return Folder{}, errors.New("EWS 未返回新建文件夹 ID")
	}
	remoteID := msg.Folders.Folder[0].FolderID.ID
	return Folder{
		ID:             folderLocalID(accountID, remoteID),
		AccountID:      accountID,
		RemoteID:       remoteID,
		ParentRemoteID: strings.TrimSpace(parentRemoteID),
		DisplayName:    displayName,
		FolderType:     "custom",
	}, nil
}

// RenameFolder 重命名自定义文件夹。
func (c *EWSClient) RenameFolder(ctx context.Context, endpoint string, authType EWSAuthType, username, password, folderRemoteID, newName string) error {
	newName = strings.TrimSpace(newName)
	if newName == "" {
		return errors.New("新文件夹名称不能为空")
	}
	changeKey, err := c.getFolderChangeKey(ctx, endpoint, authType, username, password, folderRemoteID)
	if err != nil {
		return err
	}
	attr := fmt.Sprintf(`Id="%s"`, xmlEscape(folderRemoteID))
	if changeKey != "" {
		attr += fmt.Sprintf(` ChangeKey="%s"`, xmlEscape(changeKey))
	}
	body := fmt.Sprintf(
		`<m:UpdateFolder><m:FolderChanges><t:FolderChange><t:FolderId %s/>`+
			`<t:Updates><t:SetFolderField><t:FieldURI FieldURI="folder:DisplayName"/>`+
			`<t:Folder><t:DisplayName>%s</t:DisplayName></t:Folder></t:SetFolderField></t:Updates>`+
			`</t:FolderChange></m:FolderChanges></m:UpdateFolder>`,
		attr, xmlEscape(newName),
	)
	data, err := c.doSOAP(ctx, endpoint, authType, username, password, body)
	if err != nil {
		return err
	}
	cls, code, msgText, err := parseEWSSimpleResponse(data)
	if err != nil {
		return fmt.Errorf("解析 EWS 重命名文件夹响应失败：%w", err)
	}
	if cls != "" && cls != "Success" {
		return fmt.Errorf("EWS 重命名文件夹失败（%s）：%s", code, msgText)
	}
	return nil
}

// DeleteFolder 安全软删除自定义文件夹（移入服务器已删除邮件）。
func (c *EWSClient) DeleteFolder(ctx context.Context, endpoint string, authType EWSAuthType, username, password, folderRemoteID string) error {
	body := fmt.Sprintf(
		`<m:DeleteFolder DeleteType="MoveToDeletedItems"><m:FolderIds><t:FolderId Id="%s"/></m:FolderIds></m:DeleteFolder>`,
		xmlEscape(folderRemoteID),
	)
	data, err := c.doSOAP(ctx, endpoint, authType, username, password, body)
	if err != nil {
		return err
	}
	cls, code, msgText, err := parseEWSSimpleResponse(data)
	if err != nil {
		return fmt.Errorf("解析 EWS 删除文件夹响应失败：%w", err)
	}
	if cls != "" && cls != "Success" {
		return fmt.Errorf("EWS 删除文件夹失败（%s）：%s", code, msgText)
	}
	return nil
}

// MoveMessages 批量将邮件移动到同账号下的目标文件夹，并返回原 remoteID -> 新 remoteID 映射。
func (c *EWSClient) MoveMessages(ctx context.Context, endpoint string, authType EWSAuthType, username, password string, remoteIDs []string, targetFolderRemoteID string) (map[string]string, error) {
	if len(remoteIDs) == 0 {
		return map[string]string{}, nil
	}
	if syntheticEWSFolderRemoteID(targetFolderRemoteID) {
		return nil, errors.New("拒绝把占位文件夹当作 EWS FolderId 发送")
	}
	var idsXML strings.Builder
	for _, rid := range remoteIDs {
		idsXML.WriteString(fmt.Sprintf(`<t:ItemId Id="%s"/>`, xmlEscape(rid)))
	}
	body := fmt.Sprintf(
		`<m:MoveItem><m:ToFolderId><t:FolderId Id="%s"/></m:ToFolderId><m:ItemIds>%s</m:ItemIds></m:MoveItem>`,
		xmlEscape(targetFolderRemoteID), idsXML.String(),
	)
	data, err := c.doSOAP(ctx, endpoint, authType, username, password, body)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Body struct {
			Response struct {
				Messages struct {
					Items []struct {
						ResponseClass string `xml:"ResponseClass,attr"`
						ResponseCode  string `xml:"ResponseCode"`
						MessageText   string `xml:"MessageText"`
						Items         struct {
							Message []struct {
								ItemID struct {
									ID string `xml:"Id,attr"`
								} `xml:"ItemId"`
							} `xml:"Message"`
						} `xml:"Items"`
					} `xml:"MoveItemResponseMessage"`
				} `xml:"ResponseMessages"`
			} `xml:"MoveItemResponse"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("解析 EWS 移动邮件响应失败：%w", err)
	}

	if n := len(parsed.Body.Response.Messages.Items); n != len(remoteIDs) {
		return nil, fmt.Errorf("EWS 移动邮件响应缺项或不完整：请求 %d 封，仅返回 %d 条结果", len(remoteIDs), n)
	}
	mapping := make(map[string]string, len(remoteIDs))
	var firstErr error
	for i, respMsg := range parsed.Body.Response.Messages.Items {
		if respMsg.ResponseClass != "" && respMsg.ResponseClass != "Success" {
			if firstErr == nil {
				firstErr = fmt.Errorf("EWS 移动邮件失败（%s）：%s", respMsg.ResponseCode, respMsg.MessageText)
			}
			continue
		}
		if len(respMsg.Items.Message) == 1 && strings.TrimSpace(respMsg.Items.Message[0].ItemID.ID) != "" {
			mapping[remoteIDs[i]] = respMsg.Items.Message[0].ItemID.ID
		}
	}

	return mapping, firstErr
}

// SaveDraft 在自建 Exchange 服务器「草稿」文件夹创建或更新草稿，返回远端 ItemId（绝不发送）。
func (c *EWSClient) SaveDraft(ctx context.Context, endpoint string, authType EWSAuthType, username, password, existingRemoteID string, to, cc, bcc []string, subject, bodyText, bodyHTML string) (string, error) {
	bodyType := "Text"
	bodyContent := bodyText
	if strings.TrimSpace(bodyHTML) != "" {
		bodyType = "HTML"
		bodyContent = bodyHTML
	}
	toXML := buildEWSMailboxListXML(to)
	ccXML := buildEWSMailboxListXML(cc)
	bccXML := buildEWSMailboxListXML(bcc)

	if rid := strings.TrimSpace(existingRemoteID); rid != "" {
		if ck, ckErr := c.getItemChangeKey(ctx, endpoint, authType, username, password, rid); ckErr == nil {
			itemAttr := fmt.Sprintf(`Id="%s"`, xmlEscape(rid))
			if ck != "" {
				itemAttr += fmt.Sprintf(` ChangeKey="%s"`, xmlEscape(ck))
			}
			var updates strings.Builder
			updates.WriteString(`<t:SetItemField><t:FieldURI FieldURI="item:Subject"/><t:Message><t:Subject>`)
			updates.WriteString(xmlEscape(subject))
			updates.WriteString(`</t:Subject></t:Message></t:SetItemField>`)
			updates.WriteString(`<t:SetItemField><t:FieldURI FieldURI="item:Body"/><t:Message><t:Body BodyType="`)
			updates.WriteString(bodyType)
			updates.WriteString(`">`)
			updates.WriteString(xmlEscape(bodyContent))
			updates.WriteString(`</t:Body></t:Message></t:SetItemField>`)
			if toXML != "" {
				updates.WriteString(`<t:SetItemField><t:FieldURI FieldURI="message:ToRecipients"/><t:Message><t:ToRecipients>`)
				updates.WriteString(toXML)
				updates.WriteString(`</t:ToRecipients></t:Message></t:SetItemField>`)
			}
			if ccXML != "" {
				updates.WriteString(`<t:SetItemField><t:FieldURI FieldURI="message:CcRecipients"/><t:Message><t:CcRecipients>`)
				updates.WriteString(ccXML)
				updates.WriteString(`</t:CcRecipients></t:Message></t:SetItemField>`)
			}
			if bccXML != "" {
				updates.WriteString(`<t:SetItemField><t:FieldURI FieldURI="message:BccRecipients"/><t:Message><t:BccRecipients>`)
				updates.WriteString(bccXML)
				updates.WriteString(`</t:BccRecipients></t:Message></t:SetItemField>`)
			}
			updateBody := fmt.Sprintf(
				`<m:UpdateItem MessageDisposition="SaveOnly" ConflictResolution="AlwaysOverwrite"><m:ItemChanges><t:ItemChange><t:ItemId %s/><t:Updates>%s</t:Updates></t:ItemChange></m:ItemChanges></m:UpdateItem>`,
				itemAttr, updates.String(),
			)
			if data, err := c.doSOAP(ctx, endpoint, authType, username, password, updateBody); err == nil {
				cls, _, _, pErr := parseEWSSimpleResponse(data)
				if pErr == nil && (cls == "" || cls == "Success") {
					return rid, nil
				}
			}
		}
		// 若远端草稿已不存在或更新失败，自动回退为新建草稿
	}

	var sb strings.Builder
	sb.WriteString(`<m:CreateItem MessageDisposition="SaveOnly"><m:SavedItemFolderId><t:DistinguishedFolderId Id="drafts"/></m:SavedItemFolderId><m:Items><t:Message>`)
	sb.WriteString(`<t:Subject>`)
	sb.WriteString(xmlEscape(subject))
	sb.WriteString(`</t:Subject>`)
	sb.WriteString(`<t:Body BodyType="`)
	sb.WriteString(bodyType)
	sb.WriteString(`">`)
	sb.WriteString(xmlEscape(bodyContent))
	sb.WriteString(`</t:Body>`)
	if toXML != "" {
		sb.WriteString(`<t:ToRecipients>`)
		sb.WriteString(toXML)
		sb.WriteString(`</t:ToRecipients>`)
	}
	if ccXML != "" {
		sb.WriteString(`<t:CcRecipients>`)
		sb.WriteString(ccXML)
		sb.WriteString(`</t:CcRecipients>`)
	}
	if bccXML != "" {
		sb.WriteString(`<t:BccRecipients>`)
		sb.WriteString(bccXML)
		sb.WriteString(`</t:BccRecipients>`)
	}
	sb.WriteString(`</t:Message></m:Items></m:CreateItem>`)

	data, err := c.doSOAP(ctx, endpoint, authType, username, password, sb.String())
	if err != nil {
		return "", err
	}
	draftID, _, cls, code, msgText, err := parseEWSCreateItemID(data)
	if err != nil {
		return "", fmt.Errorf("解析 EWS 保存草稿响应失败：%w", err)
	}
	if cls != "" && cls != "Success" {
		return "", fmt.Errorf("EWS 保存草稿失败（%s）：%s", code, msgText)
	}
	if draftID == "" {
		return "", errors.New("EWS 未返回草稿 ID")
	}
	return draftID, nil
}

// DeleteDraft 安全软删除服务端草稿（移入已删除邮件，绝不硬删除）。
func (c *EWSClient) DeleteDraft(ctx context.Context, endpoint string, authType EWSAuthType, username, password, remoteID string) error {
	if strings.TrimSpace(remoteID) == "" {
		return nil
	}
	return c.MoveToDeletedItems(ctx, endpoint, authType, username, password, remoteID)
}
