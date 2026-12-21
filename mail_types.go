package main

// MailProviderType 表示支持的邮件协议类型。
type MailProviderType string

const (
	ProviderExchangeGraph MailProviderType = "exchange-graph"
	ProviderExchangeEWS   MailProviderType = "exchange-ews"
	ProviderExchangeEAS   MailProviderType = "exchange-eas"
	ProviderIMAP          MailProviderType = "imap" // 通用 IMAP 收信 + SMTP 发信
)

// EWSAuthType 表示自建 Exchange EWS 支持的认证方式。
type EWSAuthType string

const (
	EWSAuthNTLM   EWSAuthType = "ntlm"
	EWSAuthBasic  EWSAuthType = "basic"
	EWSAuthBearer EWSAuthType = "bearer"
)

// Account 是前端可见的邮箱账号配置，严禁包含任何密码、Token 或密钥。
type Account struct {
	ID                  string           `json:"id"`
	Label               string           `json:"label"`
	Email               string           `json:"email"`
	DisplayName         string           `json:"displayName"`
	Signature           string           `json:"signature,omitempty"`
	Provider            MailProviderType `json:"provider"`
	Endpoint            string           `json:"endpoint"`
	EASFallbackEndpoint string           `json:"easFallbackEndpoint,omitempty"` // 外网免 VPN 备用 ActiveSync 地址（如 mail.example.com）
	ActiveTransport     string           `json:"activeTransport,omitempty"`     // 运行时当前通道："ews" | "eas"（不持久化）
	SMTPEndpoint        string           `json:"smtpEndpoint,omitempty"`        // IMAP 账号的发信服务器（如 smtps://smtp.example.com:465）
	TenantID            string           `json:"tenantId,omitempty"`
	ClientID            string           `json:"clientId,omitempty"`
	AuthMode            string           `json:"authMode"` // oauth | token | ntlm | basic | bearer | eas-basic | password
	Username            string           `json:"username,omitempty"`
	ColorDot            string           `json:"colorDot"`
	SyncWindowDays      int              `json:"syncWindowDays"`
	MaxBodyCacheMB      int              `json:"maxBodyCacheMB"`
	ReadOnlyMode        bool             `json:"readOnlyMode"`
	Paused              bool             `json:"paused"`
	MCPAccessible       bool             `json:"mcpAccessible"`
	SyncStatus          string           `json:"syncStatus"` // idle | syncing | error
	LastSyncAt          int64            `json:"lastSyncAt"`
	LastSyncError       string           `json:"lastSyncError,omitempty"`
	CreatedAt           int64            `json:"createdAt"`
}

// Folder 是 L0 目录层信息。
type Folder struct {
	ID               string `json:"id"`
	AccountID        string `json:"accountId"`
	RemoteID         string `json:"remoteId"`
	EASRemoteID      string `json:"easRemoteId,omitempty"`
	EASSyncKey       string `json:"-"` // 最近一次已完成 EAS Sync 的有效 SyncKey（供状态回写复用，不暴露给前端契约）
	ParentRemoteID   string `json:"parentRemoteId,omitempty"`
	DisplayName      string `json:"displayName"`
	FolderType       string `json:"folderType"` // inbox | sent | drafts | archive | junk | deleted | custom
	UnreadCount      int    `json:"unreadCount"`
	TotalCount       int    `json:"totalCount"`
	ChildFolderCount int    `json:"childFolderCount"`
	NextCursor       string `json:"nextCursor,omitempty"`
	HasMore          bool   `json:"hasMore"`
}

// EmailAddress 表示结构化的发件人或收件人地址。
type EmailAddress struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// MessageSummary 是 L1 滑动窗口元数据，不包含大体积正文与附件字节流。
type MessageSummary struct {
	ID                string         `json:"id"`
	AccountID         string         `json:"accountId"`
	FolderID          string         `json:"folderId"`
	RemoteID          string         `json:"remoteId"`
	EASRemoteID       string         `json:"easRemoteId,omitempty"`
	ConversationID    string         `json:"conversationId,omitempty"`
	ConversationGUID  string         `json:"conversationGuid,omitempty"`
	InternetMessageID string         `json:"internetMessageId,omitempty"`
	Subject           string         `json:"subject"`
	SenderName        string         `json:"senderName"`
	SenderEmail       string         `json:"senderEmail"`
	To                []EmailAddress `json:"to"`
	Cc                []EmailAddress `json:"cc,omitempty"`
	ReceivedAt        int64          `json:"receivedAt"`
	BodyPreview       string         `json:"bodyPreview"`
	IsRead            bool           `json:"isRead"`
	ReadStateRevision int64          `json:"readStateRevision"`
	HasAttachments    bool           `json:"hasAttachments"`
	LocalStarred      bool           `json:"localStarred"`
	FlagStatus        string         `json:"flagStatus,omitempty"` // flagged | complete | ""
	Importance        string         `json:"importance,omitempty"` // high | normal | low
	LastVerb          string         `json:"lastVerb,omitempty"`   // replied | replied_all | forwarded
	Categories        []string       `json:"categories,omitempty"` // Exchange 颜色分类标签名
	Meeting           *MeetingInfo   `json:"meeting,omitempty"`    // 结构化会议邀请信息
	AI                *MessageAIMeta `json:"ai,omitempty"`         // 双层 AI 决策分类与摘要元数据
	LocalArchived     bool           `json:"localArchived"`
	LocalSnoozedUntil string         `json:"localSnoozedUntil,omitempty"`
	BodyCached        bool           `json:"bodyCached"`
	Source            string         `json:"source,omitempty"` // local | remote-search
	// HasEASIdentity 表示该本地行当前带有外网 EAS 身份（eas_remote_id 非空），仅内部同步逻辑使用，不暴露给前端。
	HasEASIdentity bool `json:"-"`
	// searchDistinguishedFolder 只在服务端标记 EWS 检索命中来自哪个 DistinguishedFolderId。
	// 不序列化，也不占用 FolderID；FolderID 为空仍表示没有可借用的本地文件夹。
	searchDistinguishedFolder string
	readSampleNS              int64 // 远端读取请求发起时间，用于拒绝写回前的旧读态
}

// CategoryPreset 表示 Exchange 分类标签预设（含从 EWS CategoryList 同步的语义色）。
type CategoryPreset struct {
	Name  string `json:"name"`
	Color string `json:"color"` // red | orange | amber | green | teal | blue | purple | pink | slate
}

// MeetingInfo 保存从 Exchange 会议邀请邮件解析出的结构化日程信息。
type MeetingInfo struct {
	MessageType       string `json:"messageType"` // request | cancellation | response | update
	StartTime         int64  `json:"startTime"`
	EndTime           int64  `json:"endTime"`
	Location          string `json:"location,omitempty"`
	OrganizerName     string `json:"organizerName,omitempty"`
	OrganizerEmail    string `json:"organizerEmail,omitempty"`
	AllDay            bool   `json:"allDay,omitempty"`
	ResponseRequested bool   `json:"responseRequested,omitempty"`
	UserResponse      string `json:"userResponse,omitempty"` // accepted | tentative | declined | none
}

// RespondMeetingInput 用于对会议邀请邮件执行接受、暂定或谢绝（同步至 Exchange 日历）。
type RespondMeetingInput struct {
	MessageID string `json:"messageId"`
	Response  string `json:"response"` // accept | tentative | decline
	Comment   string `json:"comment,omitempty"`
}

// AttachmentMeta 是 L3 附件元信息，仅在用户主动打开/下载时落盘。
type AttachmentMeta struct {
	ID              string `json:"id"`
	MessageID       string `json:"messageId"`
	RemoteID        string `json:"remoteId"`
	Name            string `json:"name"`
	ContentType     string `json:"contentType"`
	SizeBytes       int64  `json:"sizeBytes"`
	IsInline        bool   `json:"isInline"`
	ContentID       string `json:"contentId,omitempty"`
	ContentLocation string `json:"contentLocation,omitempty"`
	Downloaded      bool   `json:"downloaded"`
	LocalPath       string `json:"localPath,omitempty"`
}

// MessageDetail 是 L2 按需拉取后的完整邮件视图。
type MessageDetail struct {
	MessageSummary
	RecipientWarning  string           `json:"recipientWarning,omitempty"`
	SyncedSiblingIDs  []string         `json:"syncedSiblingIds,omitempty"`
	BodyType          string           `json:"bodyType"` // html | text
	BodyHTML          string           `json:"bodyHtml,omitempty"`
	BodyText          string           `json:"bodyText,omitempty"`
	Attachments       []AttachmentMeta `json:"attachments"`
	Bcc               []EmailAddress   `json:"bcc,omitempty"`
	ThreadMessages    []MessageSummary `json:"threadMessages,omitempty"`
	FetchedFromRemote bool             `json:"fetchedFromRemote"`
}

// MessageLocation 描述一封邮件及其所在文件夹，供点击新邮件通知后定位目标邮件。
type MessageLocation struct {
	Message MessageSummary `json:"message"`
	Folder  Folder         `json:"folder"`
}

// SyncSettings 控制后台自动增量轮询与新邮件系统通知。
type SyncSettings struct {
	AutoSyncMinutes     int  `json:"autoSyncMinutes"` // 0 表示关闭，默认 3 分钟
	EnableNotifications bool `json:"enableNotifications"`
}

// MenuBarSettings 控制 macOS 顶部菜单栏图标、数字徽标与后台常驻行为。
type MenuBarSettings struct {
	Enabled            bool   `json:"enabled"`
	BadgeMode          string `json:"badgeMode"`          // action | unread | none
	CloseToMenuBar     bool   `json:"closeToMenuBar"`     // 关闭主窗口时是否隐藏到菜单栏常驻
	AutoOverviewOnSync bool   `json:"autoOverviewOnSync"` // 新邮件变化时是否自动节流刷新 AI 概览
	OpenAtLogin        bool   `json:"openAtLogin"`        // 是否开机自动启动
}

// MenuBarActionItem 表示菜单栏面板中的一条「下一步行动建议」。
type MenuBarActionItem struct {
	ID              string   `json:"id"`
	MessageID       string   `json:"messageId,omitempty"`
	AccountID       string   `json:"accountId,omitempty"`
	ActionType      string   `json:"actionType"` // reply | review | followup | archive_noise
	Title           string   `json:"title"`
	Reason          string   `json:"reason"`
	SenderName      string   `json:"senderName,omitempty"`
	Priority        string   `json:"priority"` // high | medium | low
	WaitingHours    int      `json:"waitingHours,omitempty"`
	SuggestedAction string   `json:"suggestedAction"`
	NoiseMessageIDs []string `json:"noiseMessageIds,omitempty"`
}

// MenuBarOverview 表示经指纹缓存的 AI 宏观概览（或本地规则降级概览）。
type MenuBarOverview struct {
	Headline    string              `json:"headline"`
	Bullets     []string            `json:"bullets"`
	NextActions []MenuBarActionItem `json:"nextActions"`
	Source      string              `json:"source"` // ai | fallback | empty
	Fingerprint string              `json:"fingerprint"`
	GeneratedAt int64               `json:"generatedAt"`
	Stale       bool                `json:"stale"`
}

// MenuBarSnapshot 汇总菜单栏面板所需的瞬时快照（0ms 纯本地组装，绝不同步请求网络）。
type MenuBarSnapshot struct {
	UnreadCount     int                 `json:"unreadCount"`
	ActionCount     int                 `json:"actionCount"`
	WaitingCount    int                 `json:"waitingCount"`
	NoiseCount      int                 `json:"noiseCount"`
	UnanalyzedCount int                 `json:"unanalyzedCount"`
	AccountCount    int                 `json:"accountCount"`
	LastSyncAt      int64               `json:"lastSyncAt"`
	AIEnabled       bool                `json:"aiEnabled"`
	LLMConfigured   bool                `json:"llmConfigured"`
	AIUnavailable   *AIUnavailableState `json:"aiUnavailable,omitempty"`
	BadgeMode       string              `json:"badgeMode"`
	Overview        MenuBarOverview     `json:"overview"`
	GeneratedAt     int64               `json:"generatedAt"`
}

// MainWindowCommandPayload 描述菜单栏面板向主窗口派发的唤醒与导航指令。
type MainWindowCommandPayload struct {
	Action    string `json:"action"` // focus-today | open-message | reply-message | followup-message | compose | open-settings
	MessageID string `json:"messageId,omitempty"`
}

// ContactSuggestion 表示收件人自动补全候选联系人（合并本地往来记录与服务器通讯录）。
type ContactSuggestion struct {
	Name      string `json:"name"`
	Email     string `json:"email"`
	Source    string `json:"source"` // local | directory | personal
	Frequency int    `json:"frequency"`
}

// ContactProfile 保存从 Exchange 通讯录（GAL / EWS / Graph）同步并缓存到本地的同事头像与组织名片信息。
type ContactProfile struct {
	Email         string `json:"email"`
	DisplayName   string `json:"displayName,omitempty"`
	Title         string `json:"title,omitempty"`
	Department    string `json:"department,omitempty"`
	Company       string `json:"company,omitempty"`
	Office        string `json:"office,omitempty"`
	Phone         string `json:"phone,omitempty"`
	MobilePhone   string `json:"mobilePhone,omitempty"`
	AvatarDataURL string `json:"avatarDataUrl,omitempty"`
	HasPhoto      bool   `json:"hasPhoto"`
	UpdatedAt     int64  `json:"updatedAt"`
}

// DraftAttachmentRef 记录续写服务器草稿时保留的附件引用；发送时按需从原草稿附件拉取字节，避免草稿丢失附件。
type DraftAttachmentRef struct {
	Name        string `json:"name"`
	ContentType string `json:"contentType,omitempty"`
	SizeBytes   int64  `json:"sizeBytes,omitempty"`
	MessageID   string `json:"messageId,omitempty"` // 原服务器草稿对应的本地消息 ID
	RemoteID    string `json:"remoteId,omitempty"`  // 原草稿附件的远端 ID（Graph attachment id / EWS AttachmentId）
}

// LocalDraft 是保存在本地 SQLite 的草稿（可选同步至服务器草稿箱），绝不自动外发。
type LocalDraft struct {
	ID               string               `json:"id"`
	AccountID        string               `json:"accountId"`
	ReplyToMessageID string               `json:"replyToMessageId,omitempty"`
	To               string               `json:"to"`
	Cc               string               `json:"cc,omitempty"`
	Bcc              string               `json:"bcc,omitempty"`
	Subject          string               `json:"subject"`
	Body             string               `json:"body"`
	RemoteID         string               `json:"remoteId,omitempty"`
	SyncedToServer   bool                 `json:"syncedToServer"`
	Source           string               `json:"source,omitempty"`      // user | mcp-agent
	SourceAgent      string               `json:"sourceAgent,omitempty"` // 写入草稿的本机 Agent 名称
	UpdatedAt        int64                `json:"updatedAt"`
	Attachments      []DraftAttachmentRef `json:"attachments,omitempty"`
}

// MessageListQuery 控制本地 SQLite 列表过滤条件。
type MessageListQuery struct {
	AccountID string `json:"accountId"` // 空或 "all" 表示聚合全部账号
	FolderID  string `json:"folderId,omitempty"`
	View      string `json:"view"` // inbox | unread | starred | snoozed | archived | folder
	Limit     int    `json:"limit,omitempty"`
	Offset    int    `json:"offset,omitempty"`
}

// SearchRequest 控制双轨搜索（本地 FTS5 + 服务端历史全量检索）。
type SearchRequest struct {
	AccountID     string `json:"accountId"`
	Query         string `json:"query"`
	IncludeRemote bool   `json:"includeRemote"`
	Limit         int    `json:"limit,omitempty"`
}

// SearchResult 返回本地毫秒级命中与服务端历史检索结果。
type SearchResult struct {
	Query          string           `json:"query"`
	LocalMatches   []MessageSummary `json:"localMatches"`
	RemoteMatches  []MessageSummary `json:"remoteMatches"`
	RemoteSearched bool             `json:"remoteSearched"`
	RemoteError    string           `json:"remoteError,omitempty"`
}

// CacheStats 汇总本地四层按需缓存的磁盘与条目占用。
type CacheStats struct {
	AccountCount          int   `json:"accountCount"`
	FolderCount           int   `json:"folderCount"`
	MetadataCount         int   `json:"metadataCount"`
	BodyCachedCount       int   `json:"bodyCachedCount"`
	BodyCacheBytes        int64 `json:"bodyCacheBytes"`
	AttachmentCachedCount int   `json:"attachmentCachedCount"`
	AttachmentCacheBytes  int64 `json:"attachmentCacheBytes"`
	DefaultSyncWindowDays int   `json:"defaultSyncWindowDays"`
	DefaultMaxBodyCacheMB int   `json:"defaultMaxBodyCacheMB"`
}

// SyncResult 是单次只读同步的汇总结果。
type SyncResult struct {
	AccountID    string `json:"accountId"`
	FolderCount  int    `json:"folderCount"`
	SyncedCount  int    `json:"syncedCount"`
	HasMoreOlder bool   `json:"hasMoreOlder"`
	Message      string `json:"message"`
}

// SyncProgressEvent 用于通过 MyGo Event 向前端推送同步进度。
type SyncProgressEvent struct {
	AccountID string `json:"accountId"`
	Stage     string `json:"stage"` // connecting | folders | messages | done | error
	Message   string `json:"message"`
}

// GraphOAuthLoginInput 用于 Microsoft 365 / 个人 Outlook.com 的浏览器 OAuth 2.0 PKCE 登录。
type GraphOAuthLoginInput struct {
	Label          string `json:"label"`
	DisplayName    string `json:"displayName,omitempty"`
	TenantID       string `json:"tenantId"` // 默认 "common"（兼容个人 Outlook 与组织账号）
	ClientID       string `json:"clientId"`
	Endpoint       string `json:"endpoint"` // 默认 "https://graph.microsoft.com/v1.0"
	SyncWindowDays int    `json:"syncWindowDays"`
	MaxBodyCacheMB int    `json:"maxBodyCacheMB"`
}

// GraphTokenConnectInput 用于粘贴临时 Graph Access Token 的快速接入。
type GraphTokenConnectInput struct {
	Label          string `json:"label"`
	DisplayName    string `json:"displayName,omitempty"`
	Endpoint       string `json:"endpoint"`
	Mailbox        string `json:"mailbox"`
	AccessToken    string `json:"accessToken"`
	SyncWindowDays int    `json:"syncWindowDays"`
	MaxBodyCacheMB int    `json:"maxBodyCacheMB"`
}

// EWSConnectInput 用于公司自建 Exchange Server (EWS) 接入。
type EWSConnectInput struct {
	Label          string      `json:"label"`
	DisplayName    string      `json:"displayName,omitempty"`
	Endpoint       string      `json:"endpoint"`
	Email          string      `json:"email"`
	Username       string      `json:"username"`
	Password       string      `json:"password"`
	AuthType       EWSAuthType `json:"authType"`
	SyncWindowDays int         `json:"syncWindowDays"`
	MaxBodyCacheMB int         `json:"maxBodyCacheMB"`
}

// EASConnectInput 用于免 VPN 外网 Exchange ActiveSync (EAS) 接入（模拟 iPadOS 原生 Mail 客户端）。
type EASConnectInput struct {
	Label          string `json:"label"`
	DisplayName    string `json:"displayName,omitempty"`
	Endpoint       string `json:"endpoint"` // 如 mail.example.com
	Email          string `json:"email"`
	Username       string `json:"username"`
	Password       string `json:"password"`
	SyncWindowDays int    `json:"syncWindowDays"`
	MaxBodyCacheMB int    `json:"maxBodyCacheMB"`
}

// IMAPConnectInput 用于接入通用 IMAP 收信 + SMTP 发信邮箱（密码或应用专用密码 / 授权码）。
// 服务器地址可写 host、host:port 或带协议头（imaps:// imap:// smtps:// smtp://）；
// 不带协议头时按端口推断：993/465 走隐式 TLS，143/587 走 STARTTLS，一律拒绝明文认证。
type IMAPConnectInput struct {
	Label          string `json:"label"`
	DisplayName    string `json:"displayName,omitempty"`
	Email          string `json:"email"`
	Username       string `json:"username"`
	Password       string `json:"password"`
	IMAPServer     string `json:"imapServer"` // 如 imap.example.com:993
	SMTPServer     string `json:"smtpServer"` // 如 smtp.example.com:465
	SyncWindowDays int    `json:"syncWindowDays"`
	MaxBodyCacheMB int    `json:"maxBodyCacheMB"`
}

// IMAPOAuthLoginInput 用浏览器 OAuth 接入 Gmail 或 Outlook 的 IMAP / SMTP（XOAUTH2）。
// 需要用户自己的公开客户端 Client ID，本应用不内置第三方密钥。
type IMAPOAuthLoginInput struct {
	Label          string `json:"label"`
	DisplayName    string `json:"displayName,omitempty"`
	Email          string `json:"email,omitempty"`
	Provider       string `json:"provider"` // gmail | microsoft
	ClientID       string `json:"clientId"`
	ClientSecret   string `json:"clientSecret,omitempty"` // 仅 Gmail 桌面应用需要，只进钥匙串
	TenantID       string `json:"tenantId,omitempty"`
	IMAPServer     string `json:"imapServer,omitempty"`
	SMTPServer     string `json:"smtpServer,omitempty"`
	SyncWindowDays int    `json:"syncWindowDays"`
	MaxBodyCacheMB int    `json:"maxBodyCacheMB"`
}

// ConfigureEASFallbackInput 用于为已有自建 Exchange EWS 账号绑定外网免 VPN ActiveSync 备用通道。
type ConfigureEASFallbackInput struct {
	AccountID   string `json:"accountId"`
	EASEndpoint string `json:"easEndpoint"` // 如 mail.example.com
}

// UpdateSyncPolicyInput 用于更新账号的滑动同步时间窗与正文 LRU 缓存上限。
type UpdateSyncPolicyInput struct {
	AccountID      string `json:"accountId"`
	SyncWindowDays int    `json:"syncWindowDays"`
	MaxBodyCacheMB int    `json:"maxBodyCacheMB"`
}

// UpdateAccountProfileInput 用于修改账号别名、发件人展示姓名、邮件签名及只读保护开关。
type UpdateAccountProfileInput struct {
	AccountID    string `json:"accountId"`
	Label        string `json:"label"`
	DisplayName  string `json:"displayName"`
	Signature    string `json:"signature"`
	ReadOnlyMode bool   `json:"readOnlyMode"`
}

// OutgoingAttachment 表示待发送邮件关联的本地附件元信息。
type OutgoingAttachment struct {
	Path        string `json:"path"`
	Name        string `json:"name"`
	SizeBytes   int64  `json:"sizeBytes"`
	ContentType string `json:"contentType"`
}

// InlineAttachmentInput 表示正文 HTML 中通过 cid: 引用的内联图片附件。
type InlineAttachmentInput struct {
	ContentID   string `json:"contentId"`
	Path        string `json:"path"`
	Name        string `json:"name"`
	ContentType string `json:"contentType"`
}

// UpdateAccountCredentialInput 用于更新账号在 macOS 钥匙串中的 Token 或密码（无需删号重加）。
type UpdateAccountCredentialInput struct {
	AccountID   string `json:"accountId"`
	AccessToken string `json:"accessToken,omitempty"`
	Password    string `json:"password,omitempty"`
}

// SendMailInput 用于发送新邮件（显式人工触发）。
type SendMailInput struct {
	AccountID         string                  `json:"accountId"`
	To                []string                `json:"to"`
	Cc                []string                `json:"cc,omitempty"`
	Bcc               []string                `json:"bcc,omitempty"`
	Subject           string                  `json:"subject"`
	Body              string                  `json:"body"`
	BodyHTML          string                  `json:"bodyHtml,omitempty"`
	Importance        string                  `json:"importance,omitempty"` // high | normal | low
	AttachmentPaths   []string                `json:"attachmentPaths,omitempty"`
	InlineAttachments []InlineAttachmentInput `json:"inlineAttachments,omitempty"`
	DraftID           string                  `json:"draftId,omitempty"`
}

// ReplyMailInput 用于回复或回复全部指定邮件（显式人工触发）。
type ReplyMailInput struct {
	AccountID         string                  `json:"accountId"`
	MessageID         string                  `json:"messageId"`
	ReplyAll          bool                    `json:"replyAll"`
	To                []string                `json:"to,omitempty"`
	Cc                []string                `json:"cc,omitempty"`
	Bcc               []string                `json:"bcc,omitempty"`
	Subject           string                  `json:"subject,omitempty"`
	Body              string                  `json:"body"`
	BodyHTML          string                  `json:"bodyHtml,omitempty"`
	Importance        string                  `json:"importance,omitempty"` // high | normal | low
	AttachmentPaths   []string                `json:"attachmentPaths,omitempty"`
	InlineAttachments []InlineAttachmentInput `json:"inlineAttachments,omitempty"`
	DraftID           string                  `json:"draftId,omitempty"`
}

// ForwardMailInput 用于转发指定邮件（自动保留原邮件正文与原附件，可追加新附件）。
type ForwardMailInput struct {
	AccountID         string                  `json:"accountId"`
	MessageID         string                  `json:"messageId"`
	To                []string                `json:"to"`
	Cc                []string                `json:"cc,omitempty"`
	Bcc               []string                `json:"bcc,omitempty"`
	Body              string                  `json:"body"`
	BodyHTML          string                  `json:"bodyHtml,omitempty"`
	Importance        string                  `json:"importance,omitempty"` // high | normal | low
	AttachmentPaths   []string                `json:"attachmentPaths,omitempty"`
	InlineAttachments []InlineAttachmentInput `json:"inlineAttachments,omitempty"`
	DraftID           string                  `json:"draftId,omitempty"`
}

// CreateFolderInput 用于在账号根目录或指定父文件夹下创建子文件夹（同步至服务器）。
type CreateFolderInput struct {
	AccountID      string `json:"accountId"`
	ParentFolderID string `json:"parentFolderId,omitempty"`
	DisplayName    string `json:"displayName"`
}

// RenameFolderInput 用于重命名自定义文件夹（同步至服务器）。
type RenameFolderInput struct {
	AccountID   string `json:"accountId"`
	FolderID    string `json:"folderId"`
	DisplayName string `json:"displayName"`
}

// DeleteFolderInput 用于安全删除自定义文件夹（移入服务器已删除邮件）。
type DeleteFolderInput struct {
	AccountID string `json:"accountId"`
	FolderID  string `json:"folderId"`
}

// MoveMessagesInput 用于将单封或批量邮件移动到同账号下的目标文件夹（支持拖拽与菜单移动）。
type MoveMessagesInput struct {
	MessageIDs     []string `json:"messageIds"`
	TargetFolderID string   `json:"targetFolderId"`
}

// BatchReadInput 用于批量标记已读/未读。
type BatchReadInput struct {
	MessageIDs []string `json:"messageIds"`
	IsRead     bool     `json:"isRead"`
	FolderID   string   `json:"folderId,omitempty"` // 整夹标记需要在提交时复核归属
}

// ReadStateCommit 是已提交的本地读态，与远端写回结果无关。
type ReadStateCommit struct {
	MessageID string `json:"messageId"`
	IsRead    bool   `json:"isRead"`
	Version   int64  `json:"version"`
}

// BatchDeleteInput 用于批量安全软删除（移入服务器已删除邮件）。
type BatchDeleteInput struct {
	MessageIDs []string `json:"messageIds"`
}
