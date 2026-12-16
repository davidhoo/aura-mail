import React, { useEffect, useState } from 'react';
import { Portal, Z_LAYER } from './FloatingLayer';
import {
  Activity,
  ArrowRight,
  Bot,
  Check,
  CheckCircle2,
  Copy,
  Cpu,
  GitBranch,
  Lock,
  Mail,
  Plug,
  Plus,
  RefreshCw,
  ShieldAlert,
  ShieldCheck,
  Sliders,
  X,
} from 'lucide-react';
import {
  AIProviderConfig,
  AIRoutingConfig,
  BehaviorPreferences,
  MailAccount,
  MailProtocol,
  MCPAuditLog,
  MCPConfig,
  PrivacyGuardrails,
} from '../types';
import { testExchangeConnection } from '../services/exchange';
import type { ExchangeTestResult } from '../services/exchange';
import type { ExchangeConnectionConfig } from '../../mygo';

export type SettingsTab =
  | 'providers'
  | 'routing'
  | 'mcp'
  | 'accounts'
  | 'privacy'
  | 'behavior';

interface AISettingsModalProps {
  open: boolean;
  initialTab?: SettingsTab;
  providers: AIProviderConfig[];
  routing: AIRoutingConfig;
  privacy: PrivacyGuardrails;
  preferences: BehaviorPreferences;
  accounts: MailAccount[];
  mcpConfig: MCPConfig;
  mcpLogs: MCPAuditLog[];
  onClose: () => void;
  onUpdateProvider: (id: string, patch: Partial<AIProviderConfig>) => void;
  onAddProvider: (provider: AIProviderConfig) => void;
  onTestProvider: (id: string) => void;
  onUpdateRouting: (patch: Partial<AIRoutingConfig>) => void;
  onUpdatePrivacy: (patch: Partial<PrivacyGuardrails>) => void;
  onUpdatePreferences: (patch: Partial<BehaviorPreferences>) => void;
  onAddAccount: (account: MailAccount) => void;
  onToggleAccountMCP: (accountId: string) => void;
  onUpdateMCP: (patch: Partial<MCPConfig>) => void;
  onUpdateMCPPermissions: (patch: Partial<MCPConfig['permissions']>) => void;
  onCopyMCPJson: () => void;
}

const PROTOCOL_PRESETS: Record<
  MailProtocol,
  { label: string; defaultHost: string; desc: string; colorDot: string }
> = {
  exchange: {
    label: 'Exchange / M365',
    defaultHost: 'ews.corp.internal',
    desc: '企业 Microsoft 365 / 本地 Exchange Server（支持 Graph API / EWS）',
    colorDot: 'bg-blue-500',
  },
  'gmail-api': {
    label: 'Gmail API (OAuth)',
    defaultHost: 'gmail.googleapis.com',
    desc: 'Google Workspace / 个人 Gmail，原生 OAuth 2.0 授权与实时推送',
    colorDot: 'bg-emerald-500',
  },
  'imap-smtp': {
    label: 'IMAP / SMTP (SSL)',
    defaultHost: 'imap.exmail.qq.com:993',
    desc: '通用标准协议，兼容腾讯企业邮、网易 163/企业邮、阿里邮箱、iCloud',
    colorDot: 'bg-violet-500',
  },
  jmap: {
    label: 'JMAP (RFC 8620)',
    defaultHost: 'api.fastmail.com/jmap',
    desc: '新一代现代 JSON 邮件协议（Fastmail / Stalwart 等），极速增量同步',
    colorDot: 'bg-amber-500',
  },
};

export const AISettingsModal: React.FC<AISettingsModalProps> = ({
  open,
  initialTab = 'providers',
  providers,
  routing,
  privacy,
  preferences,
  accounts,
  mcpConfig,
  mcpLogs,
  onClose,
  onUpdateProvider,
  onAddProvider,
  onTestProvider,
  onUpdateRouting,
  onUpdatePrivacy,
  onUpdatePreferences,
  onAddAccount,
  onToggleAccountMCP,
  onUpdateMCP,
  onUpdateMCPPermissions,
  onCopyMCPJson,
}) => {
  const [tab, setTab] = useState<SettingsTab>(initialTab);
  const [copiedJson, setCopiedJson] = useState(false);

  // 新增模型表单
  const [addingNew, setAddingNew] = useState(false);
  const [newName, setNewName] = useState('');
  const [newEndpoint, setNewEndpoint] = useState('https://');
  const [newModelId, setNewModelId] = useState('');
  const [newType, setNewType] = useState<AIProviderConfig['type']>('intranet-llm');

  // 新增邮箱账号表单
  const [addingAccount, setAddingAccount] = useState(false);
  const [accLabel, setAccLabel] = useState('');
  const [accEmail, setAccEmail] = useState('');
  const [accProtocol, setAccProtocol] = useState<MailProtocol>('imap-smtp');
  const [accHost, setAccHost] = useState(PROTOCOL_PRESETS['imap-smtp'].defaultHost);
  const [exchangeEndpoint, setExchangeEndpoint] = useState('https://graph.microsoft.com/v1.0');
  const [exchangeMailbox, setExchangeMailbox] = useState('');
  const [exchangeToken, setExchangeToken] = useState('');
  const [exchangeTesting, setExchangeTesting] = useState(false);
  const [exchangeResult, setExchangeResult] = useState<ExchangeTestResult | null>(null);

  useEffect(() => {
    if (open) {
      setTab(initialTab);
    } else {
      setExchangeToken('');
      setExchangeResult(null);
    }
  }, [open, initialTab]);

  if (!open) return null;

  const handleCreateProvider = () => {
    if (!newName.trim() || !newEndpoint.trim() || !newModelId.trim()) return;
    onAddProvider({
      id: `custom-${Date.now()}`,
      name: newName.trim(),
      type: newType,
      endpoint: newEndpoint.trim(),
      modelId: newModelId.trim(),
      apiKeyMasked: 'sk-custom-••••••••',
      status: 'connected',
      latencyMs: newType === 'decision-model' ? 21 : 240,
      description: '用户自定义接入的企业内网或私有模型端点。',
      enabled: true,
    });
    setAddingNew(false);
    setNewName('');
    setNewEndpoint('https://');
    setNewModelId('');
  };

  const handleCreateAccount = () => {
    if (!accEmail.trim()) return;
    if (accProtocol === 'exchange' && (!exchangeResult || !exchangeResult.ok)) {
      setExchangeResult({ ok: false, message: '请先完成 Microsoft Graph 只读连接测试' });
      return;
    }
    const preset = PROTOCOL_PRESETS[accProtocol];
    onAddAccount({
      id: `acc-${Date.now()}`,
      label: accLabel.trim() || accEmail.split('@')[0],
      email: accEmail.trim(),
      protocol: accProtocol,
      protocolLabel: preset.label,
      serverHost: accHost.trim() || preset.defaultHost,
      colorDot: preset.colorDot,
      syncStatus: 'synced',
      lastSyncLabel: '刚刚接入',
      mcpAccessible: true,
    });
    setAddingAccount(false);
    setAccLabel('');
    setAccEmail('');
  };

  const mcpSnippet = JSON.stringify(
    {
      mcpServers: {
        'aura-mail':
          mcpConfig.transport === 'streamable-http'
            ? {
                url: `http://${mcpConfig.host}:${mcpConfig.port}/mcp`,
                headers: {
                  Authorization: `Bearer ${mcpConfig.tokenMasked}`,
                },
              }
            : {
                command: '/Applications/AuraMail.app/Contents/MacOS/aura-mcp-bridge',
                args: ['--stdio'],
              },
      },
    },
    null,
    2
  );

  const tabItems: { id: SettingsTab; label: string; icon: React.ReactNode }[] = [
    { id: 'providers', label: '模型接入', icon: <Cpu className="h-4 w-4" /> },
    { id: 'routing', label: '能力路由', icon: <GitBranch className="h-4 w-4" /> },
    { id: 'mcp', label: 'MCP 与 Agent', icon: <Plug className="h-4 w-4" /> },
    { id: 'accounts', label: '账号与协议', icon: <Mail className="h-4 w-4" /> },
    { id: 'privacy', label: '隐私与边界', icon: <ShieldCheck className="h-4 w-4" /> },
    { id: 'behavior', label: '工作流偏好', icon: <Sliders className="h-4 w-4" /> },
  ];

  const enabledProviders = providers.filter((p) => p.enabled);

  return (
    <Portal>
      <div
        onClick={onClose}
        style={{ zIndex: Z_LAYER.modal }}
        className="fixed inset-0 flex items-center justify-center bg-zinc-950/25 p-6 backdrop-blur-[5px]"
      >
      <div
        onClick={(e) => e.stopPropagation()}
        className="glass-capsule flex h-[640px] w-full max-w-[860px] overflow-hidden rounded-3xl border border-black/[0.08]"
      >
        {/* 左侧 macOS 系统设置导航 */}
        <aside className="flex w-[212px] shrink-0 flex-col justify-between border-r border-black/[0.06] bg-zinc-50/70 p-4">
          <div>
            <div className="mb-4 px-2">
              <div className="text-[14px] font-semibold text-zinc-900">
                Aura 设置中心
              </div>
              <div className="mt-0.5 text-[11px] text-zinc-400">
                AI 引擎 · MCP · 多协议账号
              </div>
            </div>

            <nav className="space-y-1">
              {tabItems.map((item) => {
                const active = tab === item.id;
                return (
                  <button
                    key={item.id}
                    onClick={() => setTab(item.id)}
                    className={`flex w-full items-center gap-2.5 rounded-xl px-2.5 py-2 text-[13px] transition ${
                      active
                        ? 'bg-white font-medium text-zinc-900 shadow-xs'
                        : 'text-zinc-600 hover:bg-black/[0.04] hover:text-zinc-900'
                    }`}
                  >
                    <span className={active ? 'text-indigo-600' : 'text-zinc-400'}>
                      {item.icon}
                    </span>
                    <span>{item.label}</span>
                  </button>
                );
              })}
            </nav>
          </div>

          <div className="rounded-xl border border-emerald-500/15 bg-emerald-50/70 p-2.5 text-[11px] text-emerald-800">
            <div className="flex items-center gap-1.5 font-medium">
              <Lock className="h-3 w-3" />
              <span>{privacy.intranetOnlyMode ? '纯内网隔离已启用' : '混合接入模式'}</span>
            </div>
            <p className="mt-1 leading-relaxed text-emerald-700/80">
              MCP 仅监听本机回环，且永久禁止外部 Agent 直接发送邮件。
            </p>
          </div>
        </aside>

        {/* 右侧配置主内容区 */}
        <div className="flex flex-1 flex-col bg-white/90">
          <header className="flex items-center justify-between border-b border-black/[0.05] px-6 py-4">
            <div>
              <h2 className="text-[15px] font-semibold text-zinc-900">
                {tabItems.find((t) => t.id === tab)?.label}
              </h2>
              <p className="mt-0.5 text-[12px] text-zinc-400">
                {tab === 'providers' &&
                  '接入公司内网大模型、智能分类模型与本机 Apple Silicon 引擎'}
                {tab === 'routing' &&
                  '按延迟与推理复杂度，为不同邮件能力分配最合适的模型'}
                {tab === 'mcp' &&
                  '客户端内置 Local MCP Server，向本机编码与办公 Agent 安全暴露受控邮件上下文'}
                {tab === 'accounts' &&
                  '支持多账号聚合管理，兼容 Exchange/M365、Gmail API、IMAP/SMTP 与 JMAP 协议'}
                {tab === 'privacy' &&
                  '设定企业数据不出域红线与 AI 自动执行边界'}
                {tab === 'behavior' &&
                  '自定义拟稿语气、超期跟进阈值与 CC 自动折叠规则'}
              </p>
            </div>
            <button
              onClick={onClose}
              className="flex h-7 w-7 items-center justify-center rounded-lg text-zinc-400 hover:bg-black/[0.05] hover:text-zinc-800"
            >
              <X className="h-4 w-4" />
            </button>
          </header>

          <div className="flex-1 overflow-y-auto p-6">
            {/* Tab 1: 模型接入 */}
            {tab === 'providers' && (
              <div className="space-y-3.5">
                {providers.map((p) => (
                  <div
                    key={p.id}
                    className="rounded-2xl border border-black/[0.06] bg-white p-4 shadow-[0_1px_4px_rgba(15,23,42,0.03)]"
                  >
                    <div className="flex items-start justify-between gap-3">
                      <div>
                        <div className="flex items-center gap-2">
                          <span className="text-[13.5px] font-semibold text-zinc-900">
                            {p.name}
                          </span>
                          <span
                            className={`rounded-full px-2 py-0.5 text-[10.5px] font-medium ${
                              p.type === 'decision-model'
                                ? 'bg-indigo-500/10 text-indigo-700'
                                : p.type === 'intranet-llm'
                                  ? 'bg-blue-500/10 text-blue-700'
                                  : 'bg-zinc-100 text-zinc-600'
                            }`}
                          >
                            {p.type === 'decision-model'
                              ? '智能分类'
                              : p.type === 'intranet-llm'
                                ? '内网大模型'
                                : '本机端侧'}
                          </span>
                        </div>
                        <p className="mt-1 text-[12px] text-zinc-500">
                          {p.description}
                        </p>
                      </div>

                      <div className="flex shrink-0 items-center gap-2">
                        <button
                          onClick={() => onTestProvider(p.id)}
                          disabled={p.status === 'testing'}
                          className="inline-flex items-center gap-1 rounded-lg border border-black/[0.07] bg-zinc-50 px-2.5 py-1 text-[11.5px] font-medium text-zinc-700 transition hover:bg-zinc-100"
                        >
                          <RefreshCw
                            className={`h-3 w-3 ${
                              p.status === 'testing' ? 'animate-spin text-indigo-500' : ''
                            }`}
                          />
                          <span>{p.status === 'testing' ? '检测中...' : '测试连通'}</span>
                        </button>

                        <button
                          onClick={() => onUpdateProvider(p.id, { enabled: !p.enabled })}
                          className={`relative h-5 w-9 rounded-full transition ${
                            p.enabled ? 'bg-indigo-600' : 'bg-zinc-200'
                          }`}
                        >
                          <span
                            className={`absolute top-0.5 left-0.5 h-4 w-4 rounded-full bg-white shadow-xs transition ${
                              p.enabled ? 'translate-x-4' : 'translate-x-0'
                            }`}
                          />
                        </button>
                      </div>
                    </div>

                    <div className="mt-3 grid grid-cols-2 gap-2.5">
                      <div>
                        <label className="mb-1 block text-[11px] text-zinc-400">
                          API Endpoint（OpenAI 兼容 / 内网地址）
                        </label>
                        <input
                          type="text"
                          value={p.endpoint}
                          onChange={(e) =>
                            onUpdateProvider(p.id, { endpoint: e.target.value })
                          }
                          className="w-full rounded-lg border border-black/[0.07] bg-zinc-50/70 px-2.5 py-1.5 font-mono text-[11.5px] text-zinc-700 focus:border-indigo-400 focus:bg-white focus:outline-none"
                        />
                      </div>
                      <div>
                        <label className="mb-1 block text-[11px] text-zinc-400">
                          模型标识（Model ID）
                        </label>
                        <input
                          type="text"
                          value={p.modelId}
                          onChange={(e) =>
                            onUpdateProvider(p.id, { modelId: e.target.value })
                          }
                          className="w-full rounded-lg border border-black/[0.07] bg-zinc-50/70 px-2.5 py-1.5 font-mono text-[11.5px] text-zinc-700 focus:border-indigo-400 focus:bg-white focus:outline-none"
                        />
                      </div>
                    </div>

                    <div className="mt-2.5 flex items-center justify-between text-[11.5px]">
                      <span className="font-mono text-zinc-400">
                        Key: {p.apiKeyMasked}
                      </span>
                      <span className="inline-flex items-center gap-1.5 text-emerald-600">
                        <CheckCircle2 className="h-3.5 w-3.5" />
                        <span>已连接 · {p.latencyMs}ms</span>
                      </span>
                    </div>
                  </div>
                ))}

                {addingNew ? (
                  <div className="rounded-2xl border border-indigo-500/25 bg-indigo-50/35 p-4">
                    <div className="mb-3 text-[13px] font-semibold text-zinc-900">
                      新增自定义内网 / 分类模型
                    </div>
                    <div className="grid grid-cols-2 gap-2.5">
                      <input
                        placeholder="名称（如：内网 DeepSeek-R1）"
                        value={newName}
                        onChange={(e) => setNewName(e.target.value)}
                        className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 text-[12.5px] focus:outline-none"
                      />
                      <select
                        value={newType}
                        onChange={(e) =>
                          setNewType(e.target.value as AIProviderConfig['type'])
                        }
                        className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 text-[12.5px] focus:outline-none"
                      >
                        <option value="intranet-llm">公司内网大模型</option>
                        <option value="decision-model">高速智能分类模型</option>
                        <option value="local-mlx">本机端侧模型</option>
                      </select>
                      <input
                        placeholder="Endpoint URL"
                        value={newEndpoint}
                        onChange={(e) => setNewEndpoint(e.target.value)}
                        className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 font-mono text-[12px] focus:outline-none"
                      />
                      <input
                        placeholder="Model ID"
                        value={newModelId}
                        onChange={(e) => setNewModelId(e.target.value)}
                        className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 font-mono text-[12px] focus:outline-none"
                      />
                    </div>
                    <div className="mt-3 flex justify-end gap-2">
                      <button
                        onClick={() => setAddingNew(false)}
                        className="rounded-lg px-3 py-1.5 text-[12px] text-zinc-500 hover:bg-black/[0.04]"
                      >
                        取消
                      </button>
                      <button
                        onClick={handleCreateProvider}
                        className="rounded-lg bg-zinc-900 px-3 py-1.5 text-[12px] font-medium text-white hover:bg-zinc-700"
                      >
                        保存并接入
                      </button>
                    </div>
                  </div>
                ) : (
                  <button
                    onClick={() => setAddingNew(true)}
                    className="flex w-full items-center justify-center gap-1.5 rounded-2xl border border-dashed border-zinc-300 py-3 text-[12.5px] font-medium text-zinc-500 transition hover:border-indigo-400 hover:bg-indigo-50/30 hover:text-indigo-700"
                  >
                    <Plus className="h-4 w-4" />
                    <span>接入新的内网或智能分类服务端点</span>
                  </button>
                )}
              </div>
            )}

            {/* Tab 2: 能力路由 */}
            {tab === 'routing' && (
              <div className="space-y-5">
                <div className="ai-insight-card rounded-2xl p-4">
                  <div className="mb-2 flex items-center gap-1.5 text-[12px] font-semibold text-indigo-800">
                    <Activity className="h-3.5 w-3.5" />
                    <span>当前实时协同管线</span>
                  </div>
                  <div className="flex flex-wrap items-center gap-1.5 text-[11.5px]">
                    <span className="whitespace-nowrap rounded-lg bg-white px-2 py-1 font-medium text-zinc-700 shadow-xs">
                      新邮件到达
                    </span>
                    <ArrowRight className="h-3 w-3 shrink-0 text-indigo-400" />
                    <span className="whitespace-nowrap rounded-lg bg-indigo-600 px-2 py-1 font-medium text-white shadow-xs">
                      智能分类（待办/抄送/通知）
                    </span>
                    <ArrowRight className="h-3 w-3 shrink-0 text-indigo-400" />
                    <span className="whitespace-nowrap rounded-lg bg-blue-600 px-2 py-1 font-medium text-white shadow-xs">
                      内网大模型（摘要/拟稿）
                    </span>
                    <ArrowRight className="h-3 w-3 shrink-0 text-indigo-400" />
                    <span className="whitespace-nowrap rounded-lg bg-white px-2 py-1 font-medium text-zinc-700 shadow-xs">
                      人工确认发送
                    </span>
                  </div>
                </div>

                <div className="space-y-3">
                  {(
                    [
                      {
                        key: 'classificationAndIntent',
                        title: '自动分类、意图识别与跟进监测',
                        desc: '高频实时任务：判定是否需要你回复、提取截止时间、识别 CC 噪音。推荐绑定高速分类模型。',
                      },
                      {
                        key: 'summaryAndDigest',
                        title: '长 Thread 脉络总结与噪音简报折叠',
                        desc: '中频理解任务：把几十封抄送邮件和多层转发提炼为 3 行结论与待办。',
                      },
                      {
                        key: 'draftAndCopilot',
                        title: '意图拟稿扩写与 ⌘K 全局跨邮件问答',
                        desc: '按需深度推理任务：结合历史语气起草回复、对比附件分歧点。',
                      },
                    ] as const
                  ).map((row) => (
                    <div
                      key={row.key}
                      className="flex flex-wrap items-center justify-between gap-4 rounded-2xl border border-black/[0.06] bg-white p-4"
                    >
                      <div className="max-w-[350px]">
                        <div className="text-[13.5px] font-semibold text-zinc-900">
                          {row.title}
                        </div>
                        <div className="mt-0.5 text-[12px] leading-relaxed text-zinc-500">
                          {row.desc}
                        </div>
                      </div>
                      <select
                        value={routing[row.key]}
                        onChange={(e) =>
                          onUpdateRouting({ [row.key]: e.target.value })
                        }
                        className="rounded-xl border border-black/[0.08] bg-zinc-50 px-3 py-2 text-[12.5px] font-medium text-zinc-800 focus:border-indigo-400 focus:outline-none"
                      >
                        {enabledProviders.map((p) => (
                          <option key={p.id} value={p.id}>
                            {p.name} ({p.latencyMs}ms)
                          </option>
                        ))}
                      </select>
                    </div>
                  ))}
                </div>
              </div>
            )}

            {/* Tab 3: Local MCP Server 与 Agent 接入 */}
            {tab === 'mcp' && (
              <div className="space-y-4">
                {/* 总开关与监听状态 */}
                <div className="ai-insight-card rounded-2xl p-4">
                  <div className="flex items-start justify-between gap-3">
                    <div>
                      <div className="flex items-center gap-2">
                        <span className="text-[14px] font-semibold text-zinc-900">
                          本地 MCP Server（受控上下文网关）
                        </span>
                        <span
                          className={`rounded-full px-2 py-0.5 text-[10.5px] font-medium ${
                            mcpConfig.enabled
                              ? 'bg-emerald-500/12 text-emerald-700'
                              : 'bg-zinc-200 text-zinc-500'
                          }`}
                        >
                          {mcpConfig.enabled
                            ? `运行中 · ${mcpConfig.host}:${mcpConfig.port}`
                            : '已停止'}
                        </span>
                      </div>
                      <p className="mt-1 text-[12px] text-zinc-600">
                        向本机 Antigravity / Cursor / Claude Code 等编码智能体提供结构化邮件与附件读取能力，彻底告别截图和复制粘贴。
                      </p>
                    </div>
                    <button
                      onClick={() => onUpdateMCP({ enabled: !mcpConfig.enabled })}
                      className={`relative h-5 w-9 shrink-0 rounded-full transition ${
                        mcpConfig.enabled ? 'bg-indigo-600' : 'bg-zinc-300'
                      }`}
                    >
                      <span
                        className={`absolute top-0.5 left-0.5 h-4 w-4 rounded-full bg-white shadow-xs transition ${
                          mcpConfig.enabled ? 'translate-x-4' : 'translate-x-0'
                        }`}
                      />
                    </button>
                  </div>

                  {/* 传输协议切换 + 一键复制 JSON */}
                  <div className="mt-3.5 flex items-center justify-between gap-2">
                    <div className="flex items-center rounded-lg bg-white/80 p-0.5 text-[11.5px] ring-1 ring-black/[0.06]">
                      {(
                        [
                          ['streamable-http', 'Streamable HTTP (推荐)'],
                          ['stdio', 'stdio 本地桥接'],
                        ] as const
                      ).map(([mode, label]) => (
                        <button
                          key={mode}
                          onClick={() => onUpdateMCP({ transport: mode })}
                          className={`rounded-md px-2.5 py-1 font-medium transition ${
                            mcpConfig.transport === mode
                              ? 'bg-zinc-900 text-white'
                              : 'text-zinc-500 hover:text-zinc-800'
                          }`}
                        >
                          {label}
                        </button>
                      ))}
                    </div>

                    <button
                      onClick={() => {
                        navigator.clipboard?.writeText(mcpSnippet).catch(() => {});
                        onCopyMCPJson();
                        setCopiedJson(true);
                        setTimeout(() => setCopiedJson(false), 1800);
                      }}
                      className="inline-flex items-center gap-1.5 rounded-lg bg-white px-2.5 py-1.5 text-[11.5px] font-medium text-indigo-700 shadow-xs ring-1 ring-indigo-500/20 hover:bg-indigo-50"
                    >
                      {copiedJson ? (
                        <Check className="h-3.5 w-3.5 text-emerald-600" />
                      ) : (
                        <Copy className="h-3.5 w-3.5" />
                      )}
                      <span>{copiedJson ? '已复制配置 JSON' : '复制 Agent 接入 JSON'}</span>
                    </button>
                  </div>

                  <pre className="mt-2.5 overflow-x-auto rounded-xl bg-zinc-900/95 p-3 font-mono text-[11px] leading-relaxed text-zinc-200">
                    {mcpSnippet}
                  </pre>
                </div>

                {/* 暴露工具权限开关 */}
                <div className="rounded-2xl border border-black/[0.06] bg-white p-4">
                  <div className="mb-3 flex items-center justify-between">
                    <span className="text-[13px] font-semibold text-zinc-900">
                      暴露给 Agent 的工具权限
                    </span>
                    <span className="inline-flex items-center gap-1 rounded-full bg-amber-500/10 px-2 py-0.5 text-[10.5px] font-medium text-amber-700">
                      <Lock className="h-2.5 w-2.5" />
                      send_email / delete_email 已永久禁用
                    </span>
                  </div>
                  <div className="grid grid-cols-2 gap-2.5">
                    {(
                      [
                        [
                          'readEmails',
                          'search_emails / get_email_thread',
                          '允许检索邮件与拉取完整上下文',
                        ],
                        [
                          'readAttachments',
                          'read_attachment',
                          '允许读取本地解析后的 PDF/表格内容',
                        ],
                        [
                          'createDrafts',
                          'create_reply_draft',
                          '允许 Agent 回写回复草稿（需人审阅）',
                        ],
                        [
                          'blockSensitiveHR',
                          'HR / 薪资敏感邮件硬拦截',
                          '自动阻断 Agent 读取面试与定级邮件',
                        ],
                      ] as const
                    ).map(([key, name, desc]) => (
                      <div
                        key={key}
                        className="flex items-center justify-between gap-2 rounded-xl border border-black/[0.05] bg-zinc-50/70 px-3 py-2.5"
                      >
                        <div className="min-w-0">
                          <div className="truncate font-mono text-[11.5px] font-medium text-zinc-800">
                            {name}
                          </div>
                          <div className="mt-0.5 text-[11px] text-zinc-500">
                            {desc}
                          </div>
                        </div>
                        <button
                          onClick={() =>
                            onUpdateMCPPermissions({
                              [key]: !mcpConfig.permissions[key],
                            })
                          }
                          className={`relative h-5 w-9 shrink-0 rounded-full transition ${
                            mcpConfig.permissions[key]
                              ? 'bg-emerald-500'
                              : 'bg-zinc-300'
                          }`}
                        >
                          <span
                            className={`absolute top-0.5 left-0.5 h-4 w-4 rounded-full bg-white shadow-xs transition ${
                              mcpConfig.permissions[key]
                                ? 'translate-x-4'
                                : 'translate-x-0'
                            }`}
                          />
                        </button>
                      </div>
                    ))}
                  </div>
                </div>

                {/* 实时审计日志 */}
                <div className="rounded-2xl border border-black/[0.06] bg-white p-4">
                  <div className="mb-2.5 flex items-center justify-between">
                    <span className="flex items-center gap-1.5 text-[13px] font-semibold text-zinc-900">
                      <Bot className="h-3.5 w-3.5 text-indigo-500" />
                      <span>实时 Agent 调用审计日志</span>
                    </span>
                    <span className="text-[11px] text-zinc-400">
                      共 {mcpLogs.length} 条记录
                    </span>
                  </div>
                  <div className="space-y-1.5">
                    {mcpLogs.map((log) => (
                      <div
                        key={log.id}
                        className="flex items-center justify-between gap-3 rounded-xl bg-zinc-50/80 px-3 py-2 text-[11.5px]"
                      >
                        <div className="min-w-0 flex-1">
                          <div className="flex items-center gap-2">
                            <span className="font-semibold text-zinc-800">
                              {log.agentName}
                            </span>
                            <code className="rounded bg-black/[0.05] px-1.5 py-0.5 text-[10.5px] text-indigo-700">
                              {log.toolName}
                            </code>
                            <span className="text-zinc-400">{log.timestamp}</span>
                          </div>
                          <div className="mt-0.5 truncate text-zinc-600">
                            {log.targetSummary}
                          </div>
                        </div>
                        <div className="flex shrink-0 items-center gap-2">
                          <span className="tabular-nums text-zinc-400">
                            {log.latencyMs}ms
                          </span>
                          {log.status === 'allowed' ? (
                            <span className="rounded-full bg-emerald-500/12 px-2 py-0.5 text-[10.5px] font-medium text-emerald-700">
                              已放行
                            </span>
                          ) : (
                            <span className="inline-flex items-center gap-0.5 rounded-full bg-rose-500/12 px-2 py-0.5 text-[10.5px] font-medium text-rose-700">
                              <ShieldAlert className="h-3 w-3" />
                              已拦截
                            </span>
                          )}
                        </div>
                      </div>
                    ))}
                  </div>
                </div>
              </div>
            )}

            {/* Tab 4: 多账号与常用协议管理 */}
            {tab === 'accounts' && (
              <div className="space-y-3.5">
                {accounts.map((acc) => (
                  <div
                    key={acc.id}
                    className="rounded-2xl border border-black/[0.06] bg-white p-4 shadow-[0_1px_4px_rgba(15,23,42,0.03)]"
                  >
                    <div className="flex items-start justify-between gap-3">
                      <div className="flex items-start gap-3">
                        <span
                          className={`mt-1.5 h-3 w-3 shrink-0 rounded-full ${acc.colorDot}`}
                        />
                        <div>
                          <div className="flex items-center gap-2">
                            <span className="text-[13.5px] font-semibold text-zinc-900">
                              {acc.label}
                            </span>
                            <span className="rounded-full bg-zinc-100 px-2 py-0.5 text-[10.5px] font-medium text-zinc-600">
                              {acc.protocolLabel}
                            </span>
                          </div>
                          <div className="mt-0.5 font-mono text-[12px] text-zinc-500">
                            {acc.email} · {acc.serverHost}
                          </div>
                        </div>
                      </div>

                      <div className="flex items-center gap-3">
                        <span className="inline-flex items-center gap-1 text-[11.5px] text-emerald-600">
                          <CheckCircle2 className="h-3.5 w-3.5" />
                          <span>{acc.lastSyncLabel}</span>
                        </span>
                      </div>
                    </div>

                    <div className="mt-3 flex items-center justify-between border-t border-black/[0.04] pt-2.5 text-[12px]">
                      <span className="text-zinc-500">
                        允许 Local MCP Server 向本机 Agent 暴露此账号邮件
                      </span>
                      <button
                        onClick={() => onToggleAccountMCP(acc.id)}
                        className={`relative h-5 w-9 rounded-full transition ${
                          acc.mcpAccessible ? 'bg-indigo-600' : 'bg-zinc-200'
                        }`}
                      >
                        <span
                          className={`absolute top-0.5 left-0.5 h-4 w-4 rounded-full bg-white shadow-xs transition ${
                            acc.mcpAccessible ? 'translate-x-4' : 'translate-x-0'
                          }`}
                        />
                      </button>
                    </div>
                  </div>
                ))}

                {addingAccount ? (
                  <div className="rounded-2xl border border-indigo-500/25 bg-indigo-50/35 p-4">
                    <div className="mb-3 text-[13px] font-semibold text-zinc-900">
                      添加新邮箱账号（支持主流企业与个人协议）
                    </div>

                    {/* 协议选择卡片 */}
                    <div className="mb-3 grid grid-cols-2 gap-2">
                      {(Object.keys(PROTOCOL_PRESETS) as MailProtocol[]).map((proto) => {
                        const info = PROTOCOL_PRESETS[proto];
                        const active = accProtocol === proto;
                        return (
                          <button
                            key={proto}
                            onClick={() => {
                              setAccProtocol(proto);
                              setAccHost(info.defaultHost);
                              if (proto !== 'exchange') {
                                setExchangeResult(null);
                              }
                            }}
                            className={`rounded-xl border p-2.5 text-left transition ${
                              active
                                ? 'border-indigo-500 bg-white shadow-xs'
                                : 'border-black/[0.06] bg-white/60 hover:bg-white'
                            }`}
                          >
                            <div className="flex items-center gap-1.5 text-[12.5px] font-semibold text-zinc-900">
                              <span className={`h-2 w-2 rounded-full ${info.colorDot}`} />
                              <span>{info.label}</span>
                            </div>
                            <div className="mt-0.5 text-[11px] text-zinc-500">
                              {info.desc}
                            </div>
                          </button>
                        );
                      })}
                    </div>

                    <div className="grid grid-cols-3 gap-2">
                      <input
                        placeholder="账号别名（如：海外客户邮箱）"
                        value={accLabel}
                        onChange={(e) => setAccLabel(e.target.value)}
                        className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 text-[12.5px] focus:outline-none"
                      />
                      <input
                        placeholder="邮箱地址（如：me@company.com）"
                        value={accEmail}
                        onChange={(e) => setAccEmail(e.target.value)}
                        className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 font-mono text-[12px] focus:outline-none"
                      />
                      <input
                        placeholder="服务器地址"
                        value={accHost}
                        onChange={(e) => setAccHost(e.target.value)}
                        className="rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 font-mono text-[12px] focus:outline-none"
                      />
                    </div>

                    {accProtocol === 'exchange' && (
                      <div className="mt-3 rounded-xl border border-blue-500/15 bg-blue-50/45 p-3">
                        <div className="mb-2 text-[11.5px] font-medium text-blue-900">
                          Microsoft Graph 只读连接验证
                        </div>
                        <div className="grid grid-cols-2 gap-2">
                          <input
                            value={exchangeEndpoint}
                            onChange={(e) => {
                              setExchangeEndpoint(e.target.value);
                              setExchangeResult(null);
                            }}
                            placeholder="Graph Endpoint（必须是 HTTPS）"
                            className="rounded-lg border border-blue-500/15 bg-white px-2.5 py-1.5 font-mono text-[11.5px] focus:border-blue-400 focus:outline-none"
                          />
                          <input
                            value={exchangeMailbox}
                            onChange={(e) => {
                              setExchangeMailbox(e.target.value);
                              setExchangeResult(null);
                            }}
                            placeholder="Mailbox（应用权限时填写）"
                            className="rounded-lg border border-blue-500/15 bg-white px-2.5 py-1.5 font-mono text-[11.5px] focus:border-blue-400 focus:outline-none"
                          />
                        </div>
                        <div className="mt-2 flex gap-2">
                          <input
                            type="password"
                            value={exchangeToken}
                            onChange={(e) => {
                              setExchangeToken(e.target.value);
                              setExchangeResult(null);
                            }}
                            placeholder="OAuth Access Token（仅本次测试使用）"
                            className="min-w-0 flex-1 rounded-lg border border-blue-500/15 bg-white px-2.5 py-1.5 font-mono text-[11.5px] focus:border-blue-400 focus:outline-none"
                          />
                          <button
                            disabled={exchangeTesting || !exchangeToken.trim()}
                            onClick={async () => {
                              setExchangeTesting(true);
                              const config: ExchangeConnectionConfig = {
                                endpoint: exchangeEndpoint.trim(),
                                mailbox: exchangeMailbox.trim(),
                                accessToken: exchangeToken.trim(),
                              };
                              const result = await testExchangeConnection(config);
                              setExchangeResult(result);
                              setExchangeTesting(false);
                            }}
                            className="shrink-0 rounded-lg bg-blue-600 px-3 py-1.5 text-[11.5px] font-medium text-white transition hover:bg-blue-700 disabled:cursor-not-allowed disabled:opacity-50"
                          >
                            {exchangeTesting ? '验证中…' : '测试连接'}
                          </button>
                        </div>
                        {exchangeResult && (
                          <div
                            className={`mt-2 flex items-start gap-1.5 text-[11px] ${
                              exchangeResult.ok ? 'text-emerald-700' : 'text-rose-700'
                            }`}
                          >
                            {exchangeResult.ok ? (
                              <CheckCircle2 className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                            ) : (
                              <ShieldAlert className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                            )}
                            <span>
                              {exchangeResult.ok
                                ? `${exchangeResult.data.message} · ${exchangeResult.data.mailbox || exchangeResult.data.displayName}`
                                : exchangeResult.message}
                            </span>
                          </div>
                        )}
                      </div>
                    )}

                    <div className="mt-3 flex justify-end gap-2">
                      <button
                        onClick={() => setAddingAccount(false)}
                        className="rounded-lg px-3 py-1.5 text-[12px] text-zinc-500 hover:bg-black/[0.04]"
                      >
                        取消
                      </button>
                      <button
                        onClick={handleCreateAccount}
                        className="rounded-lg bg-zinc-900 px-3 py-1.5 text-[12px] font-medium text-white hover:bg-zinc-700"
                      >
                        {accProtocol === 'exchange' ? '验证后接入账号' : '接入账号'}
                      </button>
                    </div>
                  </div>
                ) : (
                  <button
                    onClick={() => setAddingAccount(true)}
                    className="flex w-full items-center justify-center gap-1.5 rounded-2xl border border-dashed border-zinc-300 py-3 text-[12.5px] font-medium text-zinc-500 transition hover:border-indigo-400 hover:bg-indigo-50/30 hover:text-indigo-700"
                  >
                    <Plus className="h-4 w-4" />
                    <span>添加邮箱账号（Exchange / Gmail API / IMAP+SMTP / JMAP）</span>
                  </button>
                )}
              </div>
            )}

            {/* Tab 5: 隐私与边界 */}
            {tab === 'privacy' && (
              <div className="space-y-3">
                {(
                  [
                    {
                      key: 'intranetOnlyMode',
                      title: '纯内网硬隔离模式',
                      desc: '强制拦截所有公网模型 API 请求，确保公司邮件正文与附件 100% 不出内网域。',
                    },
                    {
                      key: 'piiRedaction',
                      title: '敏感信息本地预脱敏（PII Redaction）',
                      desc: '在将邮件送入模型或返回给 MCP Agent 前，自动掩码手机号、银行卡与密钥。',
                    },
                    {
                      key: 'neverAutoSend',
                      title: '安全红线：AI 仅起草，严禁自动对外发送',
                      desc: 'Human-in-the-Loop 原则。AI 与 MCP Agent 仅可写入草稿，任何对外发送必须经你确认。',
                    },
                    {
                      key: 'showDecisionConfidence',
                      title: '界面展示 AI 分类置信度与判定依据',
                      desc: '在邮件卡片与摘要区显示 AI 分类的置信度百分比与判定原因，便于核查与纠偏。',
                    },
                  ] as const
                ).map((item) => (
                  <div
                    key={item.key}
                    className="flex items-center justify-between gap-4 rounded-2xl border border-black/[0.06] bg-white p-4"
                  >
                    <div>
                      <div className="text-[13.5px] font-semibold text-zinc-900">
                        {item.title}
                      </div>
                      <div className="mt-0.5 text-[12px] text-zinc-500">
                        {item.desc}
                      </div>
                    </div>
                    <button
                      onClick={() =>
                        onUpdatePrivacy({ [item.key]: !privacy[item.key] })
                      }
                      className={`relative h-5 w-9 shrink-0 rounded-full transition ${
                        privacy[item.key] ? 'bg-emerald-500' : 'bg-zinc-200'
                      }`}
                    >
                      <span
                        className={`absolute top-0.5 left-0.5 h-4 w-4 rounded-full bg-white shadow-xs transition ${
                          privacy[item.key] ? 'translate-x-4' : 'translate-x-0'
                        }`}
                      />
                    </button>
                  </div>
                ))}
              </div>
            )}

            {/* Tab 6: 工作流偏好 */}
            {tab === 'behavior' && (
              <div className="space-y-4">
                <div className="rounded-2xl border border-black/[0.06] bg-white p-4">
                  <div className="text-[13.5px] font-semibold text-zinc-900">
                    AI 拟稿默认职场语气
                  </div>
                  <div className="mt-0.5 text-[12px] text-zinc-500">
                    内网大模型为你扩写回复与催办草稿时的表达风格
                  </div>
                  <div className="mt-3 grid grid-cols-3 gap-2">
                    {(
                      [
                        ['concise', '极简务实', '结论先行，少客套，高密度'],
                        ['warm', '温和亲和', '礼貌友好，适合跨部门协作'],
                        ['formal', '严谨正式', '适合对外客户、法务与高管'],
                      ] as const
                    ).map(([id, label, sub]) => (
                      <button
                        key={id}
                        onClick={() => onUpdatePreferences({ replyTone: id })}
                        className={`rounded-xl border p-3 text-left transition ${
                          preferences.replyTone === id
                            ? 'border-indigo-500 bg-indigo-50/50'
                            : 'border-black/[0.06] hover:bg-zinc-50'
                        }`}
                      >
                        <div className="text-[13px] font-semibold text-zinc-900">
                          {label}
                        </div>
                        <div className="mt-0.5 text-[11px] text-zinc-500">
                          {sub}
                        </div>
                      </button>
                    ))}
                  </div>
                </div>

                <div className="flex items-center justify-between rounded-2xl border border-black/[0.06] bg-white p-4">
                  <div>
                    <div className="text-[13.5px] font-semibold text-zinc-900">
                      「等 TA 回复」自动浮现阈值
                    </div>
                    <div className="mt-0.5 text-[12px] text-zinc-500">
                      你发出的关键邮件超过该时长未获回复，自动推入今日聚焦跟进雷达
                    </div>
                  </div>
                  <select
                    value={preferences.followUpThresholdHours}
                    onChange={(e) =>
                      onUpdatePreferences({
                        followUpThresholdHours: Number(e.target.value),
                      })
                    }
                    className="rounded-xl border border-black/[0.08] bg-zinc-50 px-3 py-1.5 text-[12.5px] font-medium text-zinc-800"
                  >
                    <option value={24}>24 小时</option>
                    <option value={48}>48 小时（推荐）</option>
                    <option value={72}>72 小时</option>
                  </select>
                </div>
              </div>
            )}
          </div>
        </div>
      </div>
      </div>
    </Portal>
  );
};
