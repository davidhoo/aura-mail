import { isMyGo, onFileDrop } from 'mygo-runtime';
import {
  Account,
  AIConfig,
  AIDecisionPreset,
  AIDraftInput,
  AIExtractedAction,
  AIIntentReply,
  AINoiseGroup,
  AITestResult,
  AIUnavailableState,
  AttachmentMeta,
  BatchDeleteInput,
  BatchReadInput,
  ReadStateCommit,
  CacheStats,
  CategoryPreset,
  ConfigureEASFallbackInput,
  ContactProfile,
  ContactSuggestion,
  CreateFolderInput,
  DeleteFolderInput,
  DraftAttachmentRef,
  EASConnectInput,
  EmailAddress,
  EWSConnectInput,
  IMAPConnectInput,
  IMAPOAuthLoginInput,
  events,
  Folder,
  ForwardMailInput,
  GraphOAuthLoginInput,
  GraphTokenConnectInput,
  InlineAttachmentInput,
  LocalDraft,
  MailService,
  MailTranslation,
  MainWindowCommandPayload,
  MCPAuditLog,
  MCPConfig,
  MCPPermissions,
  MeetingInfo,
  MenuBarActionItem,
  MenuBarOverview,
  MenuBarSettings,
  MenuBarSnapshot,
  MessageLocation,
  MessageAIMeta,
  MessageDetail,
  MessageListQuery,
  MessageSummary,
  MoveMessagesInput,
  OofSettings,
  OutgoingAttachment,
  PushStatus,
  RenameFolderInput,
  ReplyMailInput,
  RespondMeetingInput,
  SaveAIConfigInput,
  SearchRequest,
  SearchResult,
  SendMailInput,
  SyncProgressEvent,
  SyncResult,
  SyncSettings,
  TodayBriefingData,
  UpdateAccountCredentialInput,
  UpdateAccountProfileInput,
  UpdateSyncPolicyInput,
  WaitingFollowUpItem,
} from '../../mygo';

export type {
  Account,
  AIConfig,
  AIDecisionPreset,
  AIDraftInput,
  AIExtractedAction,
  AIIntentReply,
  AINoiseGroup,
  AITestResult,
  AIUnavailableState,
  AttachmentMeta,
  BatchDeleteInput,
  BatchReadInput,
  CacheStats,
  CategoryPreset,
  ConfigureEASFallbackInput,
  ContactProfile,
  ContactSuggestion,
  CreateFolderInput,
  DeleteFolderInput,
  DraftAttachmentRef,
  EASConnectInput,
  EmailAddress,
  EWSConnectInput,
  IMAPConnectInput,
  IMAPOAuthLoginInput,
  Folder,
  ForwardMailInput,
  GraphOAuthLoginInput,
  GraphTokenConnectInput,
  InlineAttachmentInput,
  LocalDraft,
  MailTranslation,
  MainWindowCommandPayload,
  MCPAuditLog,
  MCPConfig,
  MCPPermissions,
  MeetingInfo,
  MenuBarActionItem,
  MenuBarOverview,
  MenuBarSettings,
  MenuBarSnapshot,
  MessageLocation,
  MessageAIMeta,
  MessageDetail,
  MessageListQuery,
  MessageSummary,
  MoveMessagesInput,
  OofSettings,
  OutgoingAttachment,
  PushStatus,
  RenameFolderInput,
  ReplyMailInput,
  RespondMeetingInput,
  SaveAIConfigInput,
  SearchRequest,
  SearchResult,
  SendMailInput,
  SyncProgressEvent,
  SyncResult,
  SyncSettings,
  TodayBriefingData,
  UpdateAccountCredentialInput,
  UpdateAccountProfileInput,
  UpdateSyncPolicyInput,
  WaitingFollowUpItem,
};

export const MAIL_DRAG_MIME = 'application/x-aura-mail-drag';

export interface MailDragPayload {
  accountId: string;
  messageIds: string[];
}

export const isDesktopRuntime = (): boolean => isMyGo();

const EMPTY_CACHE_STATS: CacheStats = {
  accountCount: 0,
  folderCount: 0,
  metadataCount: 0,
  bodyCachedCount: 0,
  bodyCacheBytes: 0,
  attachmentCachedCount: 0,
  attachmentCacheBytes: 0,
  defaultSyncWindowDays: 30,
  defaultMaxBodyCacheMB: 200,
};

export const DEFAULT_DECISION_PRESETS: AIDecisionPreset[] = [
  {
    id: 'typesafe',
    label: 'TypeSafe 官方',
    endpoint: 'https://api.typesafe.ai/v1/systemone',
    model: 'jev-latest',
    envVar: 'TYPESAFE_API_KEY',
    isPublic: true,
    hint: 'TypeSafe 官方 Jev 决策模型，需填写 API Key 或设置环境变量 TYPESAFE_API_KEY',
  },
  {
    id: 'local',
    label: '本机 / 内网服务',
    endpoint: 'http://127.0.0.1:8000/v1/systemone',
    model: 'decision-model',
    envVar: '',
    isPublic: false,
    hint: '连接本机 OpenJev 或企业内网 /v1/systemone 网关，无需 API Key，数据不出本机/内网',
  },
];

export const mailClient = {
  async listAccounts(): Promise<Account[]> {
    if (!isMyGo()) return [];
    return MailService.listAccounts();
  },

  async loginExchangeGraphOAuth(input: GraphOAuthLoginInput): Promise<Account> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中执行 OAuth 登录');
    return MailService.loginExchangeGraphOAuth(input);
  },

  async connectExchangeGraphToken(input: GraphTokenConnectInput): Promise<Account> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中接入邮箱账号');
    return MailService.connectExchangeGraphToken(input);
  },

  async connectExchangeEWS(input: EWSConnectInput): Promise<Account> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中接入公司 Exchange');
    return MailService.connectExchangeEWS(input);
  },

  async connectExchangeEAS(input: EASConnectInput): Promise<Account> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中接入 ActiveSync 邮箱');
    return MailService.connectExchangeEAS(input);
  },

  async connectIMAP(input: IMAPConnectInput): Promise<Account> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中接入 IMAP 邮箱');
    return MailService.connectIMAP(input);
  },

  async loginIMAPOAuth(input: IMAPOAuthLoginInput): Promise<Account> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中授权 IMAP 邮箱');
    return MailService.loginIMAPOAuth(input);
  },

  async removeAccount(accountId: string): Promise<void> {
    if (!isMyGo()) return;
    return MailService.removeAccount(accountId);
  },

  async updateSyncPolicy(input: UpdateSyncPolicyInput): Promise<Account> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中修改同步策略');
    return MailService.updateSyncPolicy(input);
  },

  async updateAccountProfile(input: UpdateAccountProfileInput): Promise<Account> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中修改账号设置');
    return MailService.updateAccountProfile(input);
  },

  async setAccountPaused(accountId: string, paused: boolean): Promise<Account> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中修改账号状态');
    return MailService.setAccountPaused(accountId, paused);
  },

  async updateAccountCredential(input: UpdateAccountCredentialInput): Promise<Account> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中更新凭据');
    return MailService.updateAccountCredential(input);
  },

  async configureAccountEASFallback(input: ConfigureEASFallbackInput): Promise<Account> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中配置免 VPN 备用通道');
    return MailService.configureAccountEASFallback(input);
  },

  async clearAccountEASFallback(accountId: string): Promise<Account> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中移除免 VPN 备用通道');
    return MailService.clearAccountEASFallback(accountId);
  },

  async sendMail(input: SendMailInput): Promise<void> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中发送邮件');
    return MailService.sendMail(input);
  },

  async replyMail(input: ReplyMailInput): Promise<void> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中回复邮件');
    return MailService.replyMail(input);
  },

  async forwardMail(input: ForwardMailInput): Promise<void> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中转发邮件');
    return MailService.forwardMail(input);
  },

  async pickAttachments(): Promise<OutgoingAttachment[]> {
    if (!isMyGo()) return [];
    return MailService.pickAttachments();
  },

  async inspectLocalFiles(paths: string[]): Promise<OutgoingAttachment[]> {
    if (!isMyGo()) return [];
    return MailService.inspectLocalFiles(paths);
  },

  async savePastedImage(base64Data: string, mimeType: string): Promise<OutgoingAttachment> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中粘贴图片');
    return MailService.savePastedImage(base64Data, mimeType);
  },

  onFileDrop(listener: (paths: string[]) => void): () => void {
    if (!isMyGo()) return () => {};
    return onFileDrop((drop) => {
      if (drop.paths && drop.paths.length > 0) {
        listener(drop.paths);
      }
    });
  },

  async deleteMessage(messageId: string): Promise<void> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中删除邮件');
    return MailService.deleteMessage(messageId);
  },

  async setMessageRead(messageId: string, isRead: boolean): Promise<void> {
    if (!isMyGo()) return;
    return MailService.setMessageRead(messageId, isRead);
  },

  async createFolder(input: CreateFolderInput): Promise<Folder> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中创建文件夹');
    return MailService.createFolder(input);
  },

  async renameFolder(input: RenameFolderInput): Promise<Folder> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中重命名文件夹');
    return MailService.renameFolder(input);
  },

  async deleteFolder(input: DeleteFolderInput): Promise<void> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中删除文件夹');
    return MailService.deleteFolder(input);
  },

  async moveMessages(input: MoveMessagesInput): Promise<number> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中移动邮件');
    return MailService.moveMessages(input);
  },

  async batchSetRead(input: BatchReadInput): Promise<void> {
    if (!isMyGo()) return;
    return MailService.batchSetRead(input);
  },

  async batchDeleteMessages(input: BatchDeleteInput): Promise<void> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中批量删除邮件');
    return MailService.batchDeleteMessages(input);
  },

  async listFolders(accountId: string): Promise<Folder[]> {
    if (!isMyGo()) return [];
    return MailService.listFolders(accountId);
  },

  async syncAccount(accountId: string): Promise<SyncResult> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中执行同步');
    return MailService.syncAccount(accountId);
  },

  async syncFolder(accountId: string, folderId: string): Promise<SyncResult> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中执行同步');
    return MailService.syncFolder(accountId, folderId);
  },

  async loadOlderMessages(accountId: string, folderId: string): Promise<SyncResult> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中加载更早邮件');
    return MailService.loadOlderMessages(accountId, folderId);
  },

  async listMessages(query: MessageListQuery): Promise<MessageSummary[]> {
    if (!isMyGo()) return [];
    return MailService.listMessages(query);
  },

  async getMessageDetail(messageId: string): Promise<MessageDetail> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中查看邮件正文');
    return MailService.getMessageDetail(messageId);
  },

  async locateMessage(messageId: string): Promise<MessageLocation> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中定位邮件');
    return MailService.locateMessage(messageId);
  },

  async notificationClickReady(): Promise<string> {
    if (!isMyGo()) return '';
    return MailService.notificationClickReady();
  },

  async openAttachment(attachmentId: string): Promise<AttachmentMeta> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中打开附件');
    return MailService.openAttachment(attachmentId);
  },

  async revealAttachment(attachmentId: string): Promise<AttachmentMeta> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中查看附件');
    return MailService.revealAttachment(attachmentId);
  },

  async saveAttachmentAs(attachmentId: string): Promise<string> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中另存附件');
    return MailService.saveAttachmentAs(attachmentId);
  },

  async searchMessages(req: SearchRequest): Promise<SearchResult> {
    if (!isMyGo()) {
      return {
        query: req.query,
        localMatches: [],
        remoteMatches: [],
        remoteSearched: false,
      };
    }
    return MailService.searchMessages(req);
  },

  async toggleLocalStar(messageId: string): Promise<boolean> {
    if (!isMyGo()) return false;
    return MailService.toggleLocalStar(messageId);
  },

  async updateMessageCategories(messageId: string, categories: string[]): Promise<string[]> {
    if (!isMyGo()) return categories;
    return MailService.updateMessageCategories(messageId, categories);
  },

  async listCategoryPresets(accountId: string): Promise<CategoryPreset[]> {
    if (!isMyGo()) return [];
    return MailService.listCategoryPresets(accountId);
  },

  async getOofSettings(accountId: string): Promise<OofSettings> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中读取外出自动回复');
    return MailService.getOofSettings(accountId);
  },

  async setOofSettings(accountId: string, settings: OofSettings): Promise<OofSettings> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中保存外出自动回复');
    return MailService.setOofSettings(accountId, settings);
  },

  async getAIConfig(): Promise<AIConfig> {
    if (!isMyGo()) {
      return {
        enabled: false,
        decisionProvider: '',
        decisionEndpoint: 'http://127.0.0.1:8000/v1/systemone',
        decisionModel: 'decision-model',
        decisionHasKey: false,
        decisionConfigSource: 'default',
        decisionKeySource: 'none',
        decisionPresets: DEFAULT_DECISION_PRESETS,
        llmEndpoint: 'http://127.0.0.1:11434/v1/chat/completions',
        llmModel: 'deepseek-chat',
        llmHasKey: false,
        intranetOnly: true,
        replyTone: 'concise',
        followUpHours: 48,
        autoAnalyzeOnSync: true,
      };
    }
    return MailService.getAIConfig();
  },

  async saveAIConfig(input: SaveAIConfigInput): Promise<AIConfig> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中保存 AI 配置');
    return MailService.saveAIConfig(input);
  },

  async testAIConnection(target: 'decision' | 'llm'): Promise<AITestResult> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中测试模型连通性');
    return MailService.testAIConnection(target);
  },

  async analyzeMessagesSystemOne(
    accountId: string,
    messageIds: string[],
    force = false
  ): Promise<Record<string, MessageAIMeta>> {
    if (!isMyGo()) return {};
    return MailService.analyzeMessagesSystemOne(accountId, messageIds, force);
  },

  async summarizeMessageWithAI(messageId: string, force = false): Promise<MessageAIMeta> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中使用 AI 摘要');
    return MailService.summarizeMessageWithAI(messageId, force);
  },

  /** 把当前邮件主题和可读正文译成简体中文。未配置大模型时与 AI 摘要返回同一句提示，不会发请求。 */
  async translateMessage(messageId: string, force = false): Promise<MailTranslation> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中翻译邮件');
    return MailService.translateMessage(messageId, force);
  },

  /** 读取本次运行里已经译过的结果。没有记录时返回空对象，不会调用模型。 */
  async getCachedMailTranslation(messageId: string): Promise<MailTranslation> {
    if (!isMyGo()) return { messageId: '' };
    return MailService.getCachedMailTranslation(messageId);
  },

  async draftWithAI(input: AIDraftInput): Promise<string> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中使用 AI 拟稿');
    return MailService.draftWithAI(input);
  },

  async getTodayBriefing(accountId: string): Promise<TodayBriefingData> {
    if (!isMyGo()) {
      return {
        actionMessages: [],
        waitingItems: [],
        noiseGroups: [],
        unanalyzedCount: 0,
        followUpHours: 48,
      };
    }
    return MailService.getTodayBriefing(accountId);
  },

  /** 读取决策服务/大模型当前是否处于熔断退避（不含地址与凭据，仅用于渲染中性提示）。 */
  async getAIUnavailableState(): Promise<AIUnavailableState> {
    if (!isMyGo()) return { unavailable: false };
    return MailService.getAIUnavailableState();
  },

  /** 手动重试：清空熔断与失败记忆，立即重新分流最近未分类邮件。 */
  async retryAIDecision(accountId: string): Promise<Record<string, string>> {
    if (!isMyGo()) return {};
    return MailService.retryAIDecision(accountId);
  },

  async generateNoiseDigest(messageIds: string[]): Promise<string> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中生成噪音折叠简报');
    return MailService.generateNoiseDigest(messageIds);
  },

  async respondToMeeting(input: RespondMeetingInput): Promise<MeetingInfo> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中回应会议邀请');
    return MailService.respondToMeeting(input);
  },

  async setLocalArchived(messageId: string, archived: boolean): Promise<void> {
    if (!isMyGo()) return;
    return MailService.setLocalArchived(messageId, archived);
  },

  async batchSetLocalArchived(messageIds: string[], archived: boolean): Promise<void> {
    if (!isMyGo()) return;
    return MailService.batchSetLocalArchived(messageIds, archived);
  },

  async setLocalSnoozed(messageId: string, until: string): Promise<void> {
    if (!isMyGo()) return;
    return MailService.setLocalSnoozed(messageId, until);
  },

  async markLocalRead(messageId: string, isRead: boolean): Promise<void> {
    if (!isMyGo()) return;
    return MailService.markLocalRead(messageId, isRead);
  },

  async listDrafts(): Promise<LocalDraft[]> {
    if (!isMyGo()) return [];
    return MailService.listDrafts();
  },

  async listServerDrafts(accountId = 'all'): Promise<MessageSummary[]> {
    if (!isMyGo()) return [];
    return MailService.listServerDrafts(accountId);
  },

  async openServerDraft(messageId: string): Promise<LocalDraft> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中打开服务器草稿');
    return MailService.openServerDraft(messageId);
  },

  async getPushStatus(): Promise<Record<string, PushStatus>> {
    if (!isMyGo()) return {};
    return MailService.getPushStatus();
  },

  async saveDraft(draft: LocalDraft): Promise<LocalDraft> {
    if (!isMyGo()) return draft;
    return MailService.saveDraft(draft);
  },

  async syncDraftToServer(draft: LocalDraft, bodyHtml: string): Promise<LocalDraft> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中同步草稿至服务器');
    return MailService.syncDraftToServer(draft, bodyHtml);
  },

  async deleteLocalDraft(draftId: string): Promise<void> {
    if (!isMyGo()) return;
    return MailService.deleteLocalDraft(draftId);
  },

  async getCacheStats(): Promise<CacheStats> {
    if (!isMyGo()) return EMPTY_CACHE_STATS;
    return MailService.getCacheStats();
  },

  async clearBodyCache(): Promise<CacheStats> {
    if (!isMyGo()) return EMPTY_CACHE_STATS;
    return MailService.clearBodyCache();
  },

  async clearAttachmentCache(): Promise<CacheStats> {
    if (!isMyGo()) return EMPTY_CACHE_STATS;
    return MailService.clearAttachmentCache();
  },

  async getSyncSettings(): Promise<SyncSettings> {
    if (!isMyGo()) {
      return { autoSyncMinutes: 3, enableNotifications: true };
    }
    return MailService.getSyncSettings();
  },

  async updateSyncSettings(settings: SyncSettings): Promise<SyncSettings> {
    if (!isMyGo()) return settings;
    return MailService.updateSyncSettings(settings);
  },

  async suggestContacts(accountId: string, query: string): Promise<ContactSuggestion[]> {
    if (!isMyGo()) return [];
    return MailService.suggestContacts(accountId, query);
  },

  async resolveContactProfiles(
    accountId: string,
    emails: string[]
  ): Promise<Record<string, ContactProfile>> {
    if (!isMyGo() || emails.length === 0) return {};
    return MailService.resolveContactProfiles(accountId, emails);
  },

  async openExternalURL(url: string): Promise<void> {
    if (isMyGo()) {
      await MailService.openExternalURL(url);
      return;
    }
    window.open(url, '_blank', 'noopener,noreferrer');
  },

  async printMailHTML(title: string, htmlContent: string): Promise<void> {
    if (!isMyGo()) throw new Error('仅支持在桌面客户端中调用原生打印');
    return MailService.printMailHTML(title, htmlContent);
  },

  async exportMailPDF(suggestedName: string, htmlContent: string): Promise<string> {
    if (!isMyGo()) throw new Error('仅支持在桌面客户端中导出 PDF');
    return MailService.exportMailPDF(suggestedName, htmlContent);
  },

  onMenuAction(listener: (action: string) => void): () => void {
    if (!isMyGo()) return () => {};
    return events.menuAction.on(listener);
  },

  onSyncProgress(listener: (event: SyncProgressEvent) => void): () => void {
    if (!isMyGo()) return () => {};
    return events.mailSyncProgress.on(listener);
  },

  onReadStateCommitted(listener: (commits: ReadStateCommit[]) => void): () => void {
    if (!isMyGo()) return () => {};
    return events.mailReadCommitted.on(listener);
  },

  onMailUpdated(listener: (reason: string) => void): () => void {
    if (!isMyGo()) return () => {};
    return events.mailUpdated.on(listener);
  },

  onNotificationClick(listener: (messageId: string) => void): () => void {
    if (!isMyGo()) return () => {};
    return events.mailNotificationClick.on(listener);
  },

  /** 订阅 AI 服务「暂不可用 / 已恢复」状态翻转（只在状态变化时触发，不会每次同步刷 UI）。 */
  onAIUnavailable(listener: (state: AIUnavailableState | null) => void): () => void {
    if (!isMyGo()) return () => {};
    return events.aiUnavailable.on(listener);
  },

  async getMenuBarSnapshot(): Promise<MenuBarSnapshot> {
    if (!isMyGo()) {
      return {
        unreadCount: 0,
        actionCount: 0,
        waitingCount: 0,
        noiseCount: 0,
        unanalyzedCount: 0,
        accountCount: 0,
        lastSyncAt: 0,
        aiEnabled: false,
        llmConfigured: false,
        badgeMode: 'action',
        overview: {
          headline: '仅支持在桌面客户端中读取实时邮件概览。',
          bullets: [],
          nextActions: [],
          source: 'empty',
          fingerprint: '',
          generatedAt: Date.now(),
          stale: false,
        },
        generatedAt: Date.now(),
      };
    }
    return MailService.getMenuBarSnapshot();
  },

  async refreshMenuBarOverview(force = false): Promise<MenuBarSnapshot> {
    if (!isMyGo()) return mailClient.getMenuBarSnapshot();
    return MailService.refreshMenuBarOverview(force);
  },

  async getMenuBarSettings(): Promise<MenuBarSettings> {
    if (!isMyGo()) {
      return {
        enabled: true,
        badgeMode: 'action',
        closeToMenuBar: true,
        autoOverviewOnSync: true,
        openAtLogin: false,
      };
    }
    return MailService.getMenuBarSettings();
  },

  async updateMenuBarSettings(settings: MenuBarSettings): Promise<MenuBarSettings> {
    if (!isMyGo()) return settings;
    return MailService.updateMenuBarSettings(settings);
  },

  async openMainWindowFromMenuBar(action: string, messageId = ''): Promise<void> {
    if (!isMyGo()) return;
    return MailService.openMainWindowFromMenuBar(action, messageId);
  },

  async hideMenuBarPanel(): Promise<void> {
    if (!isMyGo()) return;
    return MailService.hideMenuBarPanel();
  },

  async triggerBackgroundSyncNow(): Promise<void> {
    if (!isMyGo()) return;
    return MailService.triggerBackgroundSyncNow();
  },

  async mainWindowCommandReady(): Promise<MainWindowCommandPayload | null> {
    if (!isMyGo()) return null;
    return MailService.mainWindowCommandReady();
  },

  onMenuBarUpdated(listener: (reason: string) => void): () => void {
    if (!isMyGo()) return () => {};
    return events.menubarUpdated.on(listener);
  },

  onMainWindowCommand(listener: (cmd: MainWindowCommandPayload) => void): () => void {
    if (!isMyGo()) return () => {};
    return events.appCommand.on(listener);
  },

  async getMCPConfig(): Promise<MCPConfig> {
    if (!isMyGo()) {
      return {
        enabled: false,
        host: '127.0.0.1',
        port: 41327,
        piiRedaction: true,
        permissions: {
          readEmails: true,
          readAttachments: false,
          createDrafts: true,
          blockSensitiveHR: true,
        },
        hasToken: false,
        running: false,
      };
    }
    return MailService.getMCPConfig();
  },

  async saveMCPConfig(cfg: MCPConfig): Promise<MCPConfig> {
    if (!isMyGo()) return cfg;
    return MailService.saveMCPConfig(cfg);
  },

  async rotateMCPToken(): Promise<MCPConfig> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中轮换 MCP 密钥');
    return MailService.rotateMCPToken();
  },

  async buildMCPClientSnippet(format: 'json' | 'claude-cli' | 'codex-toml'): Promise<string> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中复制接入配置');
    return MailService.buildMCPClientSnippet(format);
  },

  async setAccountMCPAccessible(accountId: string, accessible: boolean): Promise<Account> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中设置账号 MCP 授权');
    return MailService.setAccountMCPAccessible(accountId, accessible);
  },

  async listMCPAuditLogs(limit = 100): Promise<MCPAuditLog[]> {
    if (!isMyGo()) return [];
    return MailService.listMCPAuditLogs(limit);
  },

  async clearMCPAuditLogs(): Promise<void> {
    if (!isMyGo()) return;
    return MailService.clearMCPAuditLogs();
  },
};

export function formatBytes(bytes: number): string {
  if (!bytes || bytes <= 0) return '0 B';
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  if (bytes < 1024 * 1024 * 1024) return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
  return `${(bytes / (1024 * 1024 * 1024)).toFixed(2)} GB`;
}

export function formatMailTime(unixMs: number): string {
  if (!unixMs) return '';
  const date = new Date(unixMs);
  const now = new Date();
  const sameDay =
    date.getFullYear() === now.getFullYear() &&
    date.getMonth() === now.getMonth() &&
    date.getDate() === now.getDate();

  const pad = (n: number) => String(n).padStart(2, '0');
  if (sameDay) {
    return `${pad(date.getHours())}:${pad(date.getMinutes())}`;
  }
  const yesterday = new Date(now);
  yesterday.setDate(now.getDate() - 1);
  if (
    date.getFullYear() === yesterday.getFullYear() &&
    date.getMonth() === yesterday.getMonth() &&
    date.getDate() === yesterday.getDate()
  ) {
    return `昨天 ${pad(date.getHours())}:${pad(date.getMinutes())}`;
  }
  if (date.getFullYear() === now.getFullYear()) {
    return `${date.getMonth() + 1}月${date.getDate()}日`;
  }
  return `${date.getFullYear()}/${pad(date.getMonth() + 1)}/${pad(date.getDate())}`;
}

export function formatFullDateTime(unixMs: number): string {
  if (!unixMs) return '';
  const d = new Date(unixMs);
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

export interface RecipientEntry {
  name: string;
  email: string;
}

/** 将单个收件人序列化为标准字符串（有姓名时为 "姓名 <email>"，否则为纯邮箱）。 */
export function formatRecipientEntry(entry: RecipientEntry): string {
  const email = entry.email.trim();
  const cleanName = entry.name.replace(/[,，;<>"]/g, ' ').replace(/\s+/g, ' ').trim();
  if (cleanName && cleanName.toLowerCase() !== email.toLowerCase()) {
    return `${cleanName} <${email}>`;
  }
  return email;
}

/** 解析收件人字符串为带姓名的结构化数组（支持 "姓名 <email>"、纯邮箱及按邮箱去重）。 */
export function parseRecipientEntries(raw: string): RecipientEntry[] {
  const seen = new Set<string>();
  const result: RecipientEntry[] = [];
  for (const part of raw.split(/[,，;\n]+/)) {
    const trimmed = part.trim();
    if (!trimmed) continue;
    const match = trimmed.match(/^(.*?)<([^>]+)>$/);
    let name = '';
    let email = trimmed;
    if (match) {
      name = match[1].replace(/^["']|["']$/g, '').trim();
      email = match[2].trim();
    }
    if (!email) continue;
    const key = email.toLowerCase();
    if (seen.has(key)) continue;
    seen.add(key);
    result.push({ name: name.toLowerCase() === key ? '' : name, email });
  }
  return result;
}

/** 将用户输入的收件人字符串（支持逗号/分号/换行及 "姓名 <email>"）解析为纯净邮箱数组。 */
export function parseEmailList(raw: string): string[] {
  return parseRecipientEntries(raw).map((item) => item.email);
}

const CATEGORY_COLOR_STYLES: Record<string, { bg: string; text: string; dot: string }> = {
  red: { bg: 'bg-rose-500/10 border-rose-500/20', text: 'text-rose-700', dot: 'bg-rose-500' },
  orange: { bg: 'bg-orange-500/10 border-orange-500/20', text: 'text-orange-700', dot: 'bg-orange-500' },
  amber: { bg: 'bg-amber-500/12 border-amber-500/25', text: 'text-amber-700', dot: 'bg-amber-500' },
  green: { bg: 'bg-emerald-500/10 border-emerald-500/20', text: 'text-emerald-700', dot: 'bg-emerald-500' },
  teal: { bg: 'bg-teal-500/10 border-teal-500/20', text: 'text-teal-700', dot: 'bg-teal-500' },
  blue: { bg: 'bg-blue-500/10 border-blue-500/20', text: 'text-blue-700', dot: 'bg-blue-500' },
  purple: { bg: 'bg-purple-500/10 border-purple-500/20', text: 'text-purple-700', dot: 'bg-purple-500' },
  pink: { bg: 'bg-pink-500/10 border-pink-500/20', text: 'text-pink-700', dot: 'bg-pink-500' },
  slate: { bg: 'bg-zinc-500/10 border-zinc-500/20', text: 'text-zinc-700', dot: 'bg-zinc-500' },
};

export function resolveCategoryColorName(
  name: string,
  colorMap?: Record<string, string>
): string {
  const mapped = colorMap?.[name];
  if (mapped && CATEGORY_COLOR_STYLES[mapped]) return mapped;
  const lower = name.toLowerCase();
  if (lower.includes('红') || lower.includes('red') || lower.includes('紧急')) return 'red';
  if (lower.includes('橙') || lower.includes('orange')) return 'orange';
  if (lower.includes('黄') || lower.includes('yellow') || lower.includes('amber')) return 'amber';
  if (lower.includes('绿') || lower.includes('green') || lower.includes('完成')) return 'green';
  if (lower.includes('青') || lower.includes('teal')) return 'teal';
  if (lower.includes('蓝') || lower.includes('blue')) return 'blue';
  if (lower.includes('紫') || lower.includes('purple')) return 'purple';
  if (lower.includes('粉') || lower.includes('pink')) return 'pink';
  const keys = ['blue', 'purple', 'teal', 'amber', 'pink', 'green', 'orange'];
  let sum = 0;
  for (let i = 0; i < name.length; i++) sum += name.charCodeAt(i);
  return keys[sum % keys.length];
}

export function getCategoryChipStyle(
  name: string,
  colorMap?: Record<string, string>
): { bg: string; text: string; dot: string } {
  const key = resolveCategoryColorName(name, colorMap);
  return CATEGORY_COLOR_STYLES[key] || CATEGORY_COLOR_STYLES.blue;
}
