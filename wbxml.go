package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
)

// EAS WBXML Code Page 编号（遵循 Microsoft [MS-ASWBXML] 规范）。
const (
	cpAirSync         byte = 0
	cpContacts        byte = 1
	cpEmail           byte = 2
	cpMove            byte = 5
	cpFolderHierarchy byte = 7
	cpMeetingResponse byte = 8
	cpPing            byte = 13
	cpProvision       byte = 14
	cpSearch          byte = 15
	cpGAL             byte = 16
	cpAirSyncBase     byte = 17
	cpSettings        byte = 18
	cpItemOperations  byte = 20
	cpComposeMail     byte = 21
	cpEmail2          byte = 22
)

// WBXML 全局控制令牌。
const (
	wbSwitchPage byte = 0x00
	wbEnd        byte = 0x01
	wbStrI       byte = 0x03
	wbStrT       byte = 0x83
	wbOpaque     byte = 0xC3
)

// wbNode 表示 WBXML 树中的一个元素节点。
type wbNode struct {
	Page     byte
	Tag      string
	Text     string
	Opaque   []byte
	Children []*wbNode
}

func wbElem(page byte, tag string, children ...*wbNode) *wbNode {
	return &wbNode{Page: page, Tag: tag, Children: children}
}

func wbText(page byte, tag, text string) *wbNode {
	return &wbNode{Page: page, Tag: tag, Text: text}
}

func wbOpaqueNode(page byte, tag string, raw []byte) *wbNode {
	return &wbNode{Page: page, Tag: tag, Opaque: raw}
}

func (n *wbNode) child(tag string) *wbNode {
	if n == nil {
		return nil
	}
	for _, c := range n.Children {
		if c.Tag == tag {
			return c
		}
	}
	return nil
}

func (n *wbNode) children(tag string) []*wbNode {
	if n == nil {
		return nil
	}
	var out []*wbNode
	for _, c := range n.Children {
		if c.Tag == tag {
			out = append(out, c)
		}
	}
	return out
}

func (n *wbNode) childText(tag string) string {
	c := n.child(tag)
	if c == nil {
		return ""
	}
	if c.Text != "" {
		return c.Text
	}
	if len(c.Opaque) > 0 {
		return string(c.Opaque)
	}
	return ""
}

// easCodePages 定义第一阶段及后续所需的核心 EAS Code Page 映射表（[MS-ASWBXML]）。
var easCodePages = map[byte]map[byte]string{
	cpAirSync: {
		0x05: "Sync",
		0x06: "Responses",
		0x07: "Add",
		0x08: "Change",
		0x09: "Delete",
		0x0A: "Fetch",
		0x0B: "SyncKey",
		0x0C: "ClientId",
		0x0D: "ServerId",
		0x0E: "Status",
		0x0F: "Collection",
		0x10: "Class",
		0x12: "CollectionId",
		0x13: "GetChanges",
		0x14: "MoreAvailable",
		0x15: "WindowSize",
		0x16: "Commands",
		0x17: "Options",
		0x18: "FilterType",
		0x19: "Truncation",
		0x1B: "Conflict",
		0x1C: "Collections",
		0x1D: "ApplicationData",
		0x1E: "DeletesAsMoves",
		0x20: "Supported",
		0x21: "SoftDelete",
		0x22: "MIMESupport",
		0x23: "MIMETruncation",
		0x24: "Wait",
		0x25: "Limit",
		0x26: "Partial",
		0x27: "ConversationMode",
		0x28: "MaxItems",
		0x29: "HeartbeatInterval",
	},
	cpEmail: {
		0x05: "Attachment",
		0x06: "Attachments",
		0x07: "AttName",
		0x08: "AttSize",
		0x09: "Att0Id",
		0x0A: "AttMethod",
		0x0C: "Body",
		0x0D: "BodySize",
		0x0E: "BodyTruncated",
		0x0F: "DateReceived",
		0x10: "DisplayName",
		0x11: "DisplayTo",
		0x12: "Importance",
		0x13: "MessageClass",
		0x14: "Subject",
		0x15: "Read",
		0x16: "To",
		0x17: "Cc",
		0x18: "From",
		0x19: "ReplyTo",
		0x1A: "AllDayEvent",
		0x1B: "Categories",
		0x1C: "Category",
		0x1D: "StartTime",
		0x1E: "DtStamp",
		0x1F: "EndTime",
		0x20: "InstanceType",
		0x22: "Location",
		0x23: "MeetingRequest",
		0x24: "Organizer",
		0x25: "RecurrenceId",
		0x26: "Reminder",
		0x27: "ResponseRequested",
		0x28: "Recurrences",
		0x29: "Recurrence",
		0x2A: "Type",
		0x2B: "Until",
		0x2C: "Occurrences",
		0x2D: "Interval",
		0x2E: "DayOfWeek",
		0x2F: "DayOfMonth",
		0x30: "WeekOfMonth",
		0x31: "MonthOfYear",
		0x32: "Sensitivity",
		0x33: "TimeZone",
		0x34: "GlobalObjId",
		0x35: "ThreadTopic",
		0x36: "MIMEData",
		0x37: "MIMETruncated",
		0x38: "MIMESize",
		0x39: "InternetCPID",
		0x3A: "Flag",
		0x3B: "FlagStatus",
		0x3C: "ContentClass",
		0x3D: "FlagType",
		0x3E: "CompleteTime",
		0x3F: "DisallowNewTimeProposal",
	},
	cpMove: {
		0x05: "MoveItems",
		0x06: "Move",
		0x07: "SrcMsgId",
		0x08: "SrcFldId",
		0x09: "DstFldId",
		0x0A: "Response",
		0x0B: "Status",
		0x0C: "DstMsgId",
	},
	cpFolderHierarchy: {
		0x07: "DisplayName",
		0x08: "ServerId",
		0x09: "ParentId",
		0x0A: "Type",
		0x0C: "Status",
		0x0E: "Changes",
		0x0F: "Add",
		0x10: "Delete",
		0x11: "Update",
		0x12: "SyncKey",
		0x13: "FolderCreate",
		0x14: "FolderDelete",
		0x15: "FolderUpdate",
		0x16: "FolderSync",
		0x17: "Count",
	},
	cpMeetingResponse: {
		0x05: "CalendarId",
		0x06: "CollectionId",
		0x07: "MeetingResponse",
		0x08: "RequestId",
		0x09: "Request",
		0x0A: "Result",
		0x0B: "Status",
		0x0C: "UserResponse",
		0x0E: "InstanceId",
	},
	cpPing: {
		0x05: "Ping",
		0x06: "AutdState",
		0x07: "Status",
		0x08: "HeartbeatInterval",
		0x09: "Folders",
		0x0A: "Folder",
		0x0B: "Id",
		0x0C: "Class",
		0x0D: "MaxFolders",
	},
	cpProvision: {
		0x05: "Provision",
		0x06: "Policies",
		0x07: "Policy",
		0x08: "PolicyType",
		0x09: "PolicyKey",
		0x0A: "Data",
		0x0B: "Status",
		0x0C: "RemoteWipe",
		0x0D: "EASProvisionDoc",
		0x0E: "DevicePasswordEnabled",
		0x0F: "AlphanumericDevicePasswordRequired",
		0x10: "RequireStorageCardEncryption",
		0x11: "PasswordRecoveryEnabled",
		0x13: "AttachmentsEnabled",
		0x14: "MinDevicePasswordLength",
		0x15: "MaxInactivityTimeDeviceLock",
		0x16: "MaxDevicePasswordFailedAttempts",
		0x17: "MaxAttachmentSize",
		0x18: "AllowSimpleDevicePassword",
		0x19: "DevicePasswordExpiration",
		0x1A: "DevicePasswordHistory",
		0x1B: "AllowStorageCard",
		0x1C: "AllowCamera",
		0x1D: "RequireDeviceEncryption",
		0x1E: "AllowUnsignedApplications",
		0x1F: "AllowUnsignedInstallationPackages",
		0x20: "MinDevicePasswordComplexCharacters",
		0x21: "AllowWiFi",
		0x22: "AllowTextMessaging",
		0x23: "AllowPOPIMAPEmail",
		0x24: "AllowBluetooth",
		0x25: "AllowIrDA",
		0x26: "RequireManualSyncWhenRoaming",
		0x27: "AllowDesktopSync",
		0x28: "MaxCalendarAgeFilter",
		0x29: "AllowHTMLEmail",
		0x2A: "MaxEmailAgeFilter",
		0x2B: "MaxEmailBodyTruncationSize",
		0x2C: "MaxEmailHTMLBodyTruncationSize",
		0x2D: "RequireSignedSMIMEMessages",
		0x2E: "RequireEncryptedSMIMEMessages",
		0x2F: "RequireSignedSMIMEAlgorithm",
		0x30: "RequireEncryptionSMIMEAlgorithm",
		0x31: "AllowSMIMEEncryptionAlgorithmNegotiation",
		0x32: "AllowSMIMESoftCerts",
		0x33: "AllowBrowser",
		0x34: "AllowConsumerEmail",
		0x35: "AllowRemoteDesktop",
		0x36: "AllowInternetSharing",
		0x37: "UnapprovedInROMApplicationList",
		0x38: "ApplicationName",
		0x39: "ApprovedApplicationList",
		0x3A: "Hash",
		0x3B: "AccountOnlyRemoteWipe",
	},
	cpSearch: {
		0x05: "Search",
		0x07: "Store",
		0x08: "Name",
		0x09: "Query",
		0x0A: "Options",
		0x0B: "Range",
		0x0C: "Status",
		0x0D: "Response",
		0x0E: "Result",
		0x0F: "Properties",
		0x10: "Total",
		0x11: "EqualTo",
		0x12: "Value",
		0x13: "And",
		0x14: "Or",
		0x15: "FreeText",
		0x17: "DeepTraversal",
		0x18: "LongId",
		0x19: "RebuildResults",
		0x1A: "LessThan",
		0x1B: "GreaterThan",
		0x1E: "UserName",
		0x1F: "Password",
		0x20: "ConversationId",
		0x21: "Picture",
		0x22: "MaxSize",
		0x23: "MaxPictures",
	},
	cpGAL: {
		0x05: "DisplayName",
		0x06: "Phone",
		0x07: "Office",
		0x08: "Title",
		0x09: "Company",
		0x0A: "Alias",
		0x0B: "FirstName",
		0x0C: "LastName",
		0x0D: "HomePhone",
		0x0E: "MobilePhone",
		0x0F: "EmailAddress",
		0x10: "Picture",
		0x11: "Status",
		0x12: "Data",
	},
	cpAirSyncBase: {
		0x05: "BodyPreference",
		0x06: "Type",
		0x07: "TruncationSize",
		0x08: "AllOrNothing",
		0x0A: "Body",
		0x0B: "Data",
		0x0C: "EstimatedDataSize",
		0x0D: "Truncated",
		0x0E: "Attachments",
		0x0F: "Attachment",
		0x10: "DisplayName",
		0x11: "FileReference",
		0x12: "Method",
		0x13: "ContentId",
		0x14: "ContentLocation",
		0x15: "IsInline",
		0x16: "NativeBodyType",
		0x17: "ContentType",
		0x18: "Preview",
		0x19: "BodyPartPreference",
		0x1A: "BodyPart",
		0x1B: "Status",
	},
	cpSettings: {
		0x05: "Settings",
		0x06: "Status",
		0x07: "Get",
		0x08: "Set",
		0x09: "Oof",
		0x0A: "OofState",
		0x0B: "StartTime",
		0x0C: "EndTime",
		0x0D: "OofMessage",
		0x0E: "AppliesToInternal",
		0x0F: "AppliesToExternalKnown",
		0x10: "AppliesToExternalUnknown",
		0x11: "Enabled",
		0x12: "ReplyMessage",
		0x13: "BodyType",
		0x16: "DeviceInformation",
		0x17: "Model",
		0x18: "IMEI",
		0x19: "FriendlyName",
		0x1A: "OS",
		0x1B: "OSLanguage",
		0x1C: "PhoneNumber",
		0x1D: "UserInformation",
		0x1E: "EmailAddresses",
		0x1F: "SMTPAddress",
		0x20: "UserAgent",
		0x21: "EnableOutboundSMS",
		0x22: "MobileOperator",
		0x23: "PrimarySmtpAddress",
		0x24: "Accounts",
		0x25: "Account",
		0x26: "AccountId",
		0x27: "AccountName",
		0x28: "UserDisplayName",
		0x29: "SendDisabled",
		0x2B: "DefaultOutboundAccount",
		0x2C: "RightsManagementInformation",
	},
	cpItemOperations: {
		0x05: "ItemOperations",
		0x06: "Fetch",
		0x07: "Store",
		0x08: "Options",
		0x09: "Range",
		0x0A: "Total",
		0x0B: "Properties",
		0x0C: "Data",
		0x0D: "Status",
		0x0E: "Response",
		0x0F: "Version",
		0x10: "Schema",
		0x11: "Part",
		0x12: "EmptyFolderContents",
		0x13: "DeleteSubFolders",
		0x14: "UserName",
		0x15: "Password",
		0x16: "Move",
		0x17: "DstFldId",
		0x18: "ConversationId",
		0x19: "MoveAlways",
	},
	cpComposeMail: {
		0x05: "SendMail",
		0x06: "SmartForward",
		0x07: "SmartReply",
		0x08: "SaveInSentItems",
		0x09: "ReplaceMime",
		0x0B: "Source",
		0x0C: "FolderId",
		0x0D: "ItemId",
		0x0E: "LongId",
		0x0F: "InstanceId",
		0x10: "Mime",
		0x11: "ClientId",
		0x12: "Status",
		0x13: "AccountId",
	},
	cpEmail2: {
		0x05: "UmCallerID",
		0x06: "UmUserNotes",
		0x07: "UmAttDuration",
		0x08: "UmAttOrder",
		0x09: "ConversationId",
		0x0A: "ConversationIndex",
		0x0B: "LastVerbExecuted",
		0x0C: "LastVerbExecutionTime",
		0x0D: "ReceivedAsBcc",
		0x0E: "Sender",
		0x0F: "CalendarType",
		0x10: "IsLeapMonth",
		0x11: "AccountId",
		0x12: "FirstDayOfWeek",
		0x13: "MeetingMessageType",
	},
}

var easTagToToken map[byte]map[string]byte

func init() {
	easTagToToken = make(map[byte]map[string]byte, len(easCodePages))
	for page, tbl := range easCodePages {
		rev := make(map[string]byte, len(tbl))
		for tok, name := range tbl {
			rev[name] = tok
		}
		easTagToToken[page] = rev
	}
}

func wbWriteMBInt(buf *bytes.Buffer, v int) {
	if v == 0 {
		buf.WriteByte(0)
		return
	}
	var tmp [8]byte
	n := 0
	for v > 0 {
		tmp[n] = byte(v & 0x7F)
		v >>= 7
		n++
	}
	for i := n - 1; i >= 0; i-- {
		b := tmp[i]
		if i > 0 {
			b |= 0x80
		}
		buf.WriteByte(b)
	}
}

func wbReadMBInt(r *bytes.Reader) (int, error) {
	val := 0
	for i := 0; i < 5; i++ {
		b, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		val = (val << 7) | int(b&0x7F)
		if b&0x80 == 0 {
			return val, nil
		}
	}
	return 0, errors.New("WBXML 多字节整数溢出")
}

// wbxmlEncode 将 wbNode 树编码为标准 WBXML 1.3 二进制报文。
func wbxmlEncode(root *wbNode) ([]byte, error) {
	if root == nil {
		return nil, errors.New("WBXML 根节点不能为空")
	}
	var buf bytes.Buffer
	// Version 1.3 (0x03), Unknown Public ID (0x01), UTF-8 (0x6A), String Table Len = 0 (0x00)
	buf.Write([]byte{0x03, 0x01, 0x6A, 0x00})

	curPage := byte(0)
	var encodeNode func(n *wbNode) error
	encodeNode = func(n *wbNode) error {
		if n == nil {
			return nil
		}
		if n.Page != curPage {
			buf.WriteByte(wbSwitchPage)
			buf.WriteByte(n.Page)
			curPage = n.Page
		}
		tokMap, ok := easTagToToken[n.Page]
		if !ok {
			return fmt.Errorf("未知 WBXML Code Page：%d", n.Page)
		}
		tok, ok := tokMap[n.Tag]
		if !ok {
			return fmt.Errorf("Code Page %d 中未知标签：%s", n.Page, n.Tag)
		}
		hasContent := len(n.Children) > 0 || n.Text != "" || len(n.Opaque) > 0
		if hasContent {
			buf.WriteByte(tok | 0x40)
			if n.Text != "" {
				buf.WriteByte(wbStrI)
				buf.WriteString(n.Text)
				buf.WriteByte(0x00)
			}
			if len(n.Opaque) > 0 {
				buf.WriteByte(wbOpaque)
				wbWriteMBInt(&buf, len(n.Opaque))
				buf.Write(n.Opaque)
			}
			for _, child := range n.Children {
				if err := encodeNode(child); err != nil {
					return err
				}
			}
			buf.WriteByte(wbEnd)
		} else {
			buf.WriteByte(tok)
		}
		return nil
	}

	if err := encodeNode(root); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// wbxmlDecode 将 Exchange ActiveSync 返回的 WBXML 1.3 字节流解码为 wbNode 树。
func wbxmlDecode(data []byte) (*wbNode, error) {
	if len(data) == 0 {
		return nil, nil
	}
	r := bytes.NewReader(data)
	// Version
	if _, err := r.ReadByte(); err != nil {
		return nil, fmt.Errorf("读取 WBXML 版本失败：%w", err)
	}
	// Public ID（若为 0 则后跟字符串表索引）
	pubID, err := wbReadMBInt(r)
	if err != nil {
		return nil, fmt.Errorf("读取 WBXML PublicID 失败：%w", err)
	}
	if pubID == 0 {
		if _, err := wbReadMBInt(r); err != nil {
			return nil, err
		}
	}
	// Charset
	if _, err := wbReadMBInt(r); err != nil {
		return nil, fmt.Errorf("读取 WBXML 字符集失败：%w", err)
	}
	// String Table
	strTblLen, err := wbReadMBInt(r)
	if err != nil {
		return nil, fmt.Errorf("读取 WBXML 字符串表长度失败：%w", err)
	}
	var strTbl []byte
	if strTblLen > 0 {
		strTbl = make([]byte, strTblLen)
		if _, err := io.ReadFull(r, strTbl); err != nil {
			return nil, fmt.Errorf("读取 WBXML 字符串表失败：%w", err)
		}
	}

	readCStr := func() (string, error) {
		var b bytes.Buffer
		for {
			c, err := r.ReadByte()
			if err != nil {
				return "", err
			}
			if c == 0x00 {
				break
			}
			b.WriteByte(c)
		}
		return b.String(), nil
	}

	curPage := byte(0)
	var stack []*wbNode
	var root *wbNode

	for {
		b, err := r.ReadByte()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}

		switch b {
		case wbSwitchPage:
			p, err := r.ReadByte()
			if err != nil {
				return nil, err
			}
			curPage = p
		case wbEnd:
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		case wbStrI:
			txt, err := readCStr()
			if err != nil {
				return nil, err
			}
			if len(stack) > 0 {
				cur := stack[len(stack)-1]
				cur.Text += txt
			}
		case wbStrT:
			idx, err := wbReadMBInt(r)
			if err != nil {
				return nil, err
			}
			if idx >= 0 && idx < len(strTbl) && len(stack) > 0 {
				end := bytes.IndexByte(strTbl[idx:], 0x00)
				if end < 0 {
					end = len(strTbl) - idx
				}
				stack[len(stack)-1].Text += string(strTbl[idx : idx+end])
			}
		case wbOpaque:
			n, err := wbReadMBInt(r)
			if err != nil {
				return nil, err
			}
			raw := make([]byte, n)
			if _, err := io.ReadFull(r, raw); err != nil {
				return nil, err
			}
			if len(stack) > 0 {
				stack[len(stack)-1].Opaque = append(stack[len(stack)-1].Opaque, raw...)
			}
		default:
			hasAttrs := (b & 0x80) != 0
			hasContent := (b & 0x40) != 0
			tok := b & 0x3F

			tagName := fmt.Sprintf("Unknown_p%d_0x%02X", curPage, tok)
			if tbl, ok := easCodePages[curPage]; ok {
				if name, exists := tbl[tok]; exists {
					tagName = name
				}
			}

			if hasAttrs {
				// EAS 规范中极少出现属性，安全跳过直至属性列表 END
				for {
					ab, aErr := r.ReadByte()
					if aErr != nil || ab == wbEnd {
						break
					}
					if ab == wbStrI {
						_, _ = readCStr()
					} else if ab == wbSwitchPage {
						_, _ = r.ReadByte()
					}
				}
			}

			node := &wbNode{Page: curPage, Tag: tagName}
			if len(stack) == 0 {
				root = node
			} else {
				parent := stack[len(stack)-1]
				parent.Children = append(parent.Children, node)
			}
			if hasContent {
				stack = append(stack, node)
			}
		}
	}

	return root, nil
}

// formatWBTree 便于调试打印 WBXML 树摘要（不包含大块正文）。
func formatWBTree(n *wbNode, depth int) string {
	if n == nil {
		return ""
	}
	var sb strings.Builder
	indent := strings.Repeat("  ", depth)
	sb.WriteString(indent)
	sb.WriteString("<")
	sb.WriteString(n.Tag)
	sb.WriteString(">")
	if n.Text != "" {
		t := n.Text
		if len(t) > 80 {
			t = t[:80] + "..."
		}
		sb.WriteString(t)
	}
	if len(n.Children) > 0 {
		sb.WriteString("\n")
		for _, c := range n.Children {
			sb.WriteString(formatWBTree(c, depth+1))
		}
		sb.WriteString(indent)
	}
	sb.WriteString("</")
	sb.WriteString(n.Tag)
	sb.WriteString(">\n")
	return sb.String()
}
