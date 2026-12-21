package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	easDeviceType      = "iPad"
	easUserAgent       = "Apple-iPad14C3/2204.260"
	easDefaultProtocol = "14.1"
)

// EASClient 封装纯 Go Exchange ActiveSync (EAS) 客户端，模拟 iPadOS 原生 Mail 客户端。
// 第一阶段专注免 VPN 只读连通（OPTIONS / Provision / FolderSync / Sync / ItemOperations / Search）。
type EASClient struct {
	httpClient *http.Client
}

func newEASClient(httpClient *http.Client) *EASClient {
	if httpClient == nil {
		httpClient = defaultExchangeHTTPClient()
	}
	return &EASClient{httpClient: httpClient}
}

// EASProvisionResult 记录首次设备注册与策略握手结果。
type EASProvisionResult struct {
	ProtocolVersion string
	DeviceID        string
	PolicyKey       string
	Quarantined     bool
	Message         string
}

// generateEASDeviceID 生成符合 Apple 风格的 26 位字母数字固定设备 ID（持久化在钥匙串避免重复触发设备激活邮件）。
func generateEASDeviceID() string {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	raw := make([]byte, 22)
	_, _ = rand.Read(raw)
	var sb strings.Builder
	sb.WriteString("APPL")
	for _, b := range raw {
		sb.WriteByte(alphabet[int(b)%len(alphabet)])
	}
	return sb.String()
}

// normalizeEASEndpoint 将用户输入的域名或完整 URL 规范化为 HTTPS `/Microsoft-Server-ActiveSync`。
func normalizeEASEndpoint(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("ActiveSync 服务器地址不能为空（例如 mail.example.com）")
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	parsed, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("无效的 ActiveSync 地址：%w", err)
	}
	if parsed.Scheme != "https" {
		return "", errors.New("安全要求：ActiveSync 仅允许使用 HTTPS 加密连接")
	}
	if parsed.Host == "" {
		return "", errors.New("ActiveSync 服务器主机名不能为空")
	}
	p := strings.TrimRight(parsed.Path, "/")
	if p == "" || !strings.Contains(strings.ToLower(p), "microsoft-server-activesync") {
		parsed.Path = "/Microsoft-Server-ActiveSync"
	} else {
		parsed.Path = p
	}
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String(), nil
}

func pickBestEASVersion(headerVal string) string {
	if strings.TrimSpace(headerVal) == "" {
		return easDefaultProtocol
	}
	parts := strings.Split(headerVal, ",")
	supported := make(map[string]bool, len(parts))
	for _, p := range parts {
		v := strings.TrimSpace(p)
		if v != "" {
			supported[v] = true
		}
	}
	// 优先选择兼容性最稳定的 EAS 14.1，其次依次兼容 14.0 / 16.0 / 16.1 / 12.1
	for _, preferred := range []string{"14.1", "14.0", "16.0", "16.1", "12.1"} {
		if supported[preferred] {
			return preferred
		}
	}
	return easDefaultProtocol
}

func (c *EASClient) buildCommandURL(endpoint, cmd, username, deviceID string) string {
	q := url.Values{
		"Cmd":        {cmd},
		"User":       {username},
		"DeviceId":   {deviceID},
		"DeviceType": {easDeviceType},
	}
	return endpoint + "?" + q.Encode()
}

func (c *EASClient) setCommonHeaders(req *http.Request, username, password, protocolVersion, policyKey string) {
	req.SetBasicAuth(username, password)
	req.Header.Set("User-Agent", easUserAgent)
	// 显式请求 gzip：
	// 1) 让公司 OpenResty/IIS 反代直接透传上游完整的 gzip 压缩流（避免传 identity 触发反代 gunzip 时错留压缩前 Content-Length 导致 WBXML 截断 EOF）；
	// 2) 因为请求显式带了 Accept-Encoding，Go net/http 会禁用自动隐式 gzip 解压，由 doWBXML 自己按魔数(0x1f 0x8b)安全解压，
	//    彻底避免 SendMail 空体 200 + Content-Encoding: gzip 触发 gzip: invalid header。
	req.Header.Set("Accept-Encoding", "gzip")
	if protocolVersion == "" {
		protocolVersion = easDefaultProtocol
	}
	req.Header.Set("MS-ASProtocolVersion", protocolVersion)
	if strings.TrimSpace(policyKey) != "" {
		req.Header.Set("X-MS-PolicyKey", strings.TrimSpace(policyKey))
	}
}

// Options 探测服务器支持的 EAS 协议版本并验证凭据有效性。
func (c *EASClient) Options(ctx context.Context, endpoint, username, password string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodOptions, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(username, password)
	req.Header.Set("User-Agent", easUserAgent)
	req.Header.Set("Accept-Encoding", "gzip")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("连接 ActiveSync 服务器失败：%w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return "", errors.New("ActiveSync 认证失败（401）：请检查用户名（可尝试邮箱或 DOMAIN\\用户名）与密码")
	case http.StatusForbidden:
		return "", errors.New("ActiveSync 访问被拒绝（403）：请确认账号已开通移动端 ActiveSync 权限或设备未被禁止")
	case http.StatusNotFound:
		return "", errors.New("未找到 ActiveSync 端点（404）：请确认服务器地址正确")
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("ActiveSync 探测返回异常状态 %d", resp.StatusCode)
	}
	return pickBestEASVersion(resp.Header.Get("MS-ASProtocolVersions")), nil
}

func isEOFLikeError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.HasSuffix(msg, ": eof") || strings.Contains(msg, "unexpected eof") || msg == "eof"
}

// doWBXML 发送单次 EAS WBXML 命令并返回 HTTP 状态码与解码后的 WBXML 树。
// 对 OpenResty/Exchange 设备隔离网关主动断连（EOF）做 1 次自动短连接重试，若仍断开则返回友好中文引导。
func (c *EASClient) doWBXML(ctx context.Context, endpoint, cmd, username, password, deviceID, protocolVersion, policyKey string, reqTree *wbNode) (int, *wbNode, error) {
	var encoded []byte
	if reqTree != nil {
		var err error
		encoded, err = wbxmlEncode(reqTree)
		if err != nil {
			return 0, nil, fmt.Errorf("编码 EAS %s 请求失败：%w", cmd, err)
		}
	}

	var (
		resp *http.Response
		raw  []byte
		err  error
	)
	for attempt := 0; attempt < 2; attempt++ {
		var bodyReader io.Reader
		if len(encoded) > 0 {
			bodyReader = bytes.NewReader(encoded)
		}
		var req *http.Request
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, c.buildCommandURL(endpoint, cmd, username, deviceID), bodyReader)
		if err != nil {
			return 0, nil, err
		}
		c.setCommonHeaders(req, username, password, protocolVersion, policyKey)
		req.Header.Set("Content-Type", "application/vnd.ms-sync.wbxml")
		req.Header.Set("Accept", "application/vnd.ms-sync.wbxml")
		// 避免反代短 Keep-Alive 导致的复用连接 EOF；重试时强制使用全新连接
		if attempt > 0 {
			req.Close = true
		}

		resp, err = c.httpClient.Do(req)
		if err != nil {
			if attempt == 0 && cmd != "MoveItems" && isEOFLikeError(err) {
				continue
			}
			if isEOFLikeError(err) {
				writeEASDiagLog(cmd, 0, "", "", nil, err)
				if cmd == "Provision" || policyKey == "" || policyKey == "0" {
					return 0, nil, errors.New("服务器已收到设备请求并暂时中断连接：如果是首次配置，请先前往邮箱查看并确认「移动设备激活邮件」，确认后再点同步即可")
				}
				return 0, nil, fmt.Errorf("EAS %s 连接被服务器主动中断（%w）", cmd, err)
			}
			return 0, nil, fmt.Errorf("请求 EAS %s 失败：%w", cmd, err)
		}

		raw, err = io.ReadAll(io.LimitReader(resp.Body, 40<<20))
		resp.Body.Close()
		if err != nil {
			if attempt == 0 && cmd != "MoveItems" && isEOFLikeError(err) {
				continue
			}
			if isEOFLikeError(err) {
				writeEASDiagLog(cmd, resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("Content-Encoding"), raw, err)
				if cmd == "Provision" || policyKey == "" || policyKey == "0" {
					return resp.StatusCode, nil, errors.New("服务器暂时中断了同步响应：如果是首次配置，请先前往邮箱确认「移动设备激活邮件」，确认后再点同步即可")
				}
				return resp.StatusCode, nil, fmt.Errorf("EAS %s 读取响应中断（HTTP %d）：%w", cmd, resp.StatusCode, err)
			}
			return resp.StatusCode, nil, err
		}
		break
	}

	if resp.StatusCode == http.StatusUnauthorized {
		return resp.StatusCode, nil, errors.New("ActiveSync 认证已失效（401），请在设置中更新密码")
	}
	if resp.StatusCode == http.StatusForbidden {
		return resp.StatusCode, nil, errors.New("ActiveSync 访问被拒绝（403）：设备可能正处于待确认或被禁止状态，请查看收件箱确认设备激活邮件")
	}
	if resp.StatusCode == 449 {
		return resp.StatusCode, nil, nil
	}
	if resp.StatusCode >= 400 {
		return resp.StatusCode, nil, fmt.Errorf("EAS %s 返回 HTTP %d", cmd, resp.StatusCode)
	}
	if len(raw) == 0 {
		return resp.StatusCode, nil, nil
	}
	// 手动安全解压 gzip：仅当字节流具备真实 gzip 魔数(0x1f 0x8b)时解压；
	// 空响应或未压缩明文 WBXML 直接跳过，彻底兼容错标 Content-Encoding: gzip 的反代与 SendMail 空体 200。
	if len(raw) >= 2 && raw[0] == 0x1f && raw[1] == 0x8b {
		gr, gErr := gzip.NewReader(bytes.NewReader(raw))
		if gErr != nil {
			return resp.StatusCode, nil, fmt.Errorf("解压 EAS %s gzip 响应失败：%w", cmd, gErr)
		}
		decoded, rErr := io.ReadAll(io.LimitReader(gr, 40<<20))
		_ = gr.Close()
		if rErr != nil {
			return resp.StatusCode, nil, fmt.Errorf("读取 EAS %s gzip 响应失败：%w", cmd, rErr)
		}
		raw = decoded
	}
	if len(raw) == 0 {
		return resp.StatusCode, nil, nil
	}
	// SendMail / SmartReply / SmartForward 成功时标准返回空体 200；若网关补了空白字符（如 \r\n），同样直接视为成功。
	if (cmd == "SendMail" || cmd == "SmartReply" || cmd == "SmartForward") && len(bytes.TrimSpace(raw)) == 0 {
		return resp.StatusCode, nil, nil
	}
	tree, err := wbxmlDecode(raw)
	if err != nil {
		ct := strings.TrimSpace(resp.Header.Get("Content-Type"))
		ce := strings.TrimSpace(resp.Header.Get("Content-Encoding"))
		preview := formatRawPreview(raw, 80)
		writeEASDiagLog(cmd, resp.StatusCode, ct, ce, raw, err)
		if isEOFLikeError(err) && (cmd == "Provision" || policyKey == "" || policyKey == "0") {
			return resp.StatusCode, nil, errors.New("服务器返回了不完整的同步响应（可能设备正在等待激活确认），请确认邮箱中的激活邮件后重试同步")
		}
		return resp.StatusCode, nil, fmt.Errorf("EAS %s 响应异常（HTTP %d, type=%s, enc=%s, len=%d, body=%s）：%w", cmd, resp.StatusCode, ct, ce, len(raw), preview, err)
	}
	return resp.StatusCode, tree, nil
}

func formatRawPreview(raw []byte, maxLen int) string {
	n := len(raw)
	if n > maxLen {
		n = maxLen
	}
	slice := raw[:n]
	printable := true
	for _, b := range slice {
		if b < 0x20 && b != '\t' && b != '\r' && b != '\n' || b > 0x7E {
			printable = false
			break
		}
	}
	if printable {
		s := strings.Join(strings.Fields(string(slice)), " ")
		return fmt.Sprintf("%q", s)
	}
	return "0x" + hex.EncodeToString(slice)
}

func writeEASDiagLog(cmd string, status int, ct, ce string, raw []byte, decodeErr error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return
	}
	logPath := filepath.Join(home, "Library", "Application Support", "Aura Mail", "eas_diag.log")
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	sampleLen := len(raw)
	if sampleLen > 512 {
		sampleLen = 512
	}
	_, _ = fmt.Fprintf(f, "[%s] cmd=%s status=%d content-type=%q content-encoding=%q len=%d err=%v hex=%s text=%q\n",
		time.Now().Format(time.RFC3339), cmd, status, ct, ce, len(raw), decodeErr,
		hex.EncodeToString(raw[:sampleLen]), string(raw[:sampleLen]))
}

// Provision 执行标准两步 EAS 策略握手并上报模拟 iPadOS 设备信息，获取永久 PolicyKey。
func (c *EASClient) Provision(ctx context.Context, endpoint, username, password, deviceID, protocolVersion string) (EASProvisionResult, error) {
	if deviceID == "" {
		deviceID = generateEASDeviceID()
	}
	if protocolVersion == "" {
		protocolVersion = easDefaultProtocol
	}
	res := EASProvisionResult{
		ProtocolVersion: protocolVersion,
		DeviceID:        deviceID,
		PolicyKey:       "0",
	}

	// Step 1：上报模拟 iPadOS DeviceInformation 并向服务器申请安全策略
	step1 := wbElem(cpProvision, "Provision",
		wbElem(cpSettings, "DeviceInformation",
			wbElem(cpSettings, "Set",
				wbText(cpSettings, "Model", "iPad14,3"),
				wbText(cpSettings, "FriendlyName", "iPad Pro"),
				wbText(cpSettings, "OS", "iPadOS 18.4"),
				wbText(cpSettings, "OSLanguage", "zh-CN"),
				wbText(cpSettings, "UserAgent", easUserAgent),
			),
		),
		wbElem(cpProvision, "Policies",
			wbElem(cpProvision, "Policy",
				wbText(cpProvision, "PolicyType", "MS-EAS-Provisioning-WBXML"),
			),
		),
	)

	statusCode, tree, err := c.doWBXML(ctx, endpoint, "Provision", username, password, deviceID, protocolVersion, "0", step1)
	if err != nil {
		// 部分企业策略网关（如 OpenResty + ABQ 隔离）在发出激活确认邮件后会直接返回 403 或断开连接（EOF），此时应保留固定设备 ID 并温和引导用户去邮箱确认
		if strings.Contains(err.Error(), "403") || strings.Contains(err.Error(), "移动设备激活邮件") || strings.Contains(err.Error(), "激活确认") {
			res.Quarantined = true
			res.Message = "已提交 iPad 设备接入申请，请前往邮箱查看并确认「移动设备激活邮件」，确认放行后再点击「同步」即可开始收信"
			return res, nil
		}
		return res, err
	}
	if statusCode == 449 {
		res.Quarantined = true
		res.Message = "服务器要求完成设备策略确认（449），请前往邮箱查看确认邮件后再点击同步"
		return res, nil
	}
	if tree == nil {
		// 部分未强制开启策略的服务器返回空体 200，可直接进入同步
		res.Message = "ActiveSync 连接成功（服务器未启用强制策略）"
		return res, nil
	}

	topStatus := tree.childText("Status")
	if topStatus == "142" || topStatus == "143" || topStatus == "144" || topStatus == "145" {
		res.Quarantined = true
		res.Message = "设备等待管理员或激活邮件确认（EAS Status " + topStatus + "），确认放行后点击同步即可开始收信"
		return res, nil
	}
	if topStatus != "" && topStatus != "1" {
		return res, fmt.Errorf("EAS Provision 第一步返回异常状态 %s", topStatus)
	}

	var tempPolicyKey string
	var policyStatus string
	if policies := tree.child("Policies"); policies != nil {
		if pol := policies.child("Policy"); pol != nil {
			policyStatus = pol.childText("Status")
			tempPolicyKey = pol.childText("PolicyKey")
		}
	}
	// Policy Status 2 表示服务器未下发策略，不需要第二步确认
	if policyStatus == "2" || tempPolicyKey == "" {
		res.Message = "ActiveSync 策略握手完成"
		return res, nil
	}

	// Step 2：向服务器确认已接受策略，换取最终永久 PolicyKey
	step2 := wbElem(cpProvision, "Provision",
		wbElem(cpProvision, "Policies",
			wbElem(cpProvision, "Policy",
				wbText(cpProvision, "PolicyType", "MS-EAS-Provisioning-WBXML"),
				wbText(cpProvision, "PolicyKey", tempPolicyKey),
				wbText(cpProvision, "Status", "1"),
			),
		),
	)
	_, tree2, err := c.doWBXML(ctx, endpoint, "Provision", username, password, deviceID, protocolVersion, tempPolicyKey, step2)
	if err != nil {
		return res, err
	}
	if tree2 != nil {
		if st2 := tree2.childText("Status"); st2 == "142" || st2 == "143" || st2 == "144" {
			res.Quarantined = true
			res.PolicyKey = tempPolicyKey
			res.Message = "设备处于待确认隔离态，请到邮箱确认设备激活邮件后再点击同步"
			return res, nil
		}
		if policies := tree2.child("Policies"); policies != nil {
			if pol := policies.child("Policy"); pol != nil {
				if finalKey := pol.childText("PolicyKey"); finalKey != "" {
					res.PolicyKey = finalKey
					res.Message = "ActiveSync 设备（iPad）策略握手成功"
					return res, nil
				}
			}
		}
	}
	res.PolicyKey = tempPolicyKey
	res.Message = "ActiveSync 设备（iPad）握手完成"
	return res, nil
}

// DiscoverAndProvision 执行 OPTIONS + Provision 完整初始化流程。
func (c *EASClient) DiscoverAndProvision(ctx context.Context, endpoint, username, password, existingDeviceID string) (EASProvisionResult, error) {
	ver, err := c.Options(ctx, endpoint, username, password)
	if err != nil {
		return EASProvisionResult{}, err
	}
	devID := strings.TrimSpace(existingDeviceID)
	if devID == "" {
		devID = generateEASDeviceID()
	}
	return c.Provision(ctx, endpoint, username, password, devID, ver)
}

// doWBXMLWithReprovision 自动处理 HTTP 449 / EAS Status 142/143 策略失效并重试一次。
func (c *EASClient) doWBXMLWithReprovision(
	ctx context.Context,
	endpoint, cmd, username, password, deviceID, protocolVersion, policyKey string,
	reqTree *wbNode,
	onPolicyUpdated func(newPolicyKey string),
) (*wbNode, error) {
	statusCode, tree, err := c.doWBXML(ctx, endpoint, cmd, username, password, deviceID, protocolVersion, policyKey, reqTree)
	if err != nil {
		return nil, err
	}
	needReprovision := statusCode == 449
	if !needReprovision && tree != nil {
		st := tree.childText("Status")
		if st == "142" || st == "143" || st == "144" {
			needReprovision = true
		}
	}
	if !needReprovision {
		return tree, nil
	}

	prov, pErr := c.Provision(ctx, endpoint, username, password, deviceID, protocolVersion)
	if pErr != nil {
		return nil, pErr
	}
	if prov.PolicyKey != "" && prov.PolicyKey != policyKey && onPolicyUpdated != nil {
		onPolicyUpdated(prov.PolicyKey)
	}
	if prov.Quarantined {
		return nil, errors.New(prov.Message)
	}

	statusCode2, tree2, err2 := c.doWBXML(ctx, endpoint, cmd, username, password, deviceID, protocolVersion, prov.PolicyKey, reqTree)
	if err2 != nil {
		return nil, err2
	}
	if statusCode2 == 449 {
		return nil, errors.New("服务器仍要求确认设备激活邮件（HTTP 449），请先在邮箱确认放行后再点同步")
	}
	return tree2, nil
}

// easFolderTypeToLocal 将 EAS FolderHierarchy Type 编号映射为统一文件夹类型，非邮件目录返回 ("", false)。
func easFolderTypeToLocal(typeCode, displayName string) (string, bool) {
	switch strings.TrimSpace(typeCode) {
	case "2":
		return "inbox", true
	case "3":
		return "drafts", true
	case "4":
		return "deleted", true
	case "5":
		return "sent", true
	case "6":
		return "custom", true // Outbox
	case "12":
		return "custom", true // 用户自建目录不能冒充协议定义的系统夹
	case "1":
		// 通用文件夹需排除常见非邮件系统杂项
		lower := strings.ToLower(strings.TrimSpace(displayName))
		for _, skip := range []string{"calendar", "contacts", "tasks", "notes", "journal", "日历", "联系人", "任务", "便笺", "日记", "同步问题", "冲突", "本地故障", "服务器故障"} {
			if lower == skip || strings.Contains(lower, skip) {
				return "", false
			}
		}
		return "custom", true
	default:
		// 7=Tasks, 8=Calendar, 9=Contacts, 10=Notes, 11=Journal 等非邮件目录直接跳过
		return "", false
	}
}

// ListFolders L0：调用 EAS FolderSync 拉取全量多级邮件文件夹树。
func (c *EASClient) ListFolders(
	ctx context.Context,
	accountID, endpoint, username, password, deviceID, protocolVersion, policyKey string,
	onPolicyUpdated func(string),
) ([]Folder, error) {
	reqTree := wbElem(cpFolderHierarchy, "FolderSync",
		wbText(cpFolderHierarchy, "SyncKey", "0"),
	)
	tree, err := c.doWBXMLWithReprovision(ctx, endpoint, "FolderSync", username, password, deviceID, protocolVersion, policyKey, reqTree, onPolicyUpdated)
	if err != nil {
		return nil, err
	}
	if tree == nil {
		return nil, errors.New("EAS FolderSync 返回空响应")
	}
	if st := tree.childText("Status"); st != "" && st != "1" {
		return nil, fmt.Errorf("EAS FolderSync 失败（状态码 %s）", st)
	}

	changes := tree.child("Changes")
	if changes == nil {
		return []Folder{}, nil
	}

	folders := make([]Folder, 0, len(changes.Children))
	for _, add := range changes.children("Add") {
		remoteID := strings.TrimSpace(add.childText("ServerId"))
		name := strings.TrimSpace(add.childText("DisplayName"))
		parentID := strings.TrimSpace(add.childText("ParentId"))
		typeCode := strings.TrimSpace(add.childText("Type"))
		if remoteID == "" || name == "" {
			continue
		}
		ft, keep := easFolderTypeToLocal(typeCode, name)
		if !keep {
			continue
		}
		if parentID == "0" {
			parentID = ""
		}
		folders = append(folders, Folder{
			ID:             folderLocalID(accountID, remoteID),
			AccountID:      accountID,
			RemoteID:       remoteID,
			ParentRemoteID: parentID,
			DisplayName:    name,
			FolderType:     ft,
		})
	}
	return normalizeFolderHierarchyTypes(folders), nil
}

func easFilterTypeForWindowDays(windowDays int) string {
	switch {
	case windowDays <= 0:
		return "0" // 全部历史
	case windowDays <= 1:
		return "1" // 1 天
	case windowDays <= 3:
		return "2" // 3 天
	case windowDays <= 7:
		return "3" // 1 周
	case windowDays <= 14:
		return "4" // 2 周
	case windowDays <= 31:
		return "5" // 1 个月
	default:
		return "0"
	}
}

// splitEASAddressList 按引号外的分号、逗号和换行拆分地址。引号内的逗号属于显示名。
func splitEASAddressList(raw string) []string {
	parts := make([]string, 0, 4)
	var b strings.Builder
	inQuotes := false
	escaped := false
	flush := func() {
		part := strings.TrimSpace(b.String())
		b.Reset()
		if part != "" {
			parts = append(parts, part)
		}
	}
	for _, r := range raw {
		if escaped {
			b.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' && inQuotes {
			b.WriteRune(r)
			escaped = true
			continue
		}
		if r == '"' {
			inQuotes = !inQuotes
			b.WriteRune(r)
			continue
		}
		if !inQuotes && (r == ';' || r == '；' || r == ',' || r == '\n' || r == '\r') {
			flush()
			continue
		}
		b.WriteRune(r)
	}
	flush()
	return parts
}

func parseEASAddressList(raw string) []EmailAddress {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []EmailAddress{}
	}
	if parsed, err := mail.ParseAddressList(raw); err == nil && len(parsed) > 0 {
		out := make([]EmailAddress, 0, len(parsed))
		for _, a := range parsed {
			name := strings.TrimSpace(a.Name)
			addr := strings.TrimSpace(a.Address)
			if name == "" {
				name = addr
			}
			out = append(out, EmailAddress{Name: name, Email: addr})
		}
		return out
	}
	// 标准解析失败时按引号外的分号、逗号拆分，避免 "Doe, Jane" <jane@example.com> 被逗号拆碎。
	parts := splitEASAddressList(raw)
	out := make([]EmailAddress, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if a, err := mail.ParseAddress(p); err == nil {
			name := strings.TrimSpace(a.Name)
			if name == "" {
				name = a.Address
			}
			out = append(out, EmailAddress{Name: name, Email: strings.TrimSpace(a.Address)})
			continue
		}
		out = append(out, EmailAddress{Name: p, Email: p})
	}
	return out
}

func parseEASSingleAddress(raw string) (name, email string) {
	list := parseEASAddressList(raw)
	if len(list) == 0 {
		return "未知发件人", ""
	}
	name = strings.TrimSpace(list[0].Name)
	email = strings.TrimSpace(list[0].Email)
	if name == "" {
		name = email
	}
	if name == "" {
		name = "未知发件人"
	}
	return name, email
}

// FetchFolderMessages L1：通过 EAS Sync 滑动时间窗 + 200 字截断摘要只读拉取邮件元数据（不拉完整正文与大附件）。
func (c *EASClient) FetchFolderMessages(
	ctx context.Context,
	accountID, folderID, folderRemoteID, endpoint, username, password, deviceID, protocolVersion, policyKey string,
	windowDays int,
	cursor string,
	pageSize int,
	onPolicyUpdated func(string),
) (RemoteMessagePage, error) {
	if pageSize <= 0 || pageSize > 100 {
		pageSize = 50
	}
	syncKey := strings.TrimSpace(cursor)
	if syncKey == "0" {
		syncKey = ""
	}
	isInitialPage := syncKey == ""
	if isInitialPage {
		// Step 1：发送 SyncKey=0 获取初始 SyncKey
		initReq := wbElem(cpAirSync, "Sync",
			wbElem(cpAirSync, "Collections",
				wbElem(cpAirSync, "Collection",
					wbText(cpAirSync, "SyncKey", "0"),
					wbText(cpAirSync, "CollectionId", folderRemoteID),
				),
			),
		)
		initTree, err := c.doWBXMLWithReprovision(ctx, endpoint, "Sync", username, password, deviceID, protocolVersion, policyKey, initReq, onPolicyUpdated)
		if err != nil {
			return RemoteMessagePage{}, err
		}
		if initTree == nil {
			return RemoteMessagePage{}, errors.New("EAS Sync 初始化返回空响应")
		}
		if topSt := strings.TrimSpace(initTree.childText("Status")); topSt != "" && topSt != "1" {
			return RemoteMessagePage{}, &easSyncStatusError{Op: "初始化目录", Status: topSt}
		}
		if cols := initTree.child("Collections"); cols != nil {
			if col := cols.child("Collection"); col != nil {
				if id := strings.TrimSpace(col.childText("CollectionId")); id != "" && id != folderRemoteID {
					return RemoteMessagePage{}, errors.New("EAS Sync 初始化响应目录不匹配")
				}
				if st := strings.TrimSpace(col.childText("Status")); st != "" && st != "1" {
					return RemoteMessagePage{}, &easSyncStatusError{Op: "初始化目录", Status: st}
				}
				syncKey = strings.TrimSpace(col.childText("SyncKey"))
			}
		}
		if syncKey == "" || syncKey == "0" {
			return RemoteMessagePage{}, errors.New("EAS Sync 未返回初始 SyncKey")
		}
	}

	// Step 2：首页优先尝试 iPadOS 标准的原生 Preview 摘要；
	// 翻页（cursor != ""）直接走极速纯元数据模式（无 Preview），避免部分邮件触发网关截断导致 SyncKey 丢失或被踢回第 1 页。
	buildSyncReq := func(sk string, includePreview bool) *wbNode {
		bpChildren := []*wbNode{
			wbText(cpAirSyncBase, "Type", "2"),
			wbText(cpAirSyncBase, "TruncationSize", "0"),
		}
		if includePreview {
			bpChildren = append(bpChildren, wbText(cpAirSyncBase, "Preview", "200"))
		}
		return wbElem(cpAirSync, "Sync",
			wbElem(cpAirSync, "Collections",
				wbElem(cpAirSync, "Collection",
					wbText(cpAirSync, "SyncKey", sk),
					wbText(cpAirSync, "CollectionId", folderRemoteID),
					wbText(cpAirSync, "WindowSize", strconv.Itoa(pageSize)),
					wbElem(cpAirSync, "Options",
						wbText(cpAirSync, "FilterType", easFilterTypeForWindowDays(windowDays)),
						wbElem(cpAirSyncBase, "BodyPreference", bpChildren...),
					),
				),
			),
		)
	}

	tree, err := c.doWBXMLWithReprovision(ctx, endpoint, "Sync", username, password, deviceID, protocolVersion, policyKey, buildSyncReq(syncKey, isInitialPage), onPolicyUpdated)
	if err != nil && isInitialPage && (strings.Contains(err.Error(), "响应异常") || isEOFLikeError(err)) {
		// 仅在首页拉取遇到服务端摘要序列化截断时，重取 SyncKey 用纯元数据模式兜底；翻页绝不重置回 SyncKey=0
		initReq := wbElem(cpAirSync, "Sync",
			wbElem(cpAirSync, "Collections",
				wbElem(cpAirSync, "Collection",
					wbText(cpAirSync, "SyncKey", "0"),
					wbText(cpAirSync, "CollectionId", folderRemoteID),
				),
			),
		)
		if retryInit, rErr := c.doWBXMLWithReprovision(ctx, endpoint, "Sync", username, password, deviceID, protocolVersion, policyKey, initReq, onPolicyUpdated); rErr == nil && retryInit != nil {
			if topSt := strings.TrimSpace(retryInit.childText("Status")); topSt != "" && topSt != "1" {
				return RemoteMessagePage{}, &easSyncStatusError{Op: "初始化目录", Status: topSt}
			}
			if cols := retryInit.child("Collections"); cols != nil {
				if col := cols.child("Collection"); col != nil {
					if id := strings.TrimSpace(col.childText("CollectionId")); id != "" && id != folderRemoteID {
						return RemoteMessagePage{}, errors.New("EAS Sync 重试响应目录不匹配")
					}
					if st := strings.TrimSpace(col.childText("Status")); st != "" && st != "1" {
						return RemoteMessagePage{}, &easSyncStatusError{Op: "初始化目录", Status: st}
					}
					if freshKey := strings.TrimSpace(col.childText("SyncKey")); freshKey != "" && freshKey != "0" {
						tree, err = c.doWBXMLWithReprovision(ctx, endpoint, "Sync", username, password, deviceID, protocolVersion, policyKey, buildSyncReq(freshKey, false), onPolicyUpdated)
					}
				}
			}
		}
	}
	if err != nil {
		return RemoteMessagePage{}, err
	}
	if tree == nil {
		return RemoteMessagePage{Messages: []MessageSummary{}}, nil
	}
	if topSt := strings.TrimSpace(tree.childText("Status")); topSt != "" && topSt != "1" {
		return RemoteMessagePage{}, &easSyncStatusError{Op: "拉取邮件", Status: topSt}
	}

	var col *wbNode
	if cols := tree.child("Collections"); cols != nil {
		col = cols.child("Collection")
	}
	if col == nil {
		return RemoteMessagePage{Messages: []MessageSummary{}}, nil
	}
	if st := strings.TrimSpace(col.childText("Status")); st != "" && st != "1" {
		// Status 3 = Invalid SyncKey，交由调用方重置
		return RemoteMessagePage{}, &easSyncStatusError{Op: "拉取邮件", Status: st}
	}

	if id := strings.TrimSpace(col.childText("CollectionId")); id != "" && id != folderRemoteID {
		return RemoteMessagePage{}, errors.New("EAS Sync 响应目录不匹配")
	}
	nextSyncKey := strings.TrimSpace(col.childText("SyncKey"))
	hasMore := col.child("MoreAvailable") != nil

	var messages []MessageSummary
	if cmds := col.child("Commands"); cmds != nil {
		for _, add := range cmds.children("Add") {
			serverID := strings.TrimSpace(add.childText("ServerId"))
			appData := add.child("ApplicationData")
			if serverID == "" || appData == nil {
				continue
			}
			messages = append(messages, parseEASMessageSummary(accountID, folderID, serverID, appData, "local"))
		}
	}

	return RemoteMessagePage{
		Messages:   messages,
		NextCursor: nextSyncKey,
		HasMore:    hasMore && nextSyncKey != "",
	}, nil
}

func parseEASMessageSummary(accountID, folderID, serverID string, appData *wbNode, source string) MessageSummary {
	subject := strings.TrimSpace(appData.childText("Subject"))
	if subject == "" {
		subject = "（无主题）"
	}
	senderName, senderEmail := parseEASSingleAddress(appData.childText("From"))
	toList := parseEASAddressList(appData.childText("To"))
	ccList := parseEASAddressList(appData.childText("Cc"))
	receivedAt := parseRFC3339Millis(appData.childText("DateReceived"))
	isRead := appData.childText("Read") == "1"

	flagged := false
	flagStatus := ""
	if flagNode := appData.child("Flag"); flagNode != nil {
		switch strings.TrimSpace(flagNode.childText("FlagStatus")) {
		case "2":
			flagged = true
			flagStatus = "flagged"
		case "1":
			flagStatus = "complete"
		}
	}

	importance := normalizeImportance(appData.childText("Importance"))

	lastVerb := ""
	switch strings.TrimSpace(appData.childText("LastVerbExecuted")) {
	case "1":
		lastVerb = "replied"
	case "2":
		lastVerb = "replied_all"
	case "3":
		lastVerb = "forwarded"
	}

	var categories []string
	if catsNode := appData.child("Categories"); catsNode != nil {
		for _, cNode := range catsNode.children("Category") {
			if name := strings.TrimSpace(cNode.Text); name != "" {
				categories = append(categories, name)
			}
		}
	}

	meeting := parseEASMeetingInfo(appData, senderName, senderEmail)

	convID := parseEASConversationID(appData)

	preview := ""
	if bodyNode := appData.child("Body"); bodyNode != nil {
		preview = strings.TrimSpace(bodyNode.childText("Preview"))
		if preview == "" {
			preview = strings.TrimSpace(bodyNode.childText("Data"))
		}
	}
	if len([]rune(preview)) > 200 {
		preview = string([]rune(preview)[:200])
	}

	hasAttachments := false
	if attsNode := appData.child("Attachments"); attsNode != nil {
		for _, a := range attsNode.children("Attachment") {
			if a.childText("IsInline") != "1" {
				hasAttachments = true
				break
			}
		}
	}

	return MessageSummary{
		ID:                messageLocalID(accountID, serverID),
		AccountID:         accountID,
		FolderID:          folderID,
		RemoteID:          serverID,
		ConversationID:    convID,
		InternetMessageID: parseEASInternetMessageID(appData),
		Subject:           subject,
		SenderName:        senderName,
		SenderEmail:       senderEmail,
		To:                toList,
		Cc:                ccList,
		ReceivedAt:        receivedAt,
		BodyPreview:       preview,
		IsRead:            isRead,
		HasAttachments:    hasAttachments,
		LocalStarred:      flagged,
		FlagStatus:        flagStatus,
		Importance:        importance,
		LastVerb:          lastVerb,
		Categories:        nonNilStrings(categories),
		Meeting:           meeting,
		Source:            source,
	}
}

// parseEASConversationID 从 EAS 邮件属性节点中解析 ConversationId（兼容二进制 opaque 与文本两种编码）。
func parseEASConversationID(node *wbNode) string {
	if node == nil {
		return ""
	}
	cidNode := node.child("ConversationId")
	if cidNode == nil {
		return ""
	}
	if len(cidNode.Opaque) > 0 {
		return hex.EncodeToString(cidNode.Opaque)
	}
	return strings.TrimSpace(cidNode.Text)
}

// parseEASInternetMessageID 兼容部分网关在 EAS 邮件属性中回传的 RFC 5322 Message-ID（缺省时为空，由内容指纹兜底）。
func parseEASInternetMessageID(node *wbNode) string {
	if node == nil {
		return ""
	}
	for _, tag := range []string{"InternetMessageId", "InternetMessageID", "MessageId"} {
		if v := strings.TrimSpace(node.childText(tag)); v != "" {
			return v
		}
	}
	return ""
}

func parseMeetingTimeMillis(raw string) int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if ms := parseRFC3339Millis(s); ms > 0 {
		return ms
	}
	for _, layout := range []string{
		"20060102T150405Z",
		"20060102T150405",
		"2006-01-02T15:04:05.000Z",
		"2006-01-02T15:04:05Z",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UnixMilli()
		}
	}
	return 0
}

func parseEASMeetingInfo(appData *wbNode, fallbackOrgName, fallbackOrgEmail string) *MeetingInfo {
	if appData == nil {
		return nil
	}
	msgClass := strings.ToLower(strings.TrimSpace(appData.childText("MessageClass")))
	mr := appData.child("MeetingRequest")
	if mr == nil && !strings.HasPrefix(msgClass, "ipm.schedule.meeting") {
		return nil
	}
	msgType := "request"
	switch {
	case strings.Contains(msgClass, ".canceled"):
		msgType = "cancellation"
	case strings.Contains(msgClass, ".resp."):
		msgType = "response"
	case appData.childText("MeetingMessageType") == "2":
		msgType = "update"
	}
	info := &MeetingInfo{
		MessageType:       msgType,
		OrganizerName:     fallbackOrgName,
		OrganizerEmail:    fallbackOrgEmail,
		ResponseRequested: true,
		UserResponse:      "none",
	}
	if mr != nil {
		info.StartTime = parseMeetingTimeMillis(mr.childText("StartTime"))
		info.EndTime = parseMeetingTimeMillis(mr.childText("EndTime"))
		info.Location = strings.TrimSpace(mr.childText("Location"))
		info.AllDay = mr.childText("AllDayEvent") == "1"
		if rr := strings.TrimSpace(mr.childText("ResponseRequested")); rr != "" {
			info.ResponseRequested = rr == "1"
		}
		if org := strings.TrimSpace(mr.childText("Organizer")); org != "" {
			orgName, orgEmail := parseEASSingleAddress(org)
			if orgName != "" {
				info.OrganizerName = orgName
			}
			if orgEmail != "" {
				info.OrganizerEmail = orgEmail
			}
		}
	}
	return info
}

// FetchMessageBody L2：通过 EAS ItemOperations 按需拉取单封邮件完整 HTML 正文与 L3 附件元信息（不下载附件字节）。
// 当 folderRemoteID 为空时，自动改用持久 Search:LongId 方式拉取（兼容跨页或搜索命中的历史邮件）。
func (c *EASClient) FetchMessageBody(
	ctx context.Context,
	endpoint, username, password, deviceID, protocolVersion, policyKey, folderRemoteID, messageID, remoteID string,
	onPolicyUpdated func(string),
) (RemoteBodyResult, error) {
	fetchChildren := []*wbNode{
		wbText(cpItemOperations, "Store", "Mailbox"),
	}
	if strings.TrimSpace(folderRemoteID) == "" {
		fetchChildren = append(fetchChildren, wbText(cpSearch, "LongId", remoteID))
	} else {
		fetchChildren = append(fetchChildren,
			wbText(cpAirSync, "CollectionId", folderRemoteID),
			wbText(cpAirSync, "ServerId", remoteID),
		)
	}
	fetchChildren = append(fetchChildren,
		wbElem(cpItemOperations, "Options",
			wbElem(cpAirSyncBase, "BodyPreference",
				wbText(cpAirSyncBase, "Type", "2"), // HTML 正文
			),
		),
	)
	reqTree := wbElem(cpItemOperations, "ItemOperations",
		wbElem(cpItemOperations, "Fetch", fetchChildren...),
	)

	tree, err := c.doWBXMLWithReprovision(ctx, endpoint, "ItemOperations", username, password, deviceID, protocolVersion, policyKey, reqTree, onPolicyUpdated)
	if err != nil {
		return RemoteBodyResult{}, err
	}
	if tree == nil {
		return RemoteBodyResult{}, errors.New("EAS ItemOperations 返回空响应")
	}
	if st := tree.childText("Status"); st != "" && st != "1" {
		return RemoteBodyResult{}, fmt.Errorf("EAS 拉取正文失败（状态码 %s）", st)
	}

	var props *wbNode
	if resp := tree.child("Response"); resp != nil {
		if fetch := resp.child("Fetch"); fetch != nil {
			if fst := fetch.childText("Status"); fst != "" && fst != "1" {
				return RemoteBodyResult{}, fmt.Errorf("EAS 获取邮件详情失败（状态码 %s）", fst)
			}
			props = fetch.child("Properties")
		}
	}
	if props == nil {
		return RemoteBodyResult{}, errors.New("EAS 未返回邮件正文属性")
	}

	res := RemoteBodyResult{
		To:                parseEASAddressList(props.childText("To")),
		Cc:                parseEASAddressList(props.childText("Cc")),
		Attachments:       []AttachmentMeta{},
		InternetMessageID: parseEASInternetMessageID(props),
		Subject:           strings.TrimSpace(props.childText("Subject")),
		ReceivedAt:        parseRFC3339Millis(props.childText("DateReceived")),
		ConversationID:    parseEASConversationID(props),
	}
	res.SenderName, res.SenderEmail = parseEASSingleAddress(props.childText("From"))
	if bodyNode := props.child("Body"); bodyNode != nil {
		bType := strings.TrimSpace(bodyNode.childText("Type"))
		data := bodyNode.childText("Data")
		if bType == "2" {
			res.BodyType = "html"
			res.BodyHTML = data
			res.BodyText = stripHTMLToPlainText(data)
		} else {
			res.BodyType = "text"
			res.BodyText = data
		}
	}
	if attsNode := props.child("Attachments"); attsNode != nil {
		for _, a := range attsNode.children("Attachment") {
			fileRef := strings.TrimSpace(a.childText("FileReference"))
			if fileRef == "" {
				continue
			}
			name := strings.TrimSpace(a.childText("DisplayName"))
			if name == "" {
				name = "attachment"
			}
			sizeVal, _ := strconv.ParseInt(strings.TrimSpace(a.childText("EstimatedDataSize")), 10, 64)
			res.Attachments = append(res.Attachments, AttachmentMeta{
				ID:              attachmentLocalID(messageID, fileRef),
				MessageID:       messageID,
				RemoteID:        fileRef,
				Name:            name,
				ContentType:     strings.TrimSpace(a.childText("ContentType")),
				SizeBytes:       sizeVal,
				IsInline:        a.childText("IsInline") == "1",
				ContentID:       strings.TrimSpace(a.childText("ContentId")),
				ContentLocation: strings.TrimSpace(a.childText("ContentLocation")),
			})
		}
	}
	return res, nil
}

// DownloadAttachment L3：通过 EAS ItemOperations 按需下载单个附件二进制数据。
func (c *EASClient) DownloadAttachment(
	ctx context.Context,
	endpoint, username, password, deviceID, protocolVersion, policyKey, fileReference string,
	onPolicyUpdated func(string),
) ([]byte, error) {
	reqTree := wbElem(cpItemOperations, "ItemOperations",
		wbElem(cpItemOperations, "Fetch",
			wbText(cpItemOperations, "Store", "Mailbox"),
			wbText(cpAirSyncBase, "FileReference", fileReference),
		),
	)
	tree, err := c.doWBXMLWithReprovision(ctx, endpoint, "ItemOperations", username, password, deviceID, protocolVersion, policyKey, reqTree, onPolicyUpdated)
	if err != nil {
		return nil, err
	}
	if tree == nil {
		return nil, errors.New("EAS 下载附件返回空响应")
	}
	if resp := tree.child("Response"); resp != nil {
		if fetch := resp.child("Fetch"); fetch != nil {
			if fst := fetch.childText("Status"); fst != "" && fst != "1" {
				return nil, fmt.Errorf("EAS 下载附件失败（状态码 %s）", fst)
			}
			if props := fetch.child("Properties"); props != nil {
				if dataNode := props.child("Data"); dataNode != nil {
					if len(dataNode.Opaque) > 0 {
						return dataNode.Opaque, nil
					}
					if raw := strings.TrimSpace(dataNode.Text); raw != "" {
						decoded, decErr := base64.StdEncoding.DecodeString(raw)
						if decErr != nil {
							return []byte(raw), nil
						}
						return decoded, nil
					}
				}
			}
		}
	}
	return nil, errors.New("EAS 响应中未包含附件二进制数据")
}

// SearchMessages 通过 EAS Search(Mailbox) 执行服务端历史全量搜索。
// 请求固定 DeepTraversal 整箱。defaultInboxFolderID 不再当作缺省目录：
// 结果没有 CollectionId 时文件夹留空，避免把已发送或其他目录的命中写成收件箱。
func (c *EASClient) SearchMessages(
	ctx context.Context,
	accountID, defaultInboxFolderID, endpoint, username, password, deviceID, protocolVersion, policyKey, query string,
	limit int,
	onPolicyUpdated func(string),
) ([]MessageSummary, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return []MessageSummary{}, nil
	}
	if limit <= 0 || limit > 30 {
		limit = 20
	}
	reqTree := wbElem(cpSearch, "Search",
		wbElem(cpSearch, "Store",
			wbText(cpSearch, "Name", "Mailbox"),
			wbElem(cpSearch, "Query",
				wbElem(cpSearch, "And",
					wbText(cpAirSync, "Class", "Email"),
					wbText(cpSearch, "FreeText", q),
				),
			),
			wbElem(cpSearch, "Options",
				wbText(cpSearch, "Range", fmt.Sprintf("0-%d", limit-1)),
				wbElem(cpSearch, "DeepTraversal"),
				wbElem(cpAirSyncBase, "BodyPreference",
					wbText(cpAirSyncBase, "Type", "1"),
					wbText(cpAirSyncBase, "TruncationSize", "200"),
				),
			),
		),
	)
	tree, err := c.doWBXMLWithReprovision(ctx, endpoint, "Search", username, password, deviceID, protocolVersion, policyKey, reqTree, onPolicyUpdated)
	if err != nil {
		return nil, err
	}
	if tree == nil {
		return []MessageSummary{}, nil
	}
	var out []MessageSummary
	if resp := tree.child("Response"); resp != nil {
		if store := resp.child("Store"); store != nil {
			for _, resNode := range store.children("Result") {
				props := resNode.child("Properties")
				if props == nil {
					continue
				}
				serverID := strings.TrimSpace(resNode.childText("LongId"))
				if serverID == "" {
					serverID = strings.TrimSpace(props.childText("ServerId"))
				}
				if serverID == "" {
					continue
				}
				folderID := ""
				if colID := strings.TrimSpace(resNode.childText("CollectionId")); colID != "" {
					folderID = folderLocalID(accountID, colID)
				}
				out = append(out, parseEASMessageSummary(accountID, folderID, serverID, props, "remote-search"))
			}
		}
	}
	return out, nil
}

// ---- EAS 第二阶段：完整写操作与公司 GAL 通讯录联想 ----

func encodeBase64Lines(data []byte) string {
	raw := base64.StdEncoding.EncodeToString(data)
	var sb strings.Builder
	sb.Grow(len(raw) + len(raw)/76*2 + 2)
	for i := 0; i < len(raw); i += 76 {
		end := i + 76
		if end > len(raw) {
			end = len(raw)
		}
		sb.WriteString(raw[i:end])
		sb.WriteString("\r\n")
	}
	return sb.String()
}

func formatMIMEHeaderAddr(name, email string) string {
	email = strings.TrimSpace(email)
	name = strings.TrimSpace(name)
	if email == "" {
		return ""
	}
	if name == "" || strings.EqualFold(name, email) {
		return email
	}
	return fmt.Sprintf("%s <%s>", mime.BEncoding.Encode("utf-8", name), email)
}

func formatMIMEAddrList(addrs []string) string {
	cleaned := make([]string, 0, len(addrs))
	for _, a := range addrs {
		t := strings.TrimSpace(a)
		if t != "" {
			cleaned = append(cleaned, t)
		}
	}
	return strings.Join(cleaned, ", ")
}

func sanitizeMIMEControlChars(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || r == '\r' || r == '\n' {
			return r
		}
		if r < 0x20 || r == 0x7F {
			return -1
		}
		return r
	}, s)
}

// buildRFC5322MIME 构造标准 RFC 5322 / MIME 报文（支持 UTF-8 主题/中文附件名、Markdown HTML、内联 cid 图片与普通附件）。
func buildRFC5322MIME(fromName, fromEmail string, to, cc, bcc []string, subject, bodyText, bodyHTML string, attachments []outgoingFilePayload, importance ...string) []byte {
	impVal := ""
	if len(importance) > 0 {
		impVal = importance[0]
	}
	return buildRFC5322MIMEWithImportance(fromName, fromEmail, to, cc, bcc, subject, bodyText, bodyHTML, attachments, impVal)
}

func buildRFC5322MIMEWithImportance(fromName, fromEmail string, to, cc, bcc []string, subject, bodyText, bodyHTML string, attachments []outgoingFilePayload, importance string) []byte {
	return buildMIMEMessage(mimeMessageOptions{
		FromName: fromName, FromEmail: fromEmail,
		To: to, Cc: cc, Bcc: bcc,
		Subject: subject, BodyText: bodyText, BodyHTML: bodyHTML,
		Attachments: attachments, Importance: importance,
	})
}

// mimeMessageOptions 描述一封待组装的 RFC 5322 报文；EAS 与 SMTP 发信共用同一套组装逻辑。
type mimeMessageOptions struct {
	FromName       string
	FromEmail      string
	To, Cc, Bcc    []string
	Subject        string
	BodyText       string
	BodyHTML       string
	Attachments    []outgoingFilePayload
	Importance     string
	MessageID      string    // 含尖括号的完整 Message-ID；留空则自动生成本地占位 ID
	InReplyTo      string    // 回复/转发时指向原邮件的 Message-ID（含尖括号）
	References     string    // 会话引用链（空格分隔，含尖括号）
	OmitBcc        bool      // SMTP 外发时不得把密送名单写进报文头
	Date           time.Time // 留空取当前时间
	CalendarICS    string    // 非空时作为 text/calendar 部件与纯文本组成 alternative
	CalendarMethod string    // 如 REPLY
}

func buildMIMEMessage(o mimeMessageOptions) []byte {
	fromName, fromEmail := o.FromName, o.FromEmail
	to, cc, bcc := o.To, o.Cc, o.Bcc
	subject, importance, attachments := o.Subject, o.Importance, o.Attachments
	bodyText := sanitizeMIMEControlChars(o.BodyText)
	bodyHTML := sanitizeMIMEControlChars(o.BodyHTML)
	var inlineFiles, regularFiles []outgoingFilePayload
	for _, f := range attachments {
		if f.IsInline && strings.TrimSpace(f.ContentID) != "" {
			inlineFiles = append(inlineFiles, f)
		} else {
			regularFiles = append(regularFiles, f)
		}
	}

	var b bytes.Buffer
	if fromHdr := formatMIMEHeaderAddr(fromName, fromEmail); fromHdr != "" {
		fmt.Fprintf(&b, "From: %s\r\n", fromHdr)
	}
	if toHdr := formatMIMEAddrList(to); toHdr != "" {
		fmt.Fprintf(&b, "To: %s\r\n", toHdr)
	}
	if ccHdr := formatMIMEAddrList(cc); ccHdr != "" {
		fmt.Fprintf(&b, "Cc: %s\r\n", ccHdr)
	}
	if bccHdr := formatMIMEAddrList(bcc); bccHdr != "" && !o.OmitBcc {
		fmt.Fprintf(&b, "Bcc: %s\r\n", bccHdr)
	}
	if strings.TrimSpace(subject) != "" {
		fmt.Fprintf(&b, "Subject: %s\r\n", mime.BEncoding.Encode("utf-8", subject))
	}
	date := o.Date
	if date.IsZero() {
		date = time.Now()
	}
	fmt.Fprintf(&b, "Date: %s\r\n", date.Format(time.RFC1123Z))
	if id := strings.TrimSpace(o.MessageID); id != "" {
		fmt.Fprintf(&b, "Message-ID: %s\r\n", id)
	} else {
		fmt.Fprintf(&b, "Message-ID: <aura-%d@auramail.local>\r\n", time.Now().UnixNano())
	}
	if v := strings.TrimSpace(o.InReplyTo); v != "" {
		fmt.Fprintf(&b, "In-Reply-To: %s\r\n", v)
	}
	if v := strings.Join(strings.Fields(o.References), " "); v != "" {
		// 引用链可能很长，按 RFC 5322 在空格处折行，避免单行超过 998 字节
		fmt.Fprintf(&b, "References: %s\r\n", strings.ReplaceAll(v, " ", "\r\n "))
	}
	if strings.EqualFold(strings.TrimSpace(importance), "high") {
		b.WriteString("Importance: high\r\nX-Priority: 1\r\n")
	} else if strings.EqualFold(strings.TrimSpace(importance), "low") {
		b.WriteString("Importance: low\r\nX-Priority: 5\r\n")
	}
	b.WriteString("MIME-Version: 1.0\r\n")

	ts := time.Now().UnixNano()
	altBoundary := fmt.Sprintf("aura-alt-%d", ts)
	relBoundary := fmt.Sprintf("aura-rel-%d", ts)
	mixBoundary := fmt.Sprintf("aura-mix-%d", ts)

	hasHTML := strings.TrimSpace(bodyHTML) != ""
	hasInline := len(inlineFiles) > 0 && hasHTML
	hasRegular := len(regularFiles) > 0

	writeBodyPart := func(dst *bytes.Buffer) {
		if ics := strings.TrimSpace(o.CalendarICS); ics != "" && !hasHTML {
			method := strings.TrimSpace(o.CalendarMethod)
			if method == "" {
				method = "REPLY"
			}
			fmt.Fprintf(dst, "Content-Type: multipart/alternative; boundary=\"%s\"\r\n\r\n", altBoundary)
			fmt.Fprintf(dst, "--%s\r\n", altBoundary)
			dst.WriteString("Content-Type: text/plain; charset=\"utf-8\"\r\n")
			dst.WriteString("Content-Transfer-Encoding: base64\r\n\r\n")
			dst.WriteString(encodeBase64Lines([]byte(bodyText)))
			fmt.Fprintf(dst, "--%s\r\n", altBoundary)
			fmt.Fprintf(dst, "Content-Type: text/calendar; method=%s; charset=\"utf-8\"\r\n", method)
			dst.WriteString("Content-Transfer-Encoding: base64\r\n\r\n")
			dst.WriteString(encodeBase64Lines([]byte(ics)))
			fmt.Fprintf(dst, "--%s--\r\n", altBoundary)
			return
		}
		if hasHTML {
			fmt.Fprintf(dst, "Content-Type: multipart/alternative; boundary=\"%s\"\r\n\r\n", altBoundary)
			fmt.Fprintf(dst, "--%s\r\n", altBoundary)
			dst.WriteString("Content-Type: text/plain; charset=\"utf-8\"\r\n")
			dst.WriteString("Content-Transfer-Encoding: base64\r\n\r\n")
			dst.WriteString(encodeBase64Lines([]byte(bodyText)))

			fmt.Fprintf(dst, "--%s\r\n", altBoundary)
			dst.WriteString("Content-Type: text/html; charset=\"utf-8\"\r\n")
			dst.WriteString("Content-Transfer-Encoding: base64\r\n\r\n")
			dst.WriteString(encodeBase64Lines([]byte(bodyHTML)))
			fmt.Fprintf(dst, "--%s--\r\n", altBoundary)
			return
		}
		dst.WriteString("Content-Type: text/plain; charset=\"utf-8\"\r\n")
		dst.WriteString("Content-Transfer-Encoding: base64\r\n\r\n")
		dst.WriteString(encodeBase64Lines([]byte(bodyText)))
	}

	writeRelatedOrBody := func(dst *bytes.Buffer) {
		if !hasInline {
			writeBodyPart(dst)
			return
		}
		fmt.Fprintf(dst, "Content-Type: multipart/related; boundary=\"%s\"\r\n\r\n", relBoundary)
		fmt.Fprintf(dst, "--%s\r\n", relBoundary)
		writeBodyPart(dst)
		for _, inl := range inlineFiles {
			ct := inl.ContentType
			if ct == "" {
				ct = "image/png"
			}
			encName := mime.BEncoding.Encode("utf-8", inl.Name)
			fmt.Fprintf(dst, "--%s\r\n", relBoundary)
			fmt.Fprintf(dst, "Content-Type: %s; name=\"%s\"\r\n", ct, encName)
			fmt.Fprintf(dst, "Content-ID: <%s>\r\n", strings.Trim(strings.TrimSpace(inl.ContentID), "<>"))
			fmt.Fprintf(dst, "Content-Disposition: inline; filename=\"%s\"\r\n", encName)
			dst.WriteString("Content-Transfer-Encoding: base64\r\n\r\n")
			dst.WriteString(encodeBase64Lines(inl.Data))
		}
		fmt.Fprintf(dst, "--%s--\r\n", relBoundary)
	}

	if hasRegular {
		fmt.Fprintf(&b, "Content-Type: multipart/mixed; boundary=\"%s\"\r\n\r\n", mixBoundary)
		fmt.Fprintf(&b, "--%s\r\n", mixBoundary)
		writeRelatedOrBody(&b)
		for _, att := range regularFiles {
			ct := att.ContentType
			if ct == "" {
				ct = "application/octet-stream"
			}
			encName := mime.BEncoding.Encode("utf-8", att.Name)
			fmt.Fprintf(&b, "--%s\r\n", mixBoundary)
			fmt.Fprintf(&b, "Content-Type: %s; name=\"%s\"\r\n", ct, encName)
			fmt.Fprintf(&b, "Content-Disposition: attachment; filename=\"%s\"\r\n", encName)
			b.WriteString("Content-Transfer-Encoding: base64\r\n\r\n")
			b.WriteString(encodeBase64Lines(att.Data))
		}
		fmt.Fprintf(&b, "--%s--\r\n", mixBoundary)
	} else {
		writeRelatedOrBody(&b)
	}

	return b.Bytes()
}

// SendMessage 通过 EAS ComposeMail:SendMail 发送新邮件（支持 Markdown HTML、内联图、抄送、密送与附件）。
func (c *EASClient) SendMessage(
	ctx context.Context,
	endpoint, username, password, deviceID, protocolVersion, policyKey string,
	fromName, fromEmail string,
	to, cc, bcc []string,
	subject, bodyText, bodyHTML string,
	attachments []outgoingFilePayload,
	onPolicyUpdated func(string),
	importance ...string,
) error {
	if len(to) == 0 {
		return errors.New("至少需要填写一个有效的收件人邮箱")
	}
	mimeBytes := buildRFC5322MIME(fromName, fromEmail, to, cc, bcc, subject, bodyText, bodyHTML, attachments, importance...)
	reqTree := wbElem(cpComposeMail, "SendMail",
		wbText(cpComposeMail, "ClientId", fmt.Sprintf("aura-send-%d", time.Now().UnixNano())),
		wbElem(cpComposeMail, "SaveInSentItems"),
		wbOpaqueNode(cpComposeMail, "Mime", mimeBytes),
	)
	tree, err := c.doWBXMLWithReprovision(ctx, endpoint, "SendMail", username, password, deviceID, protocolVersion, policyKey, reqTree, onPolicyUpdated)
	if err != nil {
		return err
	}
	// EAS SendMail 成功时返回空体 200 OK；若返回非空 WBXML 则检查 Status
	if tree != nil {
		if st := tree.childText("Status"); st != "" && st != "1" {
			return fmt.Errorf("EAS 发送邮件失败（状态码 %s）", st)
		}
	}
	return nil
}

// ReplyMessage 通过 EAS ComposeMail:SmartReply 回复邮件（自动保留原邮件会话上下文）。
func (c *EASClient) ReplyMessage(
	ctx context.Context,
	endpoint, username, password, deviceID, protocolVersion, policyKey string,
	folderRemoteID, itemRemoteID string,
	fromName, fromEmail string,
	to, cc, bcc []string,
	subject, bodyText, bodyHTML string,
	attachments []outgoingFilePayload,
	onPolicyUpdated func(string),
) error {
	mimeBytes := buildRFC5322MIME(fromName, fromEmail, to, cc, bcc, subject, bodyText, bodyHTML, attachments)
	reqTree := wbElem(cpComposeMail, "SmartReply",
		wbText(cpComposeMail, "ClientId", fmt.Sprintf("aura-reply-%d", time.Now().UnixNano())),
		wbElem(cpComposeMail, "SaveInSentItems"),
		wbElem(cpComposeMail, "Source",
			wbText(cpComposeMail, "FolderId", folderRemoteID),
			wbText(cpComposeMail, "ItemId", itemRemoteID),
		),
		wbOpaqueNode(cpComposeMail, "Mime", mimeBytes),
	)
	tree, err := c.doWBXMLWithReprovision(ctx, endpoint, "SmartReply", username, password, deviceID, protocolVersion, policyKey, reqTree, onPolicyUpdated)
	if err != nil {
		return err
	}
	if tree != nil {
		if st := tree.childText("Status"); st != "" && st != "1" {
			return fmt.Errorf("EAS 回复邮件失败（状态码 %s）", st)
		}
	}
	return nil
}

// ForwardMessage 通过 EAS ComposeMail:SmartForward 转发邮件（保留原邮件正文与原附件，并支持追加新附件）。
func (c *EASClient) ForwardMessage(
	ctx context.Context,
	endpoint, username, password, deviceID, protocolVersion, policyKey string,
	folderRemoteID, itemRemoteID string,
	fromName, fromEmail string,
	to, cc, bcc []string,
	subject, bodyText, bodyHTML string,
	attachments []outgoingFilePayload,
	onPolicyUpdated func(string),
) error {
	if len(to) == 0 {
		return errors.New("转发邮件至少需要填写一个收件人邮箱")
	}
	mimeBytes := buildRFC5322MIME(fromName, fromEmail, to, cc, bcc, subject, bodyText, bodyHTML, attachments)
	reqTree := wbElem(cpComposeMail, "SmartForward",
		wbText(cpComposeMail, "ClientId", fmt.Sprintf("aura-fwd-%d", time.Now().UnixNano())),
		wbElem(cpComposeMail, "SaveInSentItems"),
		wbElem(cpComposeMail, "Source",
			wbText(cpComposeMail, "FolderId", folderRemoteID),
			wbText(cpComposeMail, "ItemId", itemRemoteID),
		),
		wbOpaqueNode(cpComposeMail, "Mime", mimeBytes),
	)
	tree, err := c.doWBXMLWithReprovision(ctx, endpoint, "SmartForward", username, password, deviceID, protocolVersion, policyKey, reqTree, onPolicyUpdated)
	if err != nil {
		return err
	}
	if tree != nil {
		if st := tree.childText("Status"); st != "" && st != "1" {
			return fmt.Errorf("EAS 转发邮件失败（状态码 %s）", st)
		}
	}
	return nil
}

// MoveMessages 通过 EAS Move:MoveItems 移动单封或批量邮件到目标文件夹，返回旧 ServerId -> 新 ServerId 映射。
// 注意：[MS-ASCMD] 规范中 MoveItems Status=3 表示移动成功。
// easMoveKey 绑定源目录和目录内身份，不能跨目录用裸 ServerId 查找响应。
type easMoveUnconfirmed struct{ err error }

func (e *easMoveUnconfirmed) Error() string {
	return "EAS 移动结果未确认，请同步核对：" + e.err.Error()
}

func easMoveKey(folder, id string) string { return folder + "\x00" + id }

func (c *EASClient) MoveMessages(
	ctx context.Context,
	endpoint, username, password, deviceID, protocolVersion, policyKey string,
	items []struct{ SrcMsgID, SrcFldID string }, dstFldID string, onPolicyUpdated func(string),
) (map[string]string, error) {
	groups := make(map[string][]string)
	var folders []string
	for _, it := range items {
		if it.SrcMsgID == "" || it.SrcFldID == "" || dstFldID == "" {
			return nil, errors.New("EAS 移动邮件缺少目录或邮件标识")
		}
		if it.SrcFldID == dstFldID {
			continue
		}
		if groups[it.SrcFldID] == nil {
			folders = append(folders, it.SrcFldID)
		}
		groups[it.SrcFldID] = append(groups[it.SrcFldID], it.SrcMsgID)
	}
	mapping := make(map[string]string, len(items))
	var firstErr error
	destinationOwners := make(map[string]string)
	ambiguousDestinations := make(map[string]bool)
	for _, folder := range folders {
		requested := make(map[string]bool)
		moves := make([]*wbNode, 0, len(groups[folder]))
		for _, id := range groups[folder] {
			if requested[id] {
				return mapping, errors.New("EAS 源目录中有重复邮件标识，无法确认移动结果")
			}
			requested[id] = true
			moves = append(moves, wbElem(cpMove, "Move", wbText(cpMove, "SrcMsgId", id), wbText(cpMove, "SrcFldId", folder), wbText(cpMove, "DstFldId", dstFldID)))
		}
		tree, err := c.doWBXMLWithReprovision(ctx, endpoint, "MoveItems", username, password, deviceID, protocolVersion, policyKey, wbElem(cpMove, "MoveItems", moves...), func(key string) {
			policyKey = key
			if onPolicyUpdated != nil {
				onPolicyUpdated(key)
			}
		})
		if err != nil {
			// 请求已按源夹拆分，不允许上层在任何后续组失败时重放整批。
			return mapping, &easMoveUnconfirmed{err}
		}
		if tree == nil {
			return mapping, errors.New("EAS 移动未返回逐项结果，请同步核对")
		}
		seen := make(map[string]int)
		destinations := make(map[string]int)
		candidates := make(map[string]string)
		for _, resp := range tree.children("Response") {
			id := strings.TrimSpace(resp.childText("SrcMsgId"))
			dst := strings.TrimSpace(resp.childText("DstMsgId"))
			status := strings.TrimSpace(resp.childText("Status"))
			if !requested[id] {
				firstErr = errors.New("EAS 移动返回未知源邮件，请同步核对")
				continue
			}
			seen[id]++
			switch {
			case status == "3" && dst != "":
				candidates[id] = dst
				destinations[dst]++
			case status == "4": // 服务器确认同夹，不迁移本地行。
			default:
				if firstErr == nil {
					firstErr = fmt.Errorf("EAS 未确认邮件已移动（状态码 %s），请同步核对", status)
				}
			}
		}
		for id := range requested {
			dst := candidates[id]
			if seen[id] != 1 || destinations[dst] > 1 {
				firstErr = errors.New("EAS 移动响应缺项或重复，请同步核对")
				continue
			}
			if dst != "" {
				key := easMoveKey(folder, id)
				if owner, exists := destinationOwners[dst]; exists {
					delete(mapping, owner)
					ambiguousDestinations[dst] = true
				}
				if ambiguousDestinations[dst] {
					firstErr = errors.New("EAS 多封邮件返回同一目标标识，请同步核对")
					continue
				}
				destinationOwners[dst] = key
				mapping[key] = dst
			}
		}
	}
	return mapping, firstErr
}

// easWriteStatusError 表示 EAS 单条回写（Sync Commands/Change）返回非成功状态码，
// 便于上层区分 ServerId 过期（状态码 6/8）并触发自愈重试，避免把失败当成功继续。
type easWriteStatusError struct {
	Status string
}

func (e *easWriteStatusError) Error() string {
	return fmt.Sprintf("EAS 回写邮件状态失败（状态码 %s）", e.Status)
}

// easSyncStatusError 表示 EAS AirSync:Sync 拉取/初始化目录返回非成功状态码。
type easSyncStatusError struct {
	Op     string
	Status string
}

func (e *easSyncStatusError) Error() string {
	return fmt.Sprintf("EAS Sync %s失败（状态码 %s）", e.Op, e.Status)
}

func easSyncOrWriteStatus(err error) (string, bool) {
	var we *easWriteStatusError
	if errors.As(err, &we) {
		return we.Status, true
	}
	var se *easSyncStatusError
	if errors.As(err, &se) {
		return se.Status, true
	}
	return "", false
}

// isEASStaleServerIDError 判断错误是否为 EAS ServerId/对象失效（状态码 6 Not found / 8 Object not found）。
func isEASStaleServerIDError(err error) bool {
	st, ok := easSyncOrWriteStatus(err)
	return ok && (st == "6" || st == "8")
}

// isEASInvalidSyncKeyError 判断错误是否为 EAS SyncKey 失效（状态码 3 Invalid synchronization key）。
func isEASInvalidSyncKeyError(err error) bool {
	st, ok := easSyncOrWriteStatus(err)
	return ok && st == "3"
}

// isEASFolderHierarchyChangedError 判断错误是否为 EAS 目录层级变更（状态码 12 Folder hierarchy changed）。
func isEASFolderHierarchyChangedError(err error) bool {
	st, ok := easSyncOrWriteStatus(err)
	return ok && st == "12"
}

// applySyncChange 通过 EAS AirSync:Sync Commands/Change 回写已读、星标或分类状态。
// 调用方必须传入该目录最近一次已完成内容同步的有效 syncKey（严禁传空或 "0"，避免清空服务端 SyncState/IdMapping 导致状态码 8），
// 成功时返回服务端推进后的 nextSyncKey 供上层持久化。
func (c *EASClient) applySyncChange(
	ctx context.Context,
	endpoint, username, password, deviceID, protocolVersion, policyKey string,
	folderRemoteID, syncKey, itemRemoteID string,
	appDataChildren []*wbNode,
	onPolicyUpdated func(string),
) (string, error) {
	// MS-ASCMD：AirSync Sync/Change 必须携带真实目录 CollectionId、有效非零 SyncKey 与目录内 ServerId；
	// 缺任一项（尤其是发送 SyncKey=0 重置同步状态或用 Search LongId 代替 ServerId）在真实服务器上必然失败。
	if strings.TrimSpace(folderRemoteID) == "" {
		return "", errors.New("EAS Sync 回写缺少目录 CollectionId，已拒绝发起非法协议请求")
	}
	if strings.TrimSpace(itemRemoteID) == "" {
		return "", errors.New("EAS Sync 回写缺少邮件 ServerId，已拒绝发起非法协议请求")
	}
	sk := strings.TrimSpace(syncKey)
	if sk == "" || sk == "0" {
		return "", errors.New("EAS Sync 回写缺少有效目录 SyncKey，已拒绝发起 SyncKey=0 重置请求")
	}

	// 直接复用有效 SyncKey 发送单条 Change 指令（GetChanges=0，不拉增量只提交状态回写）
	changeReq := wbElem(cpAirSync, "Sync",
		wbElem(cpAirSync, "Collections",
			wbElem(cpAirSync, "Collection",
				wbText(cpAirSync, "SyncKey", sk),
				wbText(cpAirSync, "CollectionId", folderRemoteID),
				wbText(cpAirSync, "GetChanges", "0"),
				wbElem(cpAirSync, "Commands",
					wbElem(cpAirSync, "Change",
						wbText(cpAirSync, "ServerId", itemRemoteID),
						wbElem(cpAirSync, "ApplicationData", appDataChildren...),
					),
				),
			),
		),
	)
	tree, err := c.doWBXMLWithReprovision(ctx, endpoint, "Sync", username, password, deviceID, protocolVersion, policyKey, changeReq, onPolicyUpdated)
	if err != nil {
		return "", err
	}
	if tree == nil {
		return "", errors.New("EAS 回写邮件状态未收到服务器响应，无法确认是否成功")
	}
	// 顶层全局错误（如 Status=12/110 目录结构变更）时响应不含 Collections，必须显式判错，不能静默当作成功
	topSt := strings.TrimSpace(tree.childText("Status"))
	if topSt != "" && topSt != "1" {
		return "", &easWriteStatusError{Status: topSt}
	}
	cols := tree.child("Collections")
	if cols == nil || cols.child("Collection") == nil {
		if topSt == "1" {
			return "", nil
		}
		return "", errors.New("EAS 回写邮件状态未收到目录响应，无法确认是否成功")
	}
	col := cols.child("Collection")
	if st := strings.TrimSpace(col.childText("Status")); st != "" && st != "1" {
		return "", &easWriteStatusError{Status: st}
	}
	// 集合级 Status=1 不代表单条 Change 成功：必须检查 Responses/Change/Status（状态码 6/8 表示 ServerId 已失效）
	if resps := col.child("Responses"); resps != nil {
		for _, ch := range resps.children("Change") {
			if st := strings.TrimSpace(ch.childText("Status")); st != "" && st != "1" {
				return "", &easWriteStatusError{Status: st}
			}
		}
	}
	return strings.TrimSpace(col.childText("SyncKey")), nil
}

// SetReadStatus 将邮件已读/未读状态同步至 Exchange ActiveSync 服务器，返回服务端推进后的 SyncKey。
func (c *EASClient) SetReadStatus(
	ctx context.Context,
	endpoint, username, password, deviceID, protocolVersion, policyKey string,
	folderRemoteID, syncKey, itemRemoteID string,
	isRead bool,
	onPolicyUpdated func(string),
) (string, error) {
	val := "0"
	if isRead {
		val = "1"
	}
	return c.applySyncChange(ctx, endpoint, username, password, deviceID, protocolVersion, policyKey, folderRemoteID, syncKey, itemRemoteID, []*wbNode{
		wbText(cpEmail, "Read", val),
	}, onPolicyUpdated)
}

// SetFlagStatus 将邮件星标/旗标状态同步至 Exchange ActiveSync 服务器，返回服务端推进后的 SyncKey。
func (c *EASClient) SetFlagStatus(
	ctx context.Context,
	endpoint, username, password, deviceID, protocolVersion, policyKey string,
	folderRemoteID, syncKey, itemRemoteID string,
	flagged bool,
	onPolicyUpdated func(string),
) (string, error) {
	var flagNode *wbNode
	if flagged {
		flagNode = wbElem(cpEmail, "Flag",
			wbText(cpEmail, "FlagStatus", "2"),
			wbText(cpEmail, "FlagType", "Follow up"),
		)
	} else {
		flagNode = wbElem(cpEmail, "Flag")
	}
	return c.applySyncChange(ctx, endpoint, username, password, deviceID, protocolVersion, policyKey, folderRemoteID, syncKey, itemRemoteID, []*wbNode{
		flagNode,
	}, onPolicyUpdated)
}

// UpdateCategories 将邮件的颜色分类标签列表同步回 Exchange ActiveSync 服务器，返回服务端推进后的 SyncKey。
func (c *EASClient) UpdateCategories(
	ctx context.Context,
	endpoint, username, password, deviceID, protocolVersion, policyKey string,
	folderRemoteID, syncKey, itemRemoteID string,
	categories []string,
	onPolicyUpdated func(string),
) (string, error) {
	clean := nonNilStrings(categories)
	children := make([]*wbNode, 0, len(clean))
	for _, name := range clean {
		children = append(children, wbText(cpEmail, "Category", name))
	}
	return c.applySyncChange(ctx, endpoint, username, password, deviceID, protocolVersion, policyKey, folderRemoteID, syncKey, itemRemoteID, []*wbNode{
		wbElem(cpEmail, "Categories", children...),
	}, onPolicyUpdated)
}

// RespondMeeting 调用 EAS MeetingResponse 命令对会议邀请执行接受(1)、暂定(2)或谢绝(3)，同步更新 Exchange 日历。
func (c *EASClient) RespondMeeting(
	ctx context.Context,
	endpoint, username, password, deviceID, protocolVersion, policyKey string,
	folderRemoteID, itemRemoteID, response string,
	onPolicyUpdated func(string),
) error {
	userRespCode := ""
	switch strings.ToLower(strings.TrimSpace(response)) {
	case "accept", "accepted":
		userRespCode = "1"
	case "tentative":
		userRespCode = "2"
	case "decline", "declined":
		userRespCode = "3"
	default:
		return fmt.Errorf("不支持的会议回应类型：%s", response)
	}
	reqTree := wbElem(cpMeetingResponse, "MeetingResponse",
		wbElem(cpMeetingResponse, "Request",
			wbText(cpMeetingResponse, "UserResponse", userRespCode),
			wbText(cpMeetingResponse, "CollectionId", folderRemoteID),
			wbText(cpMeetingResponse, "RequestId", itemRemoteID),
		),
	)
	tree, err := c.doWBXMLWithReprovision(ctx, endpoint, "MeetingResponse", username, password, deviceID, protocolVersion, policyKey, reqTree, onPolicyUpdated)
	if err != nil {
		return err
	}
	if tree == nil {
		return errors.New("EAS MeetingResponse 返回空响应")
	}
	if res := tree.child("Result"); res != nil {
		if st := strings.TrimSpace(res.childText("Status")); st != "" && st != "1" {
			return fmt.Errorf("EAS 会议回应失败（状态码 %s）", st)
		}
	}
	return nil
}

func (c *EASClient) fetchFolderSyncKey(ctx context.Context, endpoint, username, password, deviceID, protocolVersion, policyKey string, onPolicyUpdated func(string)) (string, error) {
	reqTree := wbElem(cpFolderHierarchy, "FolderSync",
		wbText(cpFolderHierarchy, "SyncKey", "0"),
	)
	tree, err := c.doWBXMLWithReprovision(ctx, endpoint, "FolderSync", username, password, deviceID, protocolVersion, policyKey, reqTree, onPolicyUpdated)
	if err != nil {
		return "", err
	}
	if tree == nil {
		return "", errors.New("EAS FolderSync 返回空响应")
	}
	sk := strings.TrimSpace(tree.childText("SyncKey"))
	if sk == "" {
		return "", errors.New("EAS FolderSync 未返回有效 SyncKey")
	}
	return sk, nil
}

// CreateFolder 在根目录或指定父目录下创建自定义邮件文件夹。
func (c *EASClient) CreateFolder(
	ctx context.Context,
	accountID, endpoint, username, password, deviceID, protocolVersion, policyKey string,
	parentRemoteID, displayName string,
	onPolicyUpdated func(string),
) (Folder, error) {
	displayName = strings.TrimSpace(displayName)
	if displayName == "" {
		return Folder{}, errors.New("文件夹名称不能为空")
	}
	syncKey, err := c.fetchFolderSyncKey(ctx, endpoint, username, password, deviceID, protocolVersion, policyKey, onPolicyUpdated)
	if err != nil {
		return Folder{}, err
	}
	parentID := strings.TrimSpace(parentRemoteID)
	if parentID == "" {
		parentID = "0"
	}
	reqTree := wbElem(cpFolderHierarchy, "FolderCreate",
		wbText(cpFolderHierarchy, "SyncKey", syncKey),
		wbText(cpFolderHierarchy, "ParentId", parentID),
		wbText(cpFolderHierarchy, "DisplayName", displayName),
		wbText(cpFolderHierarchy, "Type", "12"), // User-created mail folder
	)
	tree, err := c.doWBXMLWithReprovision(ctx, endpoint, "FolderCreate", username, password, deviceID, protocolVersion, policyKey, reqTree, onPolicyUpdated)
	if err != nil {
		return Folder{}, err
	}
	if tree == nil {
		return Folder{}, errors.New("EAS FolderCreate 返回空响应")
	}
	if st := tree.childText("Status"); st != "" && st != "1" {
		return Folder{}, fmt.Errorf("EAS 创建文件夹失败（状态码 %s）", st)
	}
	newID := strings.TrimSpace(tree.childText("ServerId"))
	if newID == "" {
		return Folder{}, errors.New("EAS 未返回新文件夹 ID")
	}
	if parentID == "0" {
		parentID = ""
	}
	return Folder{
		ID:             folderLocalID(accountID, newID),
		AccountID:      accountID,
		RemoteID:       newID,
		ParentRemoteID: parentID,
		DisplayName:    displayName,
		FolderType:     "custom",
	}, nil
}

// RenameFolder 重命名自定义邮件文件夹。
func (c *EASClient) RenameFolder(
	ctx context.Context,
	endpoint, username, password, deviceID, protocolVersion, policyKey string,
	folderRemoteID, parentRemoteID, newName string,
	onPolicyUpdated func(string),
) error {
	newName = strings.TrimSpace(newName)
	if newName == "" {
		return errors.New("文件夹名称不能为空")
	}
	syncKey, err := c.fetchFolderSyncKey(ctx, endpoint, username, password, deviceID, protocolVersion, policyKey, onPolicyUpdated)
	if err != nil {
		return err
	}
	parentID := strings.TrimSpace(parentRemoteID)
	if parentID == "" {
		parentID = "0"
	}
	reqTree := wbElem(cpFolderHierarchy, "FolderUpdate",
		wbText(cpFolderHierarchy, "SyncKey", syncKey),
		wbText(cpFolderHierarchy, "ServerId", folderRemoteID),
		wbText(cpFolderHierarchy, "ParentId", parentID),
		wbText(cpFolderHierarchy, "DisplayName", newName),
	)
	tree, err := c.doWBXMLWithReprovision(ctx, endpoint, "FolderUpdate", username, password, deviceID, protocolVersion, policyKey, reqTree, onPolicyUpdated)
	if err != nil {
		return err
	}
	if tree != nil {
		if st := tree.childText("Status"); st != "" && st != "1" {
			return fmt.Errorf("EAS 重命名文件夹失败（状态码 %s）", st)
		}
	}
	return nil
}

// DeleteFolder 安全删除自定义文件夹（通过 FolderUpdate 移入「已删除邮件」，遵循软删除铁线）。
func (c *EASClient) DeleteFolder(
	ctx context.Context,
	endpoint, username, password, deviceID, protocolVersion, policyKey string,
	folderRemoteID, deletedItemsRemoteID, currentName string,
	onPolicyUpdated func(string),
) error {
	if strings.TrimSpace(deletedItemsRemoteID) == "" {
		return errors.New("未找到服务器「已删除邮件」文件夹，为防止不可逆删除已中止操作")
	}
	syncKey, err := c.fetchFolderSyncKey(ctx, endpoint, username, password, deviceID, protocolVersion, policyKey, onPolicyUpdated)
	if err != nil {
		return err
	}
	reqTree := wbElem(cpFolderHierarchy, "FolderUpdate",
		wbText(cpFolderHierarchy, "SyncKey", syncKey),
		wbText(cpFolderHierarchy, "ServerId", folderRemoteID),
		wbText(cpFolderHierarchy, "ParentId", deletedItemsRemoteID),
		wbText(cpFolderHierarchy, "DisplayName", currentName),
	)
	tree, err := c.doWBXMLWithReprovision(ctx, endpoint, "FolderUpdate", username, password, deviceID, protocolVersion, policyKey, reqTree, onPolicyUpdated)
	if err != nil {
		return err
	}
	if tree != nil {
		if st := tree.childText("Status"); st != "" && st != "1" {
			return fmt.Errorf("EAS 移入已删除文件夹失败（状态码 %s）", st)
		}
	}
	return nil
}

// SearchGAL 通过 EAS Search(GAL) 检索公司全局通讯录，支持免 VPN 时收件人自动补全。
func (c *EASClient) SearchGAL(
	ctx context.Context,
	endpoint, username, password, deviceID, protocolVersion, policyKey, query string,
	onPolicyUpdated func(string),
) ([]ContactSuggestion, error) {
	q := strings.TrimSpace(query)
	if len([]rune(q)) < 2 {
		return []ContactSuggestion{}, nil
	}
	reqTree := wbElem(cpSearch, "Search",
		wbElem(cpSearch, "Store",
			wbText(cpSearch, "Name", "GAL"),
			wbText(cpSearch, "Query", q),
			wbElem(cpSearch, "Options",
				wbText(cpSearch, "Range", "0-9"),
			),
		),
	)
	tree, err := c.doWBXMLWithReprovision(ctx, endpoint, "Search", username, password, deviceID, protocolVersion, policyKey, reqTree, onPolicyUpdated)
	if err != nil {
		return nil, err
	}
	if tree == nil {
		return []ContactSuggestion{}, nil
	}
	out := make([]ContactSuggestion, 0)
	if resp := tree.child("Response"); resp != nil {
		if store := resp.child("Store"); store != nil {
			for _, r := range store.children("Result") {
				props := r.child("Properties")
				if props == nil {
					continue
				}
				email := strings.TrimSpace(props.childText("EmailAddress"))
				if email == "" || !strings.Contains(email, "@") {
					continue
				}
				name := strings.TrimSpace(props.childText("DisplayName"))
				if name == "" {
					name = email
				}
				out = append(out, ContactSuggestion{
					Name:   name,
					Email:  email,
					Source: "directory",
				})
			}
		}
	}
	return out, nil
}

// encodeAvatarDataURL 将原始头像字节或 Base64 字符串安全规范化为 data:image/...;base64,...。
func encodeAvatarDataURL(raw []byte) string {
	if len(raw) < 16 || len(raw) > 256*1024 {
		return ""
	}
	mimeType := "image/jpeg"
	if len(raw) >= 8 && raw[0] == 0x89 && raw[1] == 0x50 && raw[2] == 0x4E && raw[3] == 0x47 {
		mimeType = "image/png"
	} else if len(raw) >= 4 && raw[0] == 0x47 && raw[1] == 0x49 && raw[2] == 0x46 {
		mimeType = "image/gif"
	} else if len(raw) >= 12 && string(raw[0:4]) == "RIFF" && string(raw[8:12]) == "WEBP" {
		mimeType = "image/webp"
	}
	return "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(raw)
}

// LookupGALProfile 通过 EAS Search(GAL) 携带 Picture 选项查询单个同事的真实头像与组织名片信息（免 VPN 可用）。
func (c *EASClient) LookupGALProfile(
	ctx context.Context,
	endpoint, username, password, deviceID, protocolVersion, policyKey, email string,
	onPolicyUpdated func(string),
) (ContactProfile, bool, error) {
	target := strings.ToLower(strings.TrimSpace(email))
	if target == "" || !strings.Contains(target, "@") {
		return ContactProfile{}, false, nil
	}
	reqTree := wbElem(cpSearch, "Search",
		wbElem(cpSearch, "Store",
			wbText(cpSearch, "Name", "GAL"),
			wbText(cpSearch, "Query", target),
			wbElem(cpSearch, "Options",
				wbText(cpSearch, "Range", "0-4"),
				wbElem(cpSearch, "Picture",
					wbText(cpSearch, "MaxSize", "102400"),
					wbText(cpSearch, "MaxPictures", "5"),
				),
			),
		),
	)
	tree, err := c.doWBXMLWithReprovision(ctx, endpoint, "Search", username, password, deviceID, protocolVersion, policyKey, reqTree, onPolicyUpdated)
	if err != nil {
		return ContactProfile{}, false, err
	}
	if tree == nil {
		return ContactProfile{}, false, nil
	}

	var results []*wbNode
	if resp := tree.child("Response"); resp != nil {
		if store := resp.child("Store"); store != nil {
			results = store.children("Result")
		}
	}
	if len(results) == 0 {
		return ContactProfile{}, false, nil
	}

	var matched *wbNode
	localPart := strings.SplitN(target, "@", 2)[0]
	for _, r := range results {
		props := r.child("Properties")
		if props == nil {
			continue
		}
		candEmail := strings.ToLower(strings.TrimSpace(props.childText("EmailAddress")))
		if candEmail == target {
			matched = props
			break
		}
		if matched == nil && len(results) == 1 && candEmail != "" && strings.HasPrefix(candEmail, localPart+"@") {
			matched = props
		}
	}
	if matched == nil {
		return ContactProfile{}, false, nil
	}

	prof := ContactProfile{
		Email:       target,
		DisplayName: strings.TrimSpace(matched.childText("DisplayName")),
		Title:       strings.TrimSpace(matched.childText("Title")),
		Company:     strings.TrimSpace(matched.childText("Company")),
		Office:      strings.TrimSpace(matched.childText("Office")),
		Phone:       strings.TrimSpace(matched.childText("Phone")),
		MobilePhone: strings.TrimSpace(matched.childText("MobilePhone")),
		UpdatedAt:   time.Now().UnixMilli(),
	}
	if pic := matched.child("Picture"); pic != nil {
		st := strings.TrimSpace(pic.childText("Status"))
		if st == "" || st == "1" {
			if dataNode := pic.child("Data"); dataNode != nil {
				var rawBytes []byte
				if len(dataNode.Opaque) > 0 {
					rawBytes = dataNode.Opaque
				} else if txt := strings.TrimSpace(dataNode.Text); txt != "" {
					if dec, decErr := base64.StdEncoding.DecodeString(txt); decErr == nil {
						rawBytes = dec
					}
				}
				if dataURL := encodeAvatarDataURL(rawBytes); dataURL != "" {
					prof.AvatarDataURL = dataURL
					prof.HasPhoto = true
				}
			}
		}
	}
	return prof, true, nil
}

// EASPingResult 表示单次 EAS Ping 长连接心跳返回结果。
type EASPingResult struct {
	Status            string
	ChangedFolderIDs  []string
	HeartbeatInterval int
}

// Ping 发送标准 EAS Ping 长连接请求监听指定文件夹变更（Status=1 心跳到期无变更，Status=2 有新邮件，Status=5 需调整心跳间隔）。
func (c *EASClient) Ping(
	ctx context.Context,
	endpoint, username, password, deviceID, protocolVersion, policyKey string,
	folderRemoteIDs []string,
	heartbeatSec int,
	onPolicyUpdated func(string),
) (EASPingResult, error) {
	if len(folderRemoteIDs) == 0 {
		return EASPingResult{}, errors.New("EAS Ping 至少需要监听一个文件夹")
	}
	if heartbeatSec < 60 {
		heartbeatSec = 60
	}
	if heartbeatSec > 1800 {
		heartbeatSec = 1800
	}

	folderNodes := make([]*wbNode, 0, len(folderRemoteIDs))
	for _, fid := range folderRemoteIDs {
		fid = strings.TrimSpace(fid)
		if fid == "" {
			continue
		}
		folderNodes = append(folderNodes, wbElem(cpPing, "Folder",
			wbText(cpPing, "Id", fid),
			wbText(cpPing, "Class", "Email"),
		))
	}
	reqTree := wbElem(cpPing, "Ping",
		wbText(cpPing, "HeartbeatInterval", strconv.Itoa(heartbeatSec)),
		wbElem(cpPing, "Folders", folderNodes...),
	)

	// Ping 是长连接挂起请求，使用独立长超时 HTTP Client（复用底层的 Transport 以便测试拦截与 TLS 配置一致）
	longClient := &http.Client{
		Transport: c.httpClient.Transport,
		Timeout:   time.Duration(heartbeatSec+90) * time.Second,
	}
	pingCaller := &EASClient{httpClient: longClient}

	tree, err := pingCaller.doWBXMLWithReprovision(ctx, endpoint, "Ping", username, password, deviceID, protocolVersion, policyKey, reqTree, onPolicyUpdated)
	if err != nil {
		return EASPingResult{}, err
	}
	if tree == nil {
		return EASPingResult{Status: "1"}, nil
	}

	res := EASPingResult{
		Status: strings.TrimSpace(tree.childText("Status")),
	}
	if hbStr := strings.TrimSpace(tree.childText("HeartbeatInterval")); hbStr != "" {
		if hb, convErr := strconv.Atoi(hbStr); convErr == nil && hb > 0 {
			res.HeartbeatInterval = hb
		}
	}
	if foldersNode := tree.child("Folders"); foldersNode != nil {
		for _, fn := range foldersNode.children("Folder") {
			if id := strings.TrimSpace(fn.Text); id != "" {
				res.ChangedFolderIDs = append(res.ChangedFolderIDs, id)
			} else if id := strings.TrimSpace(fn.childText("Id")); id != "" {
				res.ChangedFolderIDs = append(res.ChangedFolderIDs, id)
			}
		}
	}
	return res, nil
}
