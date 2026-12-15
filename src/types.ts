export type NavView =
  | 'today'
  | 'inbox'
  | 'needs-reply'
  | 'waiting-on'
  | 'snoozed'
  | 'archived';

export type EmailCategory = 'action' | 'waiting' | 'cc' | 'system';

/** 支持的常用邮箱协议 */
export type MailProtocol =
  | 'exchange'
  | 'gmail-api'
  | 'imap-smtp'
  | 'jmap';

export interface MailAccount {
  id: string;
  label: string; // 如：公司主邮箱、技术协作 Gmail、企业自建邮
  email: string;
  protocol: MailProtocol;
  protocolLabel: string; // 如：Exchange / M365、Gmail API (OAuth)、IMAP / SMTP、JMAP
  serverHost: string;
  colorDot: string; // Tailwind 颜色类，如 bg-blue-500
  syncStatus: 'synced' | 'syncing';
  lastSyncLabel: string;
  /** 是否允许本机 MCP Server 读取此账号邮件 */
  mcpAccessible: boolean;
}

export interface MCPPermissions {
  readEmails: boolean;
  readAttachments: boolean;
  createDrafts: boolean;
  blockSensitiveHR: boolean;
}

export interface MCPConfig {
  enabled: boolean;
  host: string;
  port: number;
  transport: 'streamable-http' | 'stdio';
  tokenMasked: string;
  permissions: MCPPermissions;
}

export interface MCPAuditLog {
  id: string;
  timestamp: string;
  agentName: string;
  toolName: string;
  targetSummary: string;
  latencyMs: number;
  status: 'allowed' | 'blocked';
}

export interface ReplyIntentOption {
  id: string;
  label: string;
  tone: 'approve' | 'clarify' | 'defer' | 'followup';
  draftBody: string;
}

export interface ThreadMessage {
  id: string;
  senderName: string;
  senderRole: string;
  senderEmail: string;
  avatarBg: string;
  avatarText: string;
  timestamp: string;
  to: string[];
  cc?: string[];
  body: string;
  attachments?: { name: string; size: string; aiHint?: string }[];
}

/** 轻量决策模型（System 1）的实时判定结果 */
export interface DecisionMeta {
  intentLabel: string;
  confidence: number;
  reason: string;
  modelName: string;
  latencyMs: number;
  deadline?: string;
  waitingDuration?: string;
  priority: 'high' | 'medium' | 'low';
}

export interface EmailItem {
  id: string;
  accountId: string; // 归属哪个邮箱账号
  category: EmailCategory;
  noiseGroupId?: string;
  subject: string;
  senderName: string;
  senderRole: string;
  senderEmail: string;
  avatarBg: string;
  avatarText: string;
  timeLabel: string;
  unread: boolean;
  starred: boolean;
  snoozedUntil?: string;
  archived?: boolean;
  /** 是否被判定为 HR/薪资敏感邮件（用于 MCP 权限拦截演示） */
  sensitiveHR?: boolean;
  oneLineAsk: string;
  aiSummaryPoints: string[];
  extractedAction?: {
    type: 'calendar' | 'task';
    label: string;
    detail: string;
  };
  decisionMeta: DecisionMeta;
  intentReplies: ReplyIntentOption[];
  messages: ThreadMessage[];
}

export interface NoiseGroup {
  id: string;
  title: string;
  subtitle: string;
  badgeType: 'cc' | 'system';
  aiConclusion: string;
  keyHighlights: string[];
  archived?: boolean;
}

export interface AIProviderConfig {
  id: string;
  name: string;
  type: 'intranet-llm' | 'decision-model' | 'local-mlx';
  endpoint: string;
  modelId: string;
  apiKeyMasked: string;
  status: 'connected' | 'testing' | 'disconnected';
  latencyMs: number;
  description: string;
  enabled: boolean;
}

export interface AIRoutingConfig {
  classificationAndIntent: string;
  summaryAndDigest: string;
  draftAndCopilot: string;
}

export interface PrivacyGuardrails {
  intranetOnlyMode: boolean;
  piiRedaction: boolean;
  neverAutoSend: boolean;
  showDecisionConfidence: boolean;
}

export interface BehaviorPreferences {
  replyTone: 'concise' | 'warm' | 'formal';
  followUpThresholdHours: number;
  autoFoldCC: boolean;
}
