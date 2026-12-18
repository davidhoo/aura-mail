package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/textproto"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-message/charset"
)

// 本文件收纳 IMAP 报文层的纯函数：远端 ID 编解码、服务器地址归一化、
// BODYSTRUCTURE 解析、传输编码 / 字符集解码与列表预览生成，均不发起网络请求。

const (
	imapRemoteIDPrefix    = "imap:"
	imapAttachmentPrefix  = "part:"
	imapConversationToken = "mid:" // 会话 ID 前缀，避免被误判为 Exchange ConversationIndex GUID
	imapPreviewMaxRunes   = 255
	imapPreviewPlainBytes = 2048
	imapPreviewHTMLBytes  = 16 * 1024
)

// imapRemoteID 生成 IMAP 邮件的远端 ID：imap:<UIDVALIDITY>:<UID>:<邮箱夹名>。
// UID 只在「邮箱夹 + UIDVALIDITY」内唯一，因此三者都要进 ID；邮箱夹名放最后，允许其自身含冒号。
func imapRemoteID(validity uint32, uid uint32, mailbox string) string {
	return fmt.Sprintf("%s%d:%d:%s", imapRemoteIDPrefix, validity, uid, mailbox)
}

// parseIMAPRemoteID 是 imapRemoteID 的逆运算。
func parseIMAPRemoteID(remoteID string) (validity uint32, uid uint32, mailbox string, ok bool) {
	if !strings.HasPrefix(remoteID, imapRemoteIDPrefix) {
		return 0, 0, "", false
	}
	parts := strings.SplitN(strings.TrimPrefix(remoteID, imapRemoteIDPrefix), ":", 3)
	if len(parts) != 3 || parts[2] == "" {
		return 0, 0, "", false
	}
	v, err1 := strconv.ParseUint(parts[0], 10, 32)
	u, err2 := strconv.ParseUint(parts[1], 10, 32)
	if err1 != nil || err2 != nil || u == 0 {
		return 0, 0, "", false
	}
	return uint32(v), uint32(u), parts[2], true
}

// normalizeMailServerEndpoint 把用户填写的服务器地址归一化为带协议头的 endpoint。
// kind 为 "imap" 或 "smtp"；接受 host、host:port 或完整协议头。
// 隐式 TLS 记作 imaps:// smtps://，STARTTLS 记作 imap:// smtp://，本应用不提供明文通道。
func normalizeMailServerEndpoint(raw, kind string) (string, error) {
	label := "IMAP"
	tlsPort, startTLSPorts := "993", []string{"143"}
	if kind == "smtp" {
		label = "SMTP"
		tlsPort, startTLSPorts = "465", []string{"587", "25", "2525"}
	}
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", fmt.Errorf("请填写 %s 服务器地址", label)
	}

	scheme := ""
	if i := strings.Index(v, "://"); i > 0 {
		scheme = strings.ToLower(v[:i])
		v = v[i+3:]
	}
	v = strings.TrimRight(v, "/")
	if strings.ContainsAny(v, "/?#@ ") {
		return "", fmt.Errorf("%s 服务器地址格式不正确，请填写「主机名:端口」", label)
	}

	host, port := v, ""
	if h, p, err := net.SplitHostPort(v); err == nil {
		host, port = h, p
	} else if strings.Count(v, ":") == 1 {
		return "", fmt.Errorf("%s 服务器地址格式不正确，请填写「主机名:端口」", label)
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return "", fmt.Errorf("请填写 %s 服务器主机名", label)
	}
	if port != "" {
		if n, err := strconv.Atoi(port); err != nil || n <= 0 || n > 65535 {
			return "", fmt.Errorf("%s 服务器端口不正确：%s", label, port)
		}
	}

	implicitTLS := true
	switch scheme {
	case "":
		for _, p := range startTLSPorts {
			if port == p {
				implicitTLS = false
			}
		}
	case kind + "s":
		implicitTLS = true
	case kind:
		implicitTLS = false
	default:
		return "", fmt.Errorf("%s 服务器地址的协议头不受支持：%s://", label, scheme)
	}
	if port == "" {
		port = tlsPort
		if !implicitTLS {
			port = startTLSPorts[0]
		}
	}
	if implicitTLS {
		return fmt.Sprintf("%ss://%s", kind, net.JoinHostPort(host, port)), nil
	}
	return fmt.Sprintf("%s://%s", kind, net.JoinHostPort(host, port)), nil
}

// parseMailServerEndpoint 拆解归一化后的 endpoint。
func parseMailServerEndpoint(endpoint, kind string) (host, port string, implicitTLS bool, err error) {
	norm, err := normalizeMailServerEndpoint(endpoint, kind)
	if err != nil {
		return "", "", false, err
	}
	i := strings.Index(norm, "://")
	implicitTLS = norm[:i] == kind+"s"
	host, port, err = net.SplitHostPort(norm[i+3:])
	return host, port, implicitTLS, err
}

// normalizeMessageID 去掉 Message-ID 两侧的全部 Unicode 空白与尖括号（保留大小写语义），便于比较与索引匹配。
func normalizeMessageID(raw string) string {
	s := strings.TrimSpace(raw)
	for {
		trimmed := strings.TrimSpace(strings.Trim(s, "<>"))
		if trimmed == s {
			return s
		}
		s = trimmed
	}
}

// bracketMessageID 返回带尖括号的 Message-ID；空值返回空串。
func bracketMessageID(raw string) string {
	id := normalizeMessageID(raw)
	if id == "" {
		return ""
	}
	return "<" + id + ">"
}

// parseMessageIDList 解析 References / In-Reply-To 头中的 Message-ID 列表（不含尖括号）。
func parseMessageIDList(raw string) []string {
	var out []string
	for {
		start := strings.IndexByte(raw, '<')
		if start < 0 {
			break
		}
		end := strings.IndexByte(raw[start:], '>')
		if end < 0 {
			break
		}
		if id := strings.TrimSpace(raw[start+1 : start+end]); id != "" {
			out = append(out, id)
		}
		raw = raw[start+end+1:]
	}
	return out
}

// imapConversationID 以会话根 Message-ID 作为会话 ID：
// References 首项 → In-Reply-To → 自身 Message-ID。
func imapConversationID(references []string, inReplyTo []string, messageID string) string {
	root := ""
	switch {
	case len(references) > 0:
		root = references[0]
	case len(inReplyTo) > 0:
		root = inReplyTo[0]
	default:
		root = messageID
	}
	root = normalizeMessageID(root)
	if root == "" {
		return ""
	}
	return imapConversationToken + root
}

func imapAddressesToEmail(addrs []imap.Address) []EmailAddress {
	out := make([]EmailAddress, 0, len(addrs))
	for _, a := range addrs {
		// Host 为空表示 RFC 5322 分组语法的起止标记，不是真实地址
		if a.Mailbox == "" || a.Host == "" {
			continue
		}
		email := a.Addr()
		name := strings.TrimSpace(a.Name)
		if name == "" {
			name = email
		}
		out = append(out, EmailAddress{Name: name, Email: email})
	}
	return out
}

func imapHasFlag(flags []imap.Flag, want imap.Flag) bool {
	for _, f := range flags {
		if strings.EqualFold(string(f), string(want)) {
			return true
		}
	}
	return false
}

// imapPartRef 指向 BODYSTRUCTURE 中的一个叶子部件。
type imapPartRef struct {
	Path []int
	Part *imap.BodyStructureSinglePart
}

// imapBodyLayout 是对 BODYSTRUCTURE 的归纳：正文候选部件与附件部件。
type imapBodyLayout struct {
	Plain       *imapPartRef
	HTML        *imapPartRef
	Attachments []imapPartRef
}

func imapPartPathString(path []int) string {
	segs := make([]string, len(path))
	for i, n := range path {
		segs[i] = strconv.Itoa(n)
	}
	return strings.Join(segs, ".")
}

func parseIMAPPartPath(raw string) ([]int, bool) {
	raw = strings.TrimPrefix(raw, imapAttachmentPrefix)
	if raw == "" {
		return nil, false
	}
	segs := strings.Split(raw, ".")
	out := make([]int, 0, len(segs))
	for _, s := range segs {
		n, err := strconv.Atoi(s)
		if err != nil || n <= 0 {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}

// analyzeIMAPBodyStructure 遍历 BODYSTRUCTURE，挑出首个 text/plain、首个 text/html 作为正文，
// 其余叶子部件一律视为附件（含内联图片）。
func analyzeIMAPBodyStructure(bs imap.BodyStructure) imapBodyLayout {
	var layout imapBodyLayout
	if bs == nil {
		return layout
	}
	bs.Walk(func(path []int, part imap.BodyStructure) bool {
		single, ok := part.(*imap.BodyStructureSinglePart)
		if !ok {
			return true
		}
		ref := imapPartRef{Path: append([]int(nil), path...), Part: single}
		dispValue := ""
		if d := single.Disposition(); d != nil {
			dispValue = strings.ToLower(d.Value)
		}
		isText := strings.EqualFold(single.Type, "text")
		if isText && dispValue != "attachment" && imapPartFilename(single) == "" {
			switch strings.ToLower(single.Subtype) {
			case "plain":
				if layout.Plain == nil {
					layout.Plain = &ref
				}
				return true
			case "html":
				if layout.HTML == nil {
					layout.HTML = &ref
				}
				return true
			}
		}
		layout.Attachments = append(layout.Attachments, ref)
		return true
	})
	return layout
}

// imapPartFilename 取部件文件名，兼容 RFC 2231 扩展参数（filename*= 形式）与 RFC 2047 编码字。
func imapPartFilename(part *imap.BodyStructureSinglePart) string {
	if part == nil {
		return ""
	}
	pick := func(params map[string]string, key string) string {
		if len(params) == 0 {
			return ""
		}
		if v := strings.TrimSpace(params[key]); v != "" {
			return decodeMIMEWords(v)
		}
		// 把 key* / key*0 / key*0* 等扩展参数交给标准库按 RFC 2231 还原
		var b strings.Builder
		b.WriteString("x/y")
		keys := make([]string, 0, len(params))
		for k := range params {
			if strings.HasPrefix(k, key+"*") {
				keys = append(keys, k)
			}
		}
		if len(keys) == 0 {
			return ""
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := params[k]
			if strings.HasSuffix(k, "*") {
				fmt.Fprintf(&b, "; %s=%s", k, v)
			} else {
				fmt.Fprintf(&b, "; %s=%q", k, v)
			}
		}
		if _, decoded, err := mime.ParseMediaType(b.String()); err == nil {
			return strings.TrimSpace(decoded[key])
		}
		return ""
	}
	if d := part.Disposition(); d != nil {
		if name := pick(d.Params, "filename"); name != "" {
			return name
		}
	}
	return pick(part.Params, "name")
}

// imapAttachmentFromPart 把附件部件转换为 AttachmentMeta（RemoteID 为 part:<路径>）。
func imapAttachmentFromPart(messageID string, ref imapPartRef) AttachmentMeta {
	part := ref.Part
	pathStr := imapPartPathString(ref.Path)
	contentType := strings.ToLower(part.Type + "/" + part.Subtype)
	contentID := strings.Trim(strings.TrimSpace(part.ID), "<>")
	dispValue := ""
	if d := part.Disposition(); d != nil {
		dispValue = strings.ToLower(d.Value)
	}
	isImage := strings.EqualFold(part.Type, "image")
	inline := contentID != "" && (dispValue == "inline" || (isImage && dispValue != "attachment"))

	contentLocation := ""
	if part.Extended != nil {
		contentLocation = strings.TrimSpace(part.Extended.Location)
	}
	name := sanitizeIMAPAttachmentName(imapPartFilename(part))
	if name == "" {
		switch {
		case contentType == "message/rfc822":
			name = "附件邮件-" + pathStr + ".eml"
		case contentType == "text/calendar":
			name = "invite.ics"
		case isImage:
			name = "image-" + pathStr + "." + strings.ToLower(part.Subtype)
		default:
			name = "attachment-" + pathStr
		}
	}

	size := int64(part.Size)
	if strings.EqualFold(part.Encoding, "base64") {
		size = size * 3 / 4
	}
	remoteID := imapAttachmentPrefix + pathStr
	return AttachmentMeta{
		ID:              attachmentLocalID(messageID, remoteID),
		MessageID:       messageID,
		RemoteID:        remoteID,
		Name:            name,
		ContentType:     contentType,
		SizeBytes:       size,
		IsInline:        inline,
		ContentID:       contentID,
		ContentLocation: contentLocation,
	}
}

var imapWordDecoder = &mime.WordDecoder{CharsetReader: charset.Reader}

// decodeMIMEWords 解码 RFC 2047 编码字（=?utf-8?B?…?=），失败时原样返回。
func decodeMIMEWords(s string) string {
	if !strings.Contains(s, "=?") {
		return s
	}
	if out, err := imapWordDecoder.DecodeHeader(s); err == nil {
		return out
	}
	return s
}

// decodeTransferEncoding 按 Content-Transfer-Encoding 解码部件字节；
// 容忍被 partial fetch 截断的输入，尽量返回已能解出的前缀。
func decodeTransferEncoding(data []byte, encoding string) []byte {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "base64":
		clean := make([]byte, 0, len(data))
		for _, c := range data {
			if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/' {
				clean = append(clean, c)
			}
		}
		// 无填充 base64 只有余 1 个字符时不成组（截断所致），丢弃即可；余 2、3 个字符仍可解出 1、2 字节
		if len(clean)%4 == 1 {
			clean = clean[:len(clean)-1]
		}
		out := make([]byte, base64.RawStdEncoding.DecodedLen(len(clean)))
		n, _ := base64.RawStdEncoding.Decode(out, clean)
		return out[:n]
	case "quoted-printable":
		out, _ := io.ReadAll(quotedprintable.NewReader(bytes.NewReader(data)))
		return out
	default:
		return data
	}
}

// decodeCharsetText 把部件字节按声明的字符集转为 UTF-8 字符串。
// 未声明或声明有误时：合法 UTF-8 直接使用，否则按 GB18030 兜底（国内邮件最常见的缺省编码）。
func decodeCharsetText(data []byte, charsetName string) string {
	name := strings.ToLower(strings.Trim(strings.TrimSpace(charsetName), `"'`))
	tryDecode := func(cs string) (string, bool) {
		r, err := charset.Reader(cs, bytes.NewReader(data))
		if err != nil {
			return "", false
		}
		out, err := io.ReadAll(r)
		if err != nil && len(out) == 0 {
			return "", false
		}
		return string(out), true
	}
	if name != "" && name != "utf-8" && name != "utf8" && name != "us-ascii" && name != "ascii" {
		if out, ok := tryDecode(name); ok {
			return strings.ToValidUTF8(out, "")
		}
	}
	if utf8.Valid(data) {
		return string(data)
	}
	// 截断造成的尾部半个字符不算编码错误
	if trimmed := trimIncompleteUTF8(data); utf8.Valid(trimmed) {
		return string(trimmed)
	}
	if name == "" || name == "utf-8" || name == "utf8" || name == "us-ascii" || name == "ascii" {
		if out, ok := tryDecode("gb18030"); ok {
			return strings.ToValidUTF8(out, "")
		}
	}
	return strings.ToValidUTF8(string(data), "")
}

// trimIncompleteUTF8 去掉末尾被截断的半个 UTF-8 字符；其余位置的非法字节不处理。
func trimIncompleteUTF8(data []byte) []byte {
	for i := 1; i <= utf8.UTFMax && i <= len(data); i++ {
		tail := data[len(data)-i:]
		if utf8.RuneStart(tail[0]) {
			if !utf8.FullRune(tail) {
				return data[:len(data)-i]
			}
			break
		}
	}
	return data
}

// decodeIMAPTextPart 解码一个文本部件（传输编码 + 字符集）。
func decodeIMAPTextPart(data []byte, part *imap.BodyStructureSinglePart) string {
	if part == nil {
		return decodeCharsetText(data, "")
	}
	return decodeCharsetText(decodeTransferEncoding(data, part.Encoding), part.Params["charset"])
}

// buildIMAPPreview 由（可能被截断的）正文片段生成列表预览。
func buildIMAPPreview(text string, isHTML bool) string {
	if isHTML {
		text = html.UnescapeString(stripHTMLToPlainText(text))
	}
	text = strings.ToValidUTF8(text, "")
	fields := strings.FieldsFunc(text, func(r rune) bool {
		// 折叠空白，并剔除营销邮件常用的零宽占位符
		return r == ' ' || r == '\n' || r == '\r' || r == '\t' || r == '\u00a0' ||
			r == '\u200b' || r == '\u200c' || r == '\u200d' || r == '\ufeff' || r == '\u034f'
	})
	out := strings.Join(fields, " ")
	if utf8.RuneCountInString(out) > imapPreviewMaxRunes {
		runes := []rune(out)
		out = strings.TrimSpace(string(runes[:imapPreviewMaxRunes])) + "…"
	}
	return out
}

// parseIMAPHeaderFields 解析 FETCH 返回的头部片段，键统一小写，多值以换行拼接。
func parseIMAPHeaderFields(raw []byte) map[string]string {
	out := make(map[string]string)
	if len(bytes.TrimSpace(raw)) == 0 {
		return out
	}
	if !bytes.HasSuffix(raw, []byte("\r\n\r\n")) && !bytes.HasSuffix(raw, []byte("\n\n")) {
		raw = append(append([]byte(nil), raw...), "\r\n\r\n"...)
	}
	hdr, _ := textproto.NewReader(bufio.NewReader(bytes.NewReader(raw))).ReadMIMEHeader()
	for k, vals := range hdr {
		out[strings.ToLower(k)] = strings.Join(vals, "\n")
	}
	return out
}

// imapImportanceFromHeaders 把 Importance / X-Priority 头映射为 high | normal | low。
func imapImportanceFromHeaders(headers map[string]string) string {
	switch strings.ToLower(strings.TrimSpace(headers["importance"])) {
	case "high":
		return "high"
	case "low":
		return "low"
	}
	if p := strings.TrimSpace(headers["x-priority"]); p != "" {
		switch p[0] {
		case '1', '2':
			return "high"
		case '4', '5':
			return "low"
		}
	}
	return "normal"
}

// imapSystemKeyword 是不应展示为用户分类的系统标志与常见关键字。
func imapSystemKeyword(flag imap.Flag) bool {
	switch imap.Flag(strings.ToLower(string(flag))) {
	case imap.Flag("\\seen"), imap.Flag("\\answered"), imap.Flag("\\flagged"),
		imap.Flag("\\deleted"), imap.Flag("\\draft"), imap.Flag("\\recent"),
		imap.Flag("$forwarded"), imap.Flag("$mdnsent"), imap.Flag("$junk"),
		imap.Flag("$notjunk"), imap.Flag("$phishing"), imap.Flag("$important"):
		return true
	default:
		return strings.HasPrefix(string(flag), "\\")
	}
}

// imapCategoriesFromFlags 取出可作为分类展示的自定义关键字。
func imapCategoriesFromFlags(flags []imap.Flag) []string {
	var out []string
	seen := map[string]bool{}
	for _, flag := range flags {
		name := strings.TrimSpace(string(flag))
		if name == "" || imapSystemKeyword(flag) || seen[name] {
			continue
		}
		if _, err := imapCategoryFlag(name); err != nil {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

// imapCategoryFlag 把分类名转成 IMAP 关键字。名称不能含空格或协议保留字符。
func imapCategoryFlag(name string) (imap.Flag, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("分类名称不能为空")
	}
	for _, r := range name {
		if r <= ' ' || strings.ContainsRune("(){%*\"\\]", r) {
			return "", fmt.Errorf("IMAP 分类「%s」不能包含空格或 (){%%*\"\\] 等字符", name)
		}
	}
	return imap.Flag(name), nil
}

func imapCalendarPart(layout imapBodyLayout) *imapPartRef {
	for i := range layout.Attachments {
		part := layout.Attachments[i].Part
		if part != nil && strings.EqualFold(part.Type, "text") && strings.EqualFold(part.Subtype, "calendar") {
			ref := layout.Attachments[i]
			return &ref
		}
	}
	return nil
}

type imapCalendarEvent struct {
	Method         string
	UID            string
	Summary        string
	Location       string
	OrganizerName  string
	OrganizerEmail string
	StartLine      string
	EndLine        string
	Start          time.Time
	End            time.Time
	AllDay         bool
	Sequence       string
	RecurrenceID   string
}

func (ev imapCalendarEvent) meetingInfo() MeetingInfo {
	kind := "request"
	switch strings.ToUpper(ev.Method) {
	case "CANCEL":
		kind = "cancellation"
	case "REPLY", "COUNTER":
		kind = "response"
	}
	info := MeetingInfo{
		MessageType:       kind,
		Location:          ev.Location,
		OrganizerName:     ev.OrganizerName,
		OrganizerEmail:    ev.OrganizerEmail,
		AllDay:            ev.AllDay,
		ResponseRequested: kind == "request",
		UserResponse:      "none",
	}
	if !ev.Start.IsZero() {
		info.StartTime = ev.Start.UnixMilli()
	}
	if !ev.End.IsZero() {
		info.EndTime = ev.End.UnixMilli()
	}
	return info
}

func parseICalendarEvent(raw string) (imapCalendarEvent, bool) {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\r", "\n")
	var lines []string
	for _, line := range strings.Split(raw, "\n") {
		if len(lines) > 0 && (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")) {
			lines[len(lines)-1] += line[1:]
			continue
		}
		lines = append(lines, line)
	}
	var ev imapCalendarEvent
	inEvent := false
	found := false
	for _, line := range lines {
		name, value, ok := splitICALProperty(line)
		if !ok {
			continue
		}
		switch name {
		case "BEGIN":
			if strings.EqualFold(value, "VEVENT") && !found {
				inEvent = true
			}
		case "END":
			if strings.EqualFold(value, "VEVENT") && inEvent {
				found = true
				inEvent = false
			}
		case "METHOD":
			if ev.Method == "" {
				ev.Method = strings.TrimSpace(value)
			}
		}
		if !inEvent {
			continue
		}
		switch name {
		case "UID":
			ev.UID = strings.TrimSpace(value)
		case "SUMMARY":
			ev.Summary = unescapeICAL(value)
		case "LOCATION":
			ev.Location = unescapeICAL(value)
		case "ORGANIZER":
			ev.OrganizerName, ev.OrganizerEmail = parseICALAddress(line)
		case "DTSTART":
			ev.StartLine = strings.TrimRight(line, "\r")
			ev.Start, ev.AllDay = parseICALTime(line, value)
		case "DTEND":
			ev.EndLine = strings.TrimRight(line, "\r")
			ev.End, _ = parseICALTime(line, value)
		case "SEQUENCE":
			ev.Sequence = strings.TrimSpace(value)
		case "RECURRENCE-ID":
			ev.RecurrenceID = strings.TrimRight(line, "\r")
		}
	}
	if ev.UID == "" {
		return imapCalendarEvent{}, false
	}
	return ev, true
}

func splitICALProperty(line string) (name, value string, ok bool) {
	colon := strings.IndexByte(line, ':')
	if colon <= 0 {
		return "", "", false
	}
	name = line[:colon]
	if i := strings.IndexByte(name, ';'); i >= 0 {
		name = name[:i]
	}
	return strings.ToUpper(strings.TrimSpace(name)), line[colon+1:], true
}

func parseICALAddress(line string) (name, email string) {
	upper := strings.ToUpper(line)
	if i := strings.Index(upper, "CN="); i >= 0 {
		rest := line[i+3:]
		if strings.HasPrefix(rest, "\"") {
			if j := strings.Index(rest[1:], "\""); j >= 0 {
				name = unescapeICAL(rest[1 : j+1])
			}
		} else if j := strings.IndexAny(rest, ";:"); j >= 0 {
			name = unescapeICAL(rest[:j])
		}
	}
	if i := strings.Index(upper, "MAILTO:"); i >= 0 {
		email = strings.Trim(strings.TrimSpace(line[i+7:]), ">")
	}
	return name, email
}

func parseICALTime(line, value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	upperLine := strings.ToUpper(line)
	allDay := len(value) == 8 || (strings.Contains(upperLine, "VALUE=DATE") && !strings.Contains(upperLine, "VALUE=DATE-TIME"))
	var t time.Time
	var err error
	switch {
	case len(value) == 8:
		t, err = time.Parse("20060102", value)
	case strings.HasSuffix(value, "Z"):
		t, err = time.Parse("20060102T150405Z", value)
	default:
		loc := time.Local
		if tzid := parseICALParam(line, "TZID"); tzid != "" {
			if loaded, lErr := time.LoadLocation(tzid); lErr == nil {
				loc = loaded
			}
		}
		t, err = time.ParseInLocation("20060102T150405", value, loc)
	}
	if err != nil {
		return time.Time{}, allDay
	}
	return t, allDay
}

func parseICALParam(line, paramName string) string {
	colon := strings.IndexByte(line, ':')
	if colon <= 0 {
		return ""
	}
	head := line[:colon]
	prefix := strings.ToUpper(paramName) + "="
	for _, seg := range strings.Split(head, ";")[1:] {
		s := strings.TrimSpace(seg)
		if len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
			return strings.Trim(strings.TrimSpace(s[len(prefix):]), `"`)
		}
	}
	return ""
}

func sanitizeIMAPAttachmentName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	// 仅取最后一段，防止路径穿越
	name = strings.ReplaceAll(name, "\\", "/")
	if idx := strings.LastIndexByte(name, '/'); idx >= 0 {
		name = name[idx+1:]
	}
	// 移除所有控制字符与 Unicode 双向覆写符（防 RTLO 伪装扩展名）
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		if (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069) {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return ""
	}
	return name
}

func sanitizeICALSingleLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
}

func formatICALParamQuoted(s string) string {
	clean := sanitizeICALSingleLine(s)
	clean = strings.ReplaceAll(clean, `"`, "'")
	return `"` + clean + `"`
}

func unescapeICAL(s string) string {
	s = strings.ReplaceAll(s, `\n`, "\n")
	s = strings.ReplaceAll(s, `\,`, ",")
	s = strings.ReplaceAll(s, `\;`, ";")
	s = strings.ReplaceAll(s, `\\`, "\\")
	return strings.TrimSpace(s)
}

func escapeICAL(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	s = strings.ReplaceAll(s, ",", `\,`)
	s = strings.ReplaceAll(s, ";", `\;`)
	return s
}

func buildICalendarReply(ev imapCalendarEvent, fromName, fromEmail, partstat, comment string) string {
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\nPRODID:-//Aura Mail//EN\r\nVERSION:2.0\r\nMETHOD:REPLY\r\nBEGIN:VEVENT\r\n")
	fmt.Fprintf(&b, "UID:%s\r\n", sanitizeICALSingleLine(ev.UID))
	fmt.Fprintf(&b, "DTSTAMP:%s\r\n", time.Now().UTC().Format("20060102T150405Z"))
	if seq := sanitizeICALSingleLine(ev.Sequence); seq != "" {
		fmt.Fprintf(&b, "SEQUENCE:%s\r\n", seq)
	}
	if rec := sanitizeICALSingleLine(ev.RecurrenceID); rec != "" {
		b.WriteString(rec + "\r\n")
	}
	if startLine := sanitizeICALSingleLine(ev.StartLine); startLine != "" {
		b.WriteString(startLine + "\r\n")
	}
	if endLine := sanitizeICALSingleLine(ev.EndLine); endLine != "" {
		b.WriteString(endLine + "\r\n")
	}
	if ev.Summary != "" {
		fmt.Fprintf(&b, "SUMMARY:%s\r\n", escapeICAL(ev.Summary))
	}
	if orgEmail := sanitizeICALSingleLine(ev.OrganizerEmail); orgEmail != "" {
		if orgName := sanitizeICALSingleLine(ev.OrganizerName); orgName != "" {
			fmt.Fprintf(&b, "ORGANIZER;CN=%s:mailto:%s\r\n", formatICALParamQuoted(orgName), orgEmail)
		} else {
			fmt.Fprintf(&b, "ORGANIZER:mailto:%s\r\n", orgEmail)
		}
	}
	safePartstat := sanitizeICALSingleLine(partstat)
	safeFromEmail := sanitizeICALSingleLine(fromEmail)
	if safeFromName := sanitizeICALSingleLine(fromName); safeFromName != "" {
		fmt.Fprintf(&b, "ATTENDEE;PARTSTAT=%s;CN=%s:mailto:%s\r\n", safePartstat, formatICALParamQuoted(safeFromName), safeFromEmail)
	} else {
		fmt.Fprintf(&b, "ATTENDEE;PARTSTAT=%s:mailto:%s\r\n", safePartstat, safeFromEmail)
	}
	if strings.TrimSpace(comment) != "" {
		fmt.Fprintf(&b, "COMMENT:%s\r\n", escapeICAL(comment))
	}
	b.WriteString("END:VEVENT\r\nEND:VCALENDAR\r\n")
	return b.String()
}

func renameMailboxPath(path, oldBox, newBox, delim string) (string, bool) {
	if path == "" || oldBox == "" {
		return path, false
	}
	if path == oldBox {
		return newBox, true
	}
	if delim != "" && strings.HasPrefix(path, oldBox+delim) {
		return newBox + delim + path[len(oldBox+delim):], true
	}
	return path, false
}

func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]int, len(a))
	for _, item := range a {
		seen[item]++
	}
	for _, item := range b {
		seen[item]--
		if seen[item] < 0 {
			return false
		}
	}
	return true
}
